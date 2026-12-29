package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Playing a queue on a DLNA renderer or a Sonos speaker. The device is told an
// address on the file server and fetches it. Its events aren't used: the loop
// asks it once a second, less often while paused, and works out from the
// answers whether an item ended, the device went on to the next one, or somebody
// else took it over.
//
// An item is first pending, while it is prepared, then playing, which only means
// that the device was given it, and then started, once the device was seen
// playing it. What a device answers to an order isn't believed: some refuse one
// and follow it, some take one and don't, and others answer after half a minute.
// So an order is sent once, and what the device says it does afterwards decides
// whether it is sent again.

const (
	dlnaFeatures = "DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"
	// A song counts as played out when it stops this close to its end.
	endSlack     = 3.0
	maxHeldSeeks = 3 // some can't be moved while they are paused
	startMisses  = 3 // unanswered requests until a device that never played is given up on
	maxRefusals  = 5 // of a pause, resume or seek until it is dropped
)

var (
	rendererPoll = time.Second // while playing; slower otherwise

	// Devices report the old position, volume or error for a moment after a change.
	settleTime = 3 * time.Second
	// Some are stopped for a moment between two songs they play in a row.
	gapTime = 3 * time.Second
	// Some answer the order to play and forget it, when they only just stopped.
	repeatTime = 4 * time.Second
	// Some refuse to play while they still look at the file.
	refuseTime = 10 * time.Second
	loadTime   = 30 * time.Second // until an item counts as not played
	stuckTime  = time.Minute      // the same while the device says it is loading
	// How long a device may be silent, such as while Wi-Fi changes access points.
	lostAfter = 30 * time.Second
	// The same before it played anything. One that wakes up can answer nothing yet.
	wakeTime = 8 * time.Second
	// How long a command waits to know whether the device went on to the next song.
	catchUpTime = time.Second
)

var errStopLost = errors.New("the device didn't hear that it should stop")

var errNoMirror = errors.New("DLNA and Sonos devices only play files and links")

// refusedMirror is a mirroring cast to a device that only plays files.
type refusedMirror struct{ dev device }

func (r *refusedMirror) deviceID() string { return r.dev.ID }
func (r *refusedMirror) status() map[string]any {
	return map[string]any{"device": r.dev.ID, "phase": "starting"}
}
func (r *refusedMirror) run() (string, error) {
	return "launchRefused", errNoMirror
}
func (r *refusedMirror) Stop()              {}
func (r *refusedMirror) Wait(time.Duration) {}
func (r *refusedMirror) SetVolume(float64)  {}

// renderer controls one device.
type renderer struct {
	dev       *upnpDevice
	sink      []string // the media types it plays, empty when it doesn't say
	mp3       bool     // it names the profile MP3, which some need to be told
	ranged    bool     // its volume range was asked for
	group     *groupVolume
	volumeMax int
	volumes   chan float64 // the newest wanted level
	volumeSet time.Time    // guarded by the session's mu
}

func newRenderer(d *upnpDevice) *renderer {
	r := &renderer{dev: d, volumeMax: 100, volumes: make(chan float64, 1)}
	if s, ok := d.services[svcGroupVolume]; ok && d.sonos {
		r.group = &groupVolume{upnpService: s}
	}
	return r
}

func (r *renderer) transport(ctx context.Context, action string, args ...string) (map[string]string, error) {
	return r.dev.services[svcTransport].call(ctx, action, append([]string{"InstanceID", "0"}, args...)...)
}

// learn reads what the device plays and its volume range. Without an answer it
// gets everything as it is, and the loop finds out whether it is there.
func (r *renderer) learn(ctx context.Context) (answered bool) {
	if s, ok := r.dev.services[svcConnection]; ok {
		answered = untilAnswered(ctx, func() error {
			answer, err := s.call(ctx, "GetProtocolInfo")
			r.sink = playableTypes(answer["Sink"])
			r.mp3 = mp3Profile.MatchString(answer["Sink"])
			return err
		})
		debugf("renderer: %s plays %s", r.dev.name, strings.Join(r.sink, ", "))
		if !answered {
			return false
		}
	}
	r.learnRange(ctx)
	return true
}

func (r *renderer) learnRange(ctx context.Context) {
	r.ranged = true
	if s, ok := r.dev.services[svcRendering]; ok && r.group == nil && s.scpd != "" {
		untilAnswered(ctx, func() error {
			data, err := upnpGet(ctx, s.scpd)
			if err == nil {
				r.volumeMax = maxVolume(data)
			}
			return err
		})
	}
}

// untilAnswered asks up to three times.
func untilAnswered(ctx context.Context, ask func() error) bool {
	for range 3 {
		if err := ask(); err == nil || refused(err) {
			return true
		}
		if ctx.Err() != nil {
			break
		}
	}
	return false
}

const maxTypes = 200 // of a device; real ones list about fifty

// playableTypes reads the list of protocol infos, "http-get:*:audio/mpeg:*,…".
func playableTypes(sink string) (types []string) {
	for info := range strings.SplitSeq(sink, ",") {
		if len(types) == maxTypes {
			break
		}
		f := strings.Split(strings.TrimSpace(info), ":")
		if len(f) < 3 || f[0] != "http-get" && f[0] != "*" {
			continue
		}
		t, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(f[2])), ";")
		if t != "*" && t != "*/*" && !isMediaType(t) && !(strings.HasSuffix(t, "/*") && isMediaType(strings.TrimSuffix(t, "*")+"any")) {
			continue
		}
		if strings.Contains(strings.ToLower(f[2]), "opus") && slices.Contains(namesOf("audio/ogg"), t) {
			t += opusIn
		}
		if !slices.Contains(types, t) {
			types = append(types, t)
		}
	}
	return types
}

func maxVolume(scpd []byte) int {
	var doc struct {
		Variables []struct {
			Name string `xml:"name"`
			Max  string `xml:"allowedValueRange>maximum"`
		} `xml:"serviceStateTable>stateVariable"`
	}
	if decodeXML(scpd, &doc) == nil {
		for _, v := range doc.Variables {
			if n, err := strconv.Atoi(strings.TrimSpace(v.Max)); strings.TrimSpace(v.Name) == "Volume" && err == nil && n > 0 && n <= 1000 {
				return n
			}
		}
	}
	return 100
}

// sameType lists the names one format goes by.
var sameType = [][]string{
	{"audio/mpeg", "audio/mp3", "audio/x-mp3", "audio/mpeg3", "audio/x-mpeg"},
	{"audio/flac", "audio/x-flac", "application/flac", "application/x-flac"},
	{"audio/mp4", "audio/m4a", "audio/x-m4a", "audio/mp4a-latm"},
	{"audio/aac", "audio/x-aac", "audio/aacp", "audio/vnd.dlna.adts"},
	{"audio/ogg", "application/ogg", "audio/x-ogg"},
	{"audio/opus", "audio/x-opus"},
	{"audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave"},
	{"video/x-matroska", "video/x-mkv"},
	{"video/mp2t", "video/vnd.dlna.mpeg-tts"},
	{"image/jpeg", "image/jpg"},
}

// namesOf lists the names of a media type, with ct first.
func namesOf(ct string) []string {
	for _, same := range sameType {
		if slices.Contains(same, ct) {
			return append([]string{ct}, same...)
		}
	}
	return []string{ct}
}

const opusIn = ";codecs=opus" // after the name of an Ogg type in a sink

// accepts finds the name the device has for a media type, if it plays it. A
// device that lists nothing gets everything, and so does a Chromecast.
func (r *renderer) accepts(ct string) (string, bool) {
	common := ct
	if ct == "audio/opus" { // in a file, which is Ogg
		common = "audio/ogg"
	}
	if r == nil || len(r.sink) == 0 {
		return common, true
	}
	for _, name := range namesOf(ct) {
		if slices.Contains(r.sink, name) {
			return name, true
		}
	}
	if ct == "audio/opus" {
		for _, name := range namesOf("audio/ogg") {
			if slices.Contains(r.sink, name+opusIn) {
				return name, true
			}
		}
	}
	kind, _, _ := strings.Cut(ct, "/")
	return common, slices.ContainsFunc(r.sink, func(t string) bool { return t == "*" || t == "*/*" || t == kind+"/*" })
}

// takes says whether the device lists a media type. A nil renderer does not.
func (r *renderer) takes(ct string) bool {
	if r == nil || len(r.sink) == 0 {
		return false
	}
	_, ok := r.accepts(ct)
	return ok
}

// want sets the volume, 0 to 1. Only the newest of several quick changes counts.
func (r *renderer) want(level float64) {
	select {
	case <-r.volumes:
	default:
	}
	select {
	case r.volumes <- min(max(level, 0), 1):
	default:
	}
}

func (r *renderer) volume(ctx context.Context) (level float64, ok bool) {
	if r.group != nil {
		n, err := r.group.get(ctx)
		return float64(min(max(n, 0), 100)) / 100, err == nil
	}
	s, ok := r.dev.services[svcRendering]
	if !ok {
		return 0, false
	}
	answer, err := s.call(ctx, "GetVolume", "InstanceID", "0", "Channel", "Master")
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(answer["CurrentVolume"]))
	return float64(min(max(n, 0), r.volumeMax)) / float64(r.volumeMax), err == nil
}

func (r *renderer) setVolume(ctx context.Context, level float64) error {
	if r.group != nil {
		return r.group.set(ctx, int(math.Round(level*100)))
	}
	_, err := r.dev.services[svcRendering].call(ctx, "SetVolume", "InstanceID", "0", "Channel", "Master",
		"DesiredVolume", strconv.Itoa(int(math.Round(level*float64(r.volumeMax)))))
	return err
}

// keepVolume sends the wanted volume, apart from the loop so that a drag of the
// slider isn't held up by it.
func (m *mediaSession) keepVolume() {
	for {
		select {
		case <-m.ctx.Done():
			return
		case level := <-m.renderer.volumes:
			if err := m.renderer.setVolume(m.ctx, level); err != nil {
				if m.ctx.Err() == nil {
					log.Printf("renderer: %v", err)
				}
				continue
			}
			m.mu.Lock()
			m.volume, m.renderer.volumeSet = level, time.Now()
			m.mu.Unlock()
			m.h.emitState()
		}
	}
}

func extByType(ct string) string {
	names := namesOf(ct)
	for _, ext := range []string{".mp3", ".flac", ".m4a", ".ogg", ".wav", ".mp4", ".webm", ".mkv", ".jpg", ".png"} {
		if slices.Contains(names, typeByExt(ext)) {
			return ext
		}
	}
	switch {
	case slices.Contains(names, "audio/aac"):
		return ".aac"
	case slices.Contains(names, "audio/opus"):
		return ".opus"
	}
	return ""
}

// fitRenderer checks a prepared file against what the device plays, and
// converts a song that it doesn't.
func (m *mediaSession) fitRenderer(ctx context.Context, it *queueItem, file, ct string) (string, string, error) {
	ct = exactType(ct, file, headOf(file))
	name, ok := m.renderer.accepts(ct)
	if ok && it.refused == nil && !(m.dev.upnp.sonos && isSong(ct) && m.tooFine(probeSound(file))) {
		return file, name, nil
	}
	unsupported := fmt.Errorf("%s doesn't play %s", m.dev.Name, ct)
	if it.kind == "image" {
		return "", "", unsupported
	}
	if !isSong(ct) { // a WebM file can be a song
		if v, _ := probeVideo(file); v.width > 0 {
			return "", "", unsupported
		}
	}
	out, name, err := m.convertSong(ctx, it, file)
	m.mu.Lock()
	it.converted = it.converted || err == nil
	m.mu.Unlock()
	return out, name, err
}

const (
	dlnaPhoto = "DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=00F00000000000000000000000000000" // not streamed
	dlnaMP3   = "DLNA.ORG_PN=MP3;"
)

var mp3Profile = regexp.MustCompile(`DLNA\.ORG_PN=MP3([;,]|$)`)

// features is what DLNA has to say about a media type.
func (r *renderer) features(ct string) string {
	switch {
	case strings.HasPrefix(ct, "image/"):
		return dlnaPhoto
	case r.mp3 && extByType(ct) == ".mp3":
		return dlnaMP3 + dlnaFeatures
	}
	return dlnaFeatures
}

// didl describes an item to the device, for its display.
func (r *renderer) didl(media mediaInfo) string {
	var b strings.Builder
	tag := func(name, value string) {
		if value != "" {
			b.WriteString("<" + name + ">" + xmlText(value) + "</" + name + ">")
		}
	}
	b.WriteString(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" ` +
		`xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/"><item id="1" parentID="0" restricted="1">`)
	tag("dc:title", media.title)
	tag("dc:creator", media.artist)
	tag("upnp:artist", media.artist)
	tag("upnp:album", media.album)
	tag("upnp:albumArtURI", media.coverURL)
	class := "object.item.videoItem"
	switch kind, _, _ := strings.Cut(media.contentType, "/"); kind {
	case "audio", "application": // application/ogg
		class = "object.item.audioItem.musicTrack"
	case "image":
		class = "object.item.imageItem.photo"
	}
	tag("upnp:class", class)
	b.WriteString(`<res protocolInfo="http-get:*:` + media.contentType + `:` + r.features(media.contentType) + `">` + xmlText(media.url) + "</res></item></DIDL-Lite>")
	return b.String()
}

func upnpClock(seconds float64) string {
	s := int(max(seconds, 0))
	return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
}

// parseClock reads "1:02:03" or "0:02:03.500"; devices also send
// NOT_IMPLEMENTED or nothing.
func parseClock(s string) (seconds float64, ok bool) {
	f := strings.Split(strings.TrimSpace(s), ":")
	if len(f) != 3 {
		return 0, false
	}
	h, err1 := strconv.ParseUint(f[0], 10, 16)
	m, err2 := strconv.ParseUint(f[1], 10, 8)
	sec, err3 := strconv.ParseFloat(f[2], 64)
	if err1 != nil || err2 != nil || err3 != nil || !(sec >= 0 && sec < 60) || m > 59 {
		return 0, false
	}
	return float64(h*3600+m*60) + sec, true
}

// given is an item as the device got it. The item itself can change meanwhile:
// an edit drops it, or it is prepared again.
type given struct {
	item  *queueItem
	media mediaInfo
	photo bool
}

// give is called with mu held.
func give(it *queueItem) *given { return &given{it, it.media, it.photo()} }

// startup is how far the device got with an item it wasn't seen playing yet.
type startup struct {
	began    time.Time // when it was given
	first    time.Time // when the first order to play it was through
	last     time.Time // when the latest one was
	err      error     // what came of that
	taken    bool      // it took the address
	refusals int       // of the address
	repeats  int       // of orders it took and didn't follow
}

// rendererLoop is one queue playing on a device. Only its own goroutine
// touches it and gives the device orders, apart from the volume.
type rendererLoop struct {
	m *mediaSession
	r *renderer

	pending     *queueItem       // shown once it is prepared; what plays goes on until then
	advance     <-chan time.Time // a photo is over, or a failed item was shown long enough
	unreachable <-chan time.Time

	playing *given  // what the device has to play, nil once that ended or failed
	next    *given  // what it was told to play after that by itself
	started bool    // it was seen playing it
	start   startup // until then
	holds   int     // tries to pause it as soon as it plays
	held    bool    // it was told to pause before it was seen playing
	loud    bool    // an order to stop it got lost
	photo   bool    // what it was given last is one

	confirmed bool      // it named our address as what it plays
	vague     bool      // it goes on naming an old address after a change
	noNext    bool      // it can't take a next item
	noMedia   bool      // it can't say what it has without the position
	settled   time.Time // from then on its position counts
	checked   bool      // it is known to have begun where it should
	sought    float64   // where the last seek went
	seeks     int       // tries to move an item to its start
	heldSeeks int       // the same while it is paused

	state   string    // what it said last, "" when stopped
	since   time.Time // when it began to say so
	heard   string    // the same with whose address it named, for the log
	polls   int
	told    string // the state it was ordered into last, until it says so
	toldAt  time.Time
	touched bool // it was given something of ours, so it is stopped at the end
	played  bool // some item of this cast has
	misses  int  // unanswered requests in a row

	lastHeard time.Time // when it answered last

	failures int // items in a row that didn't play

	over bool // the session ends, with code and err
	code string
	err  error
}

func (l *rendererLoop) end(code string, err error) {
	if !l.over {
		l.over, l.code, l.err = true, code, err
	}
}

// answered keeps count of requests the device didn't answer. One that never
// played anything is given up on sooner.
func (l *rendererLoop) answered(err error) bool {
	if err == nil || refused(err) {
		l.misses, l.lastHeard = 0, time.Now()
		return true
	}
	if l.m.ctx.Err() == nil {
		l.misses++
		silent := time.Since(l.lastHeard)
		if l.touched && !l.played && l.misses >= startMisses && silent >= wakeTime || silent >= lostAfter {
			l.end("deviceLost", err)
		}
	}
	return false
}

// busy notes that the device didn't answer an order in time, which counts as a
// sign of it unless a question got no answer before.
func (l *rendererLoop) busy() {
	if l.misses == 0 {
		l.lastHeard = time.Now()
	}
}

// do gives the device an order.
func (l *rendererLoop) do(action string, args ...string) error {
	about := ""
	if len(args) > 1 {
		about = args[1]
		if action == "Seek" {
			about = args[3]
		}
		if isLink(about) {
			about = path.Base(about)
		}
	}
	_, err := l.r.transport(l.m.ctx, action, args...)
	if err == nil {
		debugf("renderer: %s %s", action, about)
	} else { // it names the action
		debugf("renderer: %v %s", err, about)
	}
	if stillBusy(err) {
		l.busy()
	} else {
		l.answered(err)
	}
	if state := map[string]string{"Play": "PLAYING", "Pause": "PAUSED"}[action]; state != "" && sent(err) {
		l.told, l.toldAt = state, time.Now()
	}
	return err
}

// sent says whether an order got through. One that isn't answered was heard, and
// sending it again would hold up everything for another half a minute. What the
// device does afterwards shows whether it followed.
func sent(err error) bool { return err == nil || stillBusy(err) }

// stop silences the device, unless it is known to be stopped.
func (l *rendererLoop) stop() {
	l.loud = false
	if l.state == "" {
		return
	}
	err := l.do("Stop")
	if err == nil {
		l.now("")
	}
	l.loud = !sent(err) && !refused(err)
}

func (l *rendererLoop) now(state string) {
	if state != l.state {
		l.state, l.since = state, time.Now()
	}
}

// refuseYouTube fails the YouTube links, which need the app of a Chromecast.
// Called with mu held.
func (m *mediaSession) refuseYouTube() {
	for _, it := range m.items {
		if it.kind == "youtube" {
			it.status, it.code, it.err = "failed", "unsupportedLink", errors.New("YouTube links need a Chromecast")
		}
	}
}

func (m *mediaSession) runRenderer(undo *cleanups, stopped func(string, error) (string, error)) (string, error) {
	r := newRenderer(m.dev.upnp)
	if code, err := m.serveFiles(m.sources()); err != nil {
		return code, err
	}
	var level float64
	var canVolume bool
	learned := r.learn(m.ctx)
	if learned { // else it is asked later
		level, canVolume = r.volume(m.ctx)
	}
	m.mu.Lock()
	m.refuseYouTube()
	m.volume, m.canVolume, m.requestID = level, canVolume, 10
	m.renderer = r
	m.mu.Unlock()

	l := &rendererLoop{m: m, r: r, state: "unknown", lastHeard: time.Now()}
	info, err := r.transport(m.ctx, "GetTransportInfo")
	switch {
	case err == nil:
		l.now(playerStates[info["CurrentTransportState"]])
	case !learned && switchedOff(err): // four times in a row, 3 seconds each
		return stopped("deviceLost", err)
	}
	undo.add(func() {
		if !l.touched {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		r.transport(ctx, "Stop")
	})
	go m.keepVolume()
	m.stopMpris = m.startMpris()
	undo.add(func() { m.stopMpris() })
	l.show(m.index)
	return l.run(stopped)
}

func (l *rendererLoop) run(stopped func(string, error) (string, error)) (string, error) {
	m := l.m
	poll := time.NewTimer(l.every())
	defer poll.Stop()
	for {
		if l.over {
			return stopped(l.code, l.err)
		}
		m.did()
		select {
		case <-m.ctx.Done():
			return "", nil
		case <-poll.C:
			l.poll()
			poll.Reset(l.every())
			continue
		case <-l.unreachable:
			l.unreachable = nil
			if !m.srv.fetched.Load() {
				l.end("serverUnreachable", fmt.Errorf("the device did not fetch anything from %s", m.srv.ln.Addr()))
			}
		case it := <-m.ready:
			if i := m.indexOf(it); it == l.pending && i >= 0 {
				l.show(i)
			}
		case <-l.advance:
			l.advance = nil
			if l.playing != nil {
				l.ended()
				break
			}
			m.mu.Lock()
			i := m.afterFailed()
			m.mu.Unlock()
			l.goOn(i)
		case <-m.orders.added:
			if m.orders.starts("step", "jump", "repeat") {
				l.catchUp()
			}
			if c, ok := m.take(); ok {
				l.command(c)
			}
		}
		poll.Reset(min(l.every(), 300*time.Millisecond)) // something may have changed
	}
}

// every is how long to wait until the device is asked again.
func (l *rendererLoop) every() time.Duration {
	l.m.mu.Lock()
	paused := l.m.st.PlayerState == "PAUSED"
	moving := paused && l.playing != nil && l.heldSeeks < maxHeldSeeks && l.m.startOf(l.playing.item) > 1
	l.m.mu.Unlock()
	switch {
	case l.misses > 0:
		return rendererPoll
	case l.playing != nil && !l.started, moving:
		return rendererPoll / 3
	case l.playing == nil || paused:
		return 3 * rendererPoll
	}
	return rendererPoll
}

func (l *rendererLoop) changed() {
	l.m.player.update(l.m)
	l.m.h.emitState()
}

// show plays the item at i, once it is prepared.
func (l *rendererLoop) show(i int) {
	m := l.m
	l.advance, l.pending = nil, nil
	m.mu.Lock()
	it := m.showing(i)
	if it == nil {
		m.mu.Unlock()
		return
	}
	m.st = playerStatus{PlayerState: "BUFFERING", CurrentTime: m.startOf(it), at: time.Now()}
	status, code, err, title := it.status, it.code, it.err, it.title
	if status == "failed" && it.refused != nil && !it.converted { // converting it didn't help, as it is it may play another time
		it.status, code, err = "ready", "loadFailed", it.refused
	}
	m.mu.Unlock()
	debugf("showing %d of %d: %q (%s)", i+1, len(m.items), title, status)
	switch status {
	case "ready":
		m.h.emitState() // the device can take half a minute
		l.load(it)
	case "failed":
		if m.allFailed() {
			l.end(code, err)
			return
		}
		l.failed(code, err)
	default:
		l.pending, l.unreachable = it, nil // the device has nothing to fetch meanwhile
	}
	l.prune()
	m.prepareAhead()
	m.h.emitState()
}

// catchUp follows a device that went on to the next song since it was asked
// last, before a command that means the one that plays.
func (l *rendererLoop) catchUp() {
	if l.next == nil || l.playing == nil || !l.started || l.pending != nil {
		return
	}
	ctx, cancel := context.WithTimeout(l.m.ctx, catchUpTime)
	defer cancel()
	if r, err := l.askWithin(ctx); err == nil && l.whose(r.uri) == following {
		l.wentOn(r)
	}
}

// prune keeps what the device has got.
func (l *rendererLoop) prune() {
	if l.next == nil {
		l.m.prune()
		return
	}
	l.m.prune(l.next.item)
}

// failed reports an item that can't be played and moves on after a moment.
func (l *rendererLoop) failed(code string, err error) {
	m := l.m
	if m.ctx.Err() != nil {
		return // it was cut short, and a move takes its position along
	}
	l.failures++
	if l.touched && !l.photo { // without a photo the screen would only go dark
		l.stop() // the item before can still play
	}
	l.playing, l.next = nil, nil
	m.mu.Lock()
	m.st, m.phase = playerStatus{PlayerState: "IDLE", at: time.Now()}, "casting" // nothing may follow the last item
	m.mu.Unlock()
	if len(m.items) == 1 || l.failures > len(m.items) {
		l.end(code, err)
		return
	}
	m.h.emitError(code, err)
	l.advance = time.After(2 * rendererPoll)
	l.changed()
}

// notPlayed gives up on what the device was given. A song gets a second try
// first, converted: not every device lists what it really plays.
func (l *rendererLoop) notPlayed(err error) {
	m, g := l.m, l.playing
	if g.media.title != "" {
		err = fmt.Errorf("%s: %w", g.media.title, err)
	}
	m.mu.Lock()
	again := isSong(g.media.contentType) && g.item.refused == nil && !g.item.converted && g.item.status == "ready"
	if again {
		g.item.refused, g.item.status = err, "waiting"
	}
	m.mu.Unlock()
	if !again {
		l.failed("loadFailed", err)
		return
	}
	debugf("renderer: %v, so it is converted", err)
	l.stop()
	l.playing, l.next = nil, nil
	l.show(m.index)
}

// take notes what the device has to play from now on.
func (l *rendererLoop) take(g *given, at float64) {
	m, now := l.m, time.Now()
	m.mu.Lock()
	m.requestID++
	m.loadReq = m.requestID
	m.st = playerStatus{SessionID: m.requestID, PlayerState: "BUFFERING", CurrentTime: at, at: now}
	m.loaded = g.item
	m.mu.Unlock()
	m.orders.forget("seek")
	l.playing, l.next, l.photo = g, nil, g.photo
	l.started, l.confirmed, l.checked, l.seeks, l.heldSeeks, l.holds, l.held = false, false, false, 0, 0, 0, false
	l.start, l.settled = startup{began: now}, now.Add(settleTime)
}

// load gives the device an item. The next polls find out whether it plays it.
func (l *rendererLoop) load(it *queueItem) {
	m := l.m
	m.mu.Lock()
	g, at := give(it), m.startOf(it)
	if !g.photo && !m.hold.Load() {
		m.paused = false
	}
	m.mu.Unlock()
	// Some go on with the old song when they get a new one while they are
	// paused. Between photos the screen would only go dark.
	if !g.photo || !l.photo {
		l.stop()
	}
	l.take(g, at)
	l.touched = true
	m.srv.forget(g.media.url)
	l.order(true)
	l.prune() // of what played until now
	m.player.update(m)
}

// order has the device play the item, and gives it the address first when it
// may not have that. As long as it doesn't hear that it should stop, it gets no
// address: it could name that and go on with the old song.
func (l *rendererLoop) order(address bool) {
	s := &l.start
	s.err = nil
	if address {
		if l.loud {
			l.stop()
		}
		if l.loud {
			s.err = errStopLost
		} else {
			s.err = l.setAddress()
		}
		s.taken = s.err == nil
		if refused(s.err) {
			s.refusals++
		}
	}
	if s.err == nil {
		s.err = l.do("Play", "Speed", "1")
	}
	s.last = time.Now()
	if s.first.IsZero() {
		s.first = s.last
	}
	if s.err != nil {
		if s.taken {
			l.now("unknown") // it can have started all the same
			if l.playing.photo && stillBusy(s.err) {
				l.begin()
			}
		}
		return
	}
	l.now("BUFFERING") // until it says otherwise
	if !l.m.srv.fetched.Load() && l.unreachable == nil {
		l.unreachable = time.After(unreachableAfter)
	}
	switch {
	case l.playing.photo:
		l.begin() // many show a photo and say they are stopped
	case l.m.hold.Load() && s.repeats == 0:
		l.held = !refused(l.do("Pause")) // before it sounds; most take it only later, once it plays
	}
}

func (l *rendererLoop) setAddress() error {
	media := l.playing.media
	args := []string{"CurrentURI", media.url, "CurrentURIMetaData", l.r.didl(media)}
	err := l.do("SetAVTransportURI", args...)
	if refused(err) && l.state != "" { // some only take it while stopped
		if l.stop(); l.loud {
			return errStopLost
		}
		err = l.do("SetAVTransportURI", args...)
	}
	if refused(err) && !notNow(err) { // or can't read the description
		args[3] = ""
		err = l.do("SetAVTransportURI", args...)
	}
	return err
}

// notNow says whether a device refuses something that it may take in a moment.
func notNow(err error) bool {
	var e *upnpError
	return errors.As(err, &e) && slices.Contains([]int{701, 705, 715}, e.code)
}

// starting looks after an item that wasn't seen playing yet: it waits for it,
// repeats an order that got lost, was refused or not followed, or gives up.
func (l *rendererLoop) starting(r report, whose address) {
	m, s := l.m, &l.start
	s.taken = s.taken || whose == current && !l.loud // also when it didn't answer that
	ours := s.taken && (whose == current || whose == unnamed)
	if whose == earlier && r.state == "PLAYING" && s.err == nil && time.Since(s.last) > repeatTime {
		ours, l.vague, l.noNext = true, true, true // the earlier one was stopped
	}
	waited, limit := time.Since(s.first), loadTime
	if r.state == "BUFFERING" {
		limit = stuckTime
	}
	switch {
	case ours && r.state == "PAUSED" && l.held && !m.hold.Load() && waited < limit: // resumed since
		l.held = !sent(l.do("Play", "Speed", "1"))
	case ours && (r.state == "PLAYING" || r.state == "PAUSED"):
		l.begin()
		l.follow(r)
	case r.state == "BUFFERING" && ours && waited < limit:
		m.mu.Lock()
		changed := m.phase != "casting"
		m.phase = "casting"
		m.mu.Unlock()
		if changed {
			l.changed()
		}
	case r.broken && r.state == "" && waited > settleTime:
		l.notPlayed(errors.New("the device reports an error"))
	case r.state == "" && waited > settleTime && m.srv.brokeOff(l.playing.media.url):
		l.failed("loadFailed", fmt.Errorf("%s: its server doesn't send it", l.playing.media.title))
	case r.state == "" && ours && l.playedOut(r):
		l.ended()
	case refused(s.err) && (s.refusals > 1 && !notNow(s.err) || waited > refuseTime):
		l.notPlayed(s.err)
	case waited > limit && whose == foreign:
		l.takenOver()
	case waited > limit && s.err != nil && !refused(s.err):
		l.failed("loadFailed", fmt.Errorf("%s: %w", l.playing.media.title, s.err))
	case waited > limit:
		l.notPlayed(errors.New("the device doesn't play it"))
	case r.state == "BUFFERING":
	case s.err != nil && (r.state == "" || !ours):
		l.order(!ours)
	case r.state == "" && time.Since(s.last) > repeatTime && s.repeats < 2:
		s.repeats++
		l.order(!ours)
	}
}

// playedOut says whether an item was over before the device was asked about it.
func (l *rendererLoop) playedOut(r report) bool {
	media := l.playing.media
	length := shorter(media.seconds, r.length)
	return length > 0 && l.start.err == nil && l.m.srv.wasSent(media.url) && time.Since(l.start.last).Seconds() > length+0.5
}

// shorter is the smaller of two lengths, of which either can be unknown (0).
func shorter(a, b float64) float64 {
	if a == 0 || b == 0 {
		return a + b
	}
	return min(a, b)
}

// begin notes that the device plays the item.
func (l *rendererLoop) begin() {
	m := l.m
	l.started, l.played, l.failures = true, true, 0
	if !l.playing.photo {
		return
	}
	m.hold.Store(false)
	m.mu.Lock()
	m.phase, m.startItem = "casting", nil
	m.st.PlayerState = photoState(m.paused)
	m.mu.Unlock()
	l.startTimer()
	l.changed()
}

func photoState(held bool) string {
	if held {
		return "PAUSED"
	}
	return "PLAYING"
}

// startTimer gives the photo on screen a new interval, unless the slideshow is
// held. It leaves the timer of a failed item alone.
func (l *rendererLoop) startTimer() {
	if l.playing == nil || !l.playing.photo || !l.started || l.pending != nil {
		return
	}
	l.advance = nil
	if l.m.autoAdvance() {
		l.advance = time.After(time.Duration(l.m.opts.Interval) * time.Second)
	}
}

// ended goes on when an item ends by itself.
func (l *rendererLoop) ended() {
	l.m.mu.Lock()
	i := l.m.afterEnd()
	l.m.mu.Unlock()
	l.goOn(i)
}

// goOn plays the item at i, or nothing more when that is -1.
func (l *rendererLoop) goOn(i int) {
	m := l.m
	photo := l.playing != nil && l.playing.photo
	switch {
	case photo && (i < 0 || i == m.index): // stays on screen
		if i >= 0 {
			l.startTimer()
		}
		m.h.emitState()
	case i >= 0:
		l.show(i)
	case len(m.items) == 1:
		l.end("", nil)
	default:
		l.playing, l.next = nil, nil
		m.mu.Lock()
		m.st.PlayerState, m.st.at, m.phase = "IDLE", time.Now(), "casting"
		m.mu.Unlock()
		l.changed()
	}
}

// takenOver ends the cast without stopping what plays now.
func (l *rendererLoop) takenOver() {
	l.touched = false
	l.end("receiverStopped", errors.New("another app plays on the device"))
}

// report is what the device says it does.
type report struct {
	state  string // PLAYING, BUFFERING, PAUSED, or "" when it is stopped
	broken bool   // it reports an error
	uri    string
	at     float64
	hasAt  bool // it said where it is
	length float64
}

var playerStates = map[string]string{"PLAYING": "PLAYING", "TRANSITIONING": "BUFFERING", "PAUSED_PLAYBACK": "PAUSED"}

func (l *rendererLoop) ask() (r report, ok bool) {
	r, err := l.askWithin(l.m.ctx)
	return r, err == nil || l.answered(err)
}

// askWithin asks until ctx ends. A refusal is an answer as well.
func (l *rendererLoop) askWithin(ctx context.Context) (r report, err error) {
	info, err := l.r.transport(ctx, "GetTransportInfo")
	if err != nil && !refused(err) {
		return r, err
	}
	l.answered(err)
	r.state, r.broken = playerStates[info["CurrentTransportState"]], info["CurrentTransportStatus"] == "ERROR_OCCURRED"
	l.now(r.state)
	if r.state == l.told {
		l.told = ""
	}
	if !l.noMedia && l.nearEnd(r.state) {
		media, err := l.r.transport(ctx, "GetMediaInfo")
		if err != nil && !refused(err) {
			return r, err
		}
		l.answered(err)
		// Only the next song counts: some always name the first they were given.
		if l.next != nil && l.whose(media["CurrentURI"]) == following {
			r.uri = media["CurrentURI"]
		}
		l.noMedia = err != nil
		return r, nil
	}
	where, err := l.r.transport(ctx, "GetPositionInfo")
	if err != nil && !refused(err) {
		return r, err
	}
	l.answered(err)
	r.uri = where["TrackURI"]
	r.at, r.hasAt = parseClock(where["RelTime"])
	r.length, _ = parseClock(where["TrackDuration"])
	return r, nil
}

// nearEnd says whether a song is about to end. Some Samsung TVs stop answering
// for ten seconds when they are asked for the position then.
func (l *rendererLoop) nearEnd(state string) bool {
	if l.playing == nil || l.playing.photo || !l.started || l.pending != nil || state == "PAUSED" {
		return false
	}
	length, past := l.pastEnd()
	return length > 0 && math.Abs(past) < endSlack
}

// pastEnd is the length of what plays, 0 when it isn't known, and how many
// seconds ago it should have ended, which is negative before that.
func (l *rendererLoop) pastEnd() (length, past float64) {
	at := l.m.position()
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	// A device guesses the length of some songs too long.
	length = shorter(l.m.st.Duration, l.playing.media.seconds)
	return length, at - length
}

// address is whose address the device names as what it plays.
type address int

const (
	unnamed address = iota
	current
	following
	earlier // one of ours from before
	foreign // of another app
)

func (l *rendererLoop) whose(uri string) address {
	is := func(g *given) bool { return g != nil && strings.HasSuffix(uri, path.Base(g.media.url)) }
	switch {
	case uri == "" || uri == "NOT_IMPLEMENTED":
		return unnamed
	case !strings.Contains(uri, l.m.srv.prefix):
		return foreign
	case l.vague:
		return unnamed
	case is(l.playing):
		return current
	case is(l.next):
		return following
	}
	return earlier
}

func (l *rendererLoop) poll() {
	r, ok := l.ask()
	if !ok {
		return
	}
	defer l.again(r.state) // once it is known whether the song is still the same
	if l.polls++; l.polls%5 == 0 {
		l.pollVolume()
	}
	if !l.touched {
		return
	}
	whose := l.whose(r.uri)
	if heard := fmt.Sprintf("%q, plays %s", r.state, [...]string{"something", "our item", "the next one", "an earlier one", "another app's"}[whose]); heard != l.heard {
		l.heard = heard
		debugf("renderer: is %s", heard)
	}
	l.confirmed = l.confirmed || whose == current && !l.loud
	switch {
	case whose == foreign && (l.confirmed || l.started):
		l.takenOver()
	// What plays after a lost stop was there before the cast, unless that has played.
	case whose == foreign && r.state == "PLAYING" && (l.loud && l.played || !l.loud && l.playing == nil):
		l.takenOver()
	case l.playing == nil && l.loud && whose != foreign:
		l.stop()
	case l.playing == nil || l.pending != nil:
	case !l.started:
		l.starting(r, whose)
	case whose == following:
		l.wentOn(r)
	case whose == earlier && l.confirmed:
		l.stop() // it had a song from before a jump to go on with
		l.ended()
	default:
		if whose == earlier && time.Now().After(l.settled) {
			l.vague, l.noNext = true, true
		}
		l.follow(r)
	}
}

// asksFor is the state a command leads to.
var asksFor = map[string]string{"pause": "PAUSED", "resume": "PLAYING"}

// again repeats what the device missed. What it refused waits while it loads,
// and while it says it already does what was asked: some name the old state for
// a moment. Only the first repeat comes at once, since some refuse for seconds.
func (l *rendererLoop) again(state string) {
	o := l.m.orders
	for kind, goal := range asksFor {
		if r := o.refusal(kind); state == goal && r.times > 0 && time.Since(r.last) > settleTime {
			o.forget(kind)
		}
	}
	o.again(func(c command, r refusal) bool {
		if r.times == 0 {
			return true
		}
		due := r.times == 1 || time.Since(r.last) >= rendererPoll
		return due && (state == "PLAYING" || state == "PAUSED") && state != asksFor[c.Cmd]
	})
}

func (l *rendererLoop) pollVolume() {
	m := l.m
	if !l.r.ranged {
		l.r.learnRange(m.ctx) // no volume is set before canVolume says so
	}
	level, ok := l.r.volume(m.ctx)
	m.mu.Lock()
	changed := ok && (m.volume != level || !m.canVolume) && time.Since(l.r.volumeSet) > settleTime
	if changed {
		m.volume, m.canVolume = level, true
	}
	m.mu.Unlock()
	if changed {
		m.h.emitState()
	}
}

// wentOn follows the device to the item it was given ahead.
func (l *rendererLoop) wentOn(r report) {
	m, g := l.m, l.next
	at := 0.0
	if r.hasAt && l.fromStart(r.at) {
		at = r.at
	}
	m.mu.Lock()
	i := m.afterEnd()
	wanted := i >= 0 && m.items[i] == g.item
	if wanted {
		if m.showing(i) == nil {
			m.mu.Unlock()
			return
		}
		m.itemLeft = m.opts.Times
	}
	m.mu.Unlock()
	if !wanted { // the queue changed since
		l.stop()
		l.goOn(i)
		return
	}
	l.take(g, at)
	l.start.first, l.start.last, l.start.taken = l.start.began, l.start.began, true
	l.prune()
	m.prepareAhead()
	if r.state == "PLAYING" || r.state == "PAUSED" {
		l.begin()
		l.follow(r)
	} else {
		l.changed()
	}
}

// fromStart says whether a position fits an item that began when the current
// one should have ended.
func (l *rendererLoop) fromStart(at float64) bool {
	_, past := l.pastEnd()
	return at < max(past, 0)+endSlack
}

// follow takes over what the device reports about the item it plays.
func (l *rendererLoop) follow(r report) {
	m := l.m
	if l.playing.photo {
		return
	}
	length, past := l.pastEnd()
	atEnd := length > 0 && past >= -endSlack
	expected := m.position()
	settled := time.Now().After(l.settled)
	m.mu.Lock()
	known, moving := m.st.Duration, m.startOf(l.playing.item) > 0
	m.mu.Unlock()
	switch {
	case r.state == "":
		l.halted(r, length == 0, atEnd)
		return
	case r.state == "BUFFERING" && time.Since(l.since) > stuckTime:
		l.failed("loadFailed", fmt.Errorf("%s: the device got stuck", l.playing.media.title))
		return
	// Somebody can also have moved the song back to its start on the device.
	// Then its length is the same.
	case r.state == "PLAYING" && l.next != nil && atEnd && r.hasAt && settled &&
		l.fromStart(r.at) && expected-r.at > endSlack && (l.vague || r.length != known):
		l.vague, l.noNext = true, true
		l.wentOn(r)
		return
	}

	m.mu.Lock()
	was := m.st
	m.st.PlayerState = r.state
	if r.length > 0 {
		m.st.Duration = r.length
	}
	if r.state != "BUFFERING" {
		m.paused = r.state == "PAUSED" || m.hold.Load()
	}
	// The device counts in whole seconds; its position only counts where it
	// isn't what playing on from the last one gives.
	jumped := r.hasAt && settled && !moving && math.Abs(r.at-expected) > 1.5
	switch {
	case jumped:
		m.st.CurrentTime, m.st.at = r.at, time.Now()
	case r.state != was.PlayerState:
		m.st.CurrentTime, m.st.at = expected, time.Now()
	}
	changed := jumped || m.st.PlayerState != was.PlayerState || m.st.Duration != was.Duration || m.phase != "casting"
	m.phase = "casting"
	m.mu.Unlock()

	if r.hasAt && settled && !l.checked && !moving {
		l.checked = true
		if r.length == 0 && was.Duration > 0 { // that of the song before
			m.mu.Lock()
			m.st.Duration, changed = 0, true
			m.mu.Unlock()
		}
		// LinkPlay devices start a song where the last seek went.
		astray := l.sought > 2*endSlack && math.Abs(r.at-expected-l.sought) < endSlack
		l.sought = 0
		if astray {
			changed = l.seek(0) == nil || changed
		}
	}
	switch {
	// Paused first and moved then, it doesn't sound from its beginning.
	case r.state == "PLAYING" && m.hold.Load():
		l.holds++
		l.pause(command{Cmd: "pause"})
		m.mu.Lock()
		// Some refuse it right after the start, ignore it, or play on when they
		// are moved.
		again := l.holds < 5
		m.hold.Store(again)
		if !again && m.st.PlayerState != "PAUSED" {
			m.paused = false
		}
		m.mu.Unlock()
		changed = true
	case r.state == "PLAYING" && moving:
		changed = l.moveToStart() || changed
	case r.state == "PAUSED" && moving && l.heldSeeks < maxHeldSeeks:
		changed = l.moveHeld() || changed
	case r.state == "PAUSED" && settled:
		m.hold.Store(false) // done, by whoever it was
	}
	if changed {
		l.changed()
	} else {
		m.player.setPosition(m)
	}
	l.setNext()
}

// halted decides why a song stopped that did play.
func (l *rendererLoop) halted(r report, endless, atEnd bool) {
	m := l.m
	m.mu.Lock()
	paused := m.st.PlayerState == "PAUSED"
	m.mu.Unlock()
	switch {
	case !atEnd && time.Since(l.since) < rendererPoll/2: // some stop for a moment, such as to seek
	case paused:
		l.touched = false
		l.end("receiverStopped", errors.New("playback was stopped on the device"))
	case !atEnd && m.srv.brokeOff(l.playing.media.url), !atEnd && r.broken && time.Since(l.start.began) > settleTime:
		l.failed("loadFailed", fmt.Errorf("%s: it broke off", l.playing.media.title))
	case !atEnd && r.broken: // may be about the song before
	case !atEnd && !endless:
		l.touched = false
		l.end("receiverStopped", errors.New("playback was stopped on the device"))
	case l.next != nil && time.Since(l.since) < gapTime: // it may still go on
	default:
		l.ended()
	}
}

// moveToStart moves an item to where it has to begin. Some refuse that at
// first. It reports whether it is over.
func (l *rendererLoop) moveToStart() bool {
	m := l.m
	m.mu.Lock()
	at := m.startAt
	m.mu.Unlock()
	if at > 1 {
		err := l.seek(at)
		if err == nil || !refused(err) {
			return err == nil
		}
		if l.seeks++; l.seeks < 5 {
			return false
		}
	}
	m.mu.Lock()
	m.startItem = nil
	m.st.CurrentTime, m.st.at = time.Since(l.start.first).Seconds(), time.Now()
	m.mu.Unlock()
	return true
}

// moveHeld moves a paused item to where it has to begin. A device that can't do
// that is moved once it plays. It reports whether it is there.
func (l *rendererLoop) moveHeld() bool {
	m := l.m
	m.mu.Lock()
	at := m.startAt
	m.mu.Unlock()
	if at <= 1 {
		l.heldSeeks = maxHeldSeeks
		return false
	}
	err := l.seek(at)
	if refused(err) {
		l.heldSeeks++
	}
	return err == nil
}

// setNext tells the device what follows, so that it goes on without a gap. Only
// for one that names what it plays: else a change of songs would go unnoticed.
// When nothing follows any more, it keeps what it has and is stopped when it
// goes on with that: some stop at once when they get an empty address.
func (l *rendererLoop) setNext() {
	if l.playing == nil || l.playing.photo || l.pending != nil || !l.started || !l.confirmed || l.noNext {
		return
	}
	m := l.m
	m.mu.Lock()
	show, item := m.showLeft, m.itemLeft
	i := m.afterEnd()
	m.showLeft, m.itemLeft = show, item
	var want *given
	if i >= 0 && i != m.index && m.items[i].status == "ready" && !m.items[i].photo() {
		want = give(m.items[i])
	}
	m.mu.Unlock()
	if want == nil || l.next != nil && l.next.item == want.item && l.next.media.url == want.media.url {
		return
	}
	switch err := l.do("SetNextAVTransportURI", "NextURI", want.media.url, "NextURIMetaData", l.r.didl(want.media)); {
	case refused(err):
		l.noNext = true
	case sent(err):
		l.next = want
	}
}

func (l *rendererLoop) seek(to float64) error {
	m := l.m
	m.mu.Lock()
	if m.st.Duration > 0 {
		to = min(to, m.st.Duration)
	}
	m.mu.Unlock()
	to = math.Floor(max(to, 0))
	if err := l.do("Seek", "Unit", "REL_TIME", "Target", upnpClock(to)); !sent(err) {
		return err
	}
	m.mu.Lock()
	m.startItem = nil
	m.st.CurrentTime, m.st.at = to, time.Now()
	m.mu.Unlock()
	l.settled, l.checked, l.sought = time.Now().Add(settleTime), true, to
	return nil
}

// newItem drops what was meant for the item shown until now, when a command asks
// for another one. The device gets the full time to fetch that. A slideshow that
// goes on by itself doesn't start this wait over, or it would never end.
func (l *rendererLoop) newItem() {
	l.unreachable = nil
	l.m.hold.Store(false)
	l.m.orders.forget(forOneItem...)
}

// step goes delta items on, as far as there are any.
func (l *rendererLoop) step(delta int) {
	l.m.mu.Lock()
	to := l.m.place()
	moved := to.walk(delta)
	l.m.showLeft = to.left
	l.m.mu.Unlock()
	if moved {
		l.newItem()
		l.show(to.index)
	}
}

func (l *rendererLoop) command(c command) {
	m := l.m
	switch c.Cmd {
	case "step":
		l.step(c.Index)
	case "jump":
		if c.Index >= 0 && c.Index < len(m.items) {
			l.newItem()
			l.show(c.Index)
		}
	case "edit":
		other := m.edit(c.sources, c.Index)
		m.mu.Lock()
		m.refuseYouTube()
		m.mu.Unlock()
		if other {
			l.newItem()
			l.show(m.index)
			return
		}
		// The photo on screen may have had no timer: it was alone, or the last.
		if l.advance == nil {
			l.startTimer()
		}
		l.prune()
		m.prepareAhead()
		l.setNext()
		l.changed()
	case "repeat":
		m.mu.Lock()
		m.opts.Repeat, m.opts.Times = c.Repeat, max(c.Times, 0)
		m.showLeft, m.itemLeft = m.opts.Times, m.opts.Times
		m.mu.Unlock()
		m.prepareAhead()
		l.setNext()
		m.h.emitState()
	case "slideshow":
		m.mu.Lock()
		m.opts.Interval, m.paused = c.Interval, false
		m.hold.Store(false)
		if l.playing != nil && l.playing.photo && l.pending == nil {
			m.st.PlayerState = photoState(false)
		}
		m.mu.Unlock()
		l.startTimer()
		l.changed()
	case "pause", "resume":
		l.tryLater(c, l.pause(c))
		m.h.repeatState()
		l.changed()
	case "seek":
		l.tryLater(c, l.moveTo(c))
		m.h.repeatState()
		l.changed()
	}
}

// tryLater keeps a command the device refused, if it may take it in a moment and
// wasn't doing that already. Until it follows the opposite order, what it says
// can be the old state.
func (l *rendererLoop) tryLater(c command, err error) {
	l.m.mu.Lock()
	state := l.m.st.PlayerState
	l.m.mu.Unlock()
	old := l.told != "" && l.told != asksFor[c.Cmd] && time.Since(l.toldAt) < settleTime
	if notNow(err) && (state != asksFor[c.Cmd] || old) {
		l.m.orders.refuse(c)
	}
}

// pause also takes "resume". It returns what came of the order to the device.
func (l *rendererLoop) pause(c command) (err error) {
	m := l.m
	pause := c.Cmd == "pause"
	at := m.position()
	song := l.playing != nil && !l.playing.photo
	if song && l.started && (l.pending == nil || l.state != "") { // else an ended song would play again
		args := []string{"Pause"}
		if !pause {
			args = []string{"Play", "Speed", "1"}
		}
		if err = l.do(args[0], args[1:]...); !sent(err) {
			if !refused(err) {
				m.orders.miss(c)
			}
			if l.pending == nil {
				return err
			}
		}
	}
	// What isn't there yet is paused as soon as it plays.
	m.hold.Store(pause && (l.pending != nil || l.playing == nil || song && !l.started))
	m.mu.Lock()
	m.paused = pause
	switch {
	case l.pending != nil || l.playing == nil:
	case !song:
		m.st.PlayerState = photoState(pause)
	case l.started && pause:
		m.st.PlayerState, m.st.CurrentTime, m.st.at = "PAUSED", at, time.Now()
	case l.started:
		m.st.PlayerState, m.st.CurrentTime, m.st.at = "PLAYING", at, time.Now()
	}
	m.mu.Unlock()
	l.startTimer()
	return err
}

// moveTo follows a seek. An item that doesn't play yet begins there.
func (l *rendererLoop) moveTo(c command) error {
	m := l.m
	switch {
	case l.pending == nil && l.playing == nil: // nothing to move
	case l.pending != nil || !l.started:
		m.mu.Lock()
		m.startItem, m.startAt = m.items[m.index], max(c.Position, 0)
		m.st.CurrentTime = m.startAt
		m.mu.Unlock()
	case !l.playing.photo:
		err := l.seek(c.Position)
		if err != nil && !refused(err) {
			m.orders.miss(c)
		}
		return err
	}
	return nil
}
