package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Playing a queue on a DLNA renderer or a Sonos speaker. The device is told an
// address on the file server and fetches it. It reports nothing by itself, so
// the loop asks it once a second and works out from the answers whether an item
// ended, the device went on to the next one, or somebody else took it over.

const (
	filePort     = 47830 // tried first when the client names no port, so a firewall can let it in
	dlnaFeatures = "DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=01700000000000000000000000000000"
	// A song counts as played out when it stops this close to its end.
	endSlack = 3.0
	// Devices report the old position, volume or address for a moment after a
	// change, and take a while to load.
	settleTime  = 3 * time.Second
	loadTime    = 15 * time.Second
	startMisses = 3 // unanswered requests before the first song plays
)

// lostAfter is how long a device may be silent while it plays, such as while
// Wi-Fi changes access points.
var lostAfter = 30 * time.Second

var rendererPoll = time.Second // while playing; slower otherwise

var errNoMirror = errors.New("DLNA and Sonos devices only play files and links")

// refusedMirror is a mirroring cast to a device that only plays files.
type refusedMirror struct{ dev device }

func newRefusedMirror(d device) *refusedMirror { return &refusedMirror{d} }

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

// setFound replaces the devices one kind of discovery found, until ctx ends.
func (h *helper) setFound(ctx context.Context, how string, devs []device, noCast []string) {
	h.mu.Lock()
	if ctx.Err() != nil {
		h.mu.Unlock()
		return
	}
	if how == "mdns" {
		h.noCast = noCast
	}
	if h.found == nil {
		h.found = map[string][]device{}
	}
	h.found[how] = devs
	h.mergeFoundLocked()
	h.mu.Unlock()
	h.emitState()
}

// mergeFoundLocked lists what the searches found, and always the device that
// is cast to.
func (h *helper) mergeFoundLocked() {
	was := h.devices
	h.devices = map[string]device{}
	chromecasts := map[string]bool{}
	for _, d := range h.found["mdns"] {
		h.devices[d.ID] = d
		chromecasts[d.Host] = chromecasts[d.Host] || d.has("chromecast")
	}
	for _, d := range h.found["upnp"] {
		// A TV with both plays everything over Chromecast.
		if d.Protocol == "sonos" || !chromecasts[d.Host] {
			h.devices[d.ID] = d
		}
	}
	if h.sess != nil {
		id := h.sess.deviceID()
		if d, ok := was[id]; ok && h.devices[id].ID == "" {
			h.devices[id] = d
		}
	}
}

// newServer starts the file server for the device.
func (m *mediaSession) newServer(ip string) (*server, error) {
	if m.dev.upnp != nil {
		header := http.Header{"transferMode.dlna.org": {"Streaming"}, "contentFeatures.dlna.org": {dlnaFeatures}}
		if m.opts.Port == 0 {
			if srv, err := newServer(net.JoinHostPort(ip, strconv.Itoa(filePort)), m.dev.Host, header); err == nil {
				return srv, nil
			}
		}
		return newServer(net.JoinHostPort(ip, strconv.Itoa(m.opts.Port)), m.dev.Host, header)
	}
	return newServer(net.JoinHostPort(ip, strconv.Itoa(m.opts.Port)), m.dev.Host, nil)
}

// renderer controls one device.
type renderer struct {
	dev       *upnpDevice
	sink      []string // the media types it plays, empty when it doesn't say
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

// learn reads what the device plays and its volume range. Only a device that
// doesn't answer at all is an error.
func (r *renderer) learn(ctx context.Context) error {
	if s, ok := r.dev.services[svcConnection]; ok {
		answer, err := s.call(ctx, "GetProtocolInfo")
		if err != nil && !refused(err) {
			return err
		}
		r.sink = playableTypes(answer["Sink"])
	}
	if s, ok := r.dev.services[svcRendering]; ok && r.group == nil && s.scpd != "" {
		if data, err := upnpGet(ctx, s.scpd); err == nil {
			r.volumeMax = maxVolume(data)
		}
	}
	return nil
}

// playableTypes reads the list of protocol infos, "http-get:*:audio/mpeg:*,…".
func playableTypes(sink string) (types []string) {
	for _, info := range strings.Split(sink, ",") {
		f := strings.Split(strings.TrimSpace(info), ":")
		if len(f) < 3 || f[0] != "http-get" && f[0] != "*" {
			continue
		}
		t, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(f[2])), ";")
		if (t == "*" || t == "*/*" || strings.HasSuffix(t, "/*") || isMediaType(t)) && !slices.Contains(types, t) {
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
			if n, err := strconv.Atoi(strings.TrimSpace(v.Max)); v.Name == "Volume" && err == nil && n > 0 && n <= 1000 {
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
	{"audio/mp4", "audio/m4a", "audio/x-m4a", "audio/aac", "audio/x-aac", "audio/mp4a-latm"},
	{"audio/ogg", "application/ogg", "audio/x-ogg"},
	{"audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave"},
	{"video/x-matroska", "video/x-mkv"},
	{"video/mp2t", "video/vnd.dlna.mpeg-tts"},
	{"image/jpeg", "image/jpg"},
}

// accepts finds the name the device has for a media type, if it plays it. A
// device that lists nothing gets everything.
func (r *renderer) accepts(ct string) (string, bool) {
	if len(r.sink) == 0 {
		return ct, true
	}
	names := []string{ct}
	for _, same := range sameType {
		if slices.Contains(same, ct) {
			names = append(names, same...)
		}
	}
	for _, name := range names {
		if slices.Contains(r.sink, name) {
			return name, true
		}
	}
	kind, _, _ := strings.Cut(ct, "/")
	return ct, slices.ContainsFunc(r.sink, func(t string) bool { return t == "*" || t == "*/*" || t == kind+"/*" })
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

// prepareRelay makes a link ready: the device gets it from the file server.
func (m *mediaSession) prepareRelay(it *queueItem) error {
	ct, err := linkType(m.ctx, it.source)
	if err != nil {
		it.code = "loadFailed"
		return err
	}
	if strings.Contains(ct, "mpegurl") || strings.Contains(ct, "dash+xml") {
		it.code = "unsupportedLink"
		return errors.New("the parts of a segmented stream can't be passed on")
	}
	ct, ok := m.renderer.accepts(ct)
	if !ok {
		return fmt.Errorf("%s doesn't play %s", m.dev.Name, ct)
	}
	media := mediaInfo{url: m.server().relay(fmt.Sprintf("%p%s", it, extByType(ct)), it.source, ct), contentType: ct, title: it.title}
	m.describeSong(it, &media)
	m.mu.Lock()
	it.media = media
	m.mu.Unlock()
	return nil
}

// describeSong adds what the client said about an item, whose kind can be
// unknown. Subtitles have no common way to a renderer.
func (m *mediaSession) describeSong(it *queueItem, media *mediaInfo) {
	media.subURL = ""
	if media.artist == "" {
		media.artist = it.artist
	}
	if media.album == "" {
		media.album = it.album
	}
	if media.coverURL == "" {
		media.coverURL = m.artURL(it)
	}
}

func extByType(ct string) string {
	for _, ext := range []string{".mp3", ".flac", ".m4a", ".ogg", ".wav", ".mp4", ".webm", ".mkv", ".jpg", ".png"} {
		known := typeByExt(ext)
		if known == ct || slices.ContainsFunc(sameType, func(same []string) bool { return slices.Contains(same, known) && slices.Contains(same, ct) }) {
			return ext
		}
	}
	return ""
}

// songFormats are what a song is converted to, the first the device plays.
var songFormats = []struct{ contentType, ext, encoder string }{
	{"audio/flac", ".flac", "flacenc"},
	{"audio/mpeg", ".mp3", "lamemp3enc target=bitrate cbr=true bitrate=320"},
	{"audio/wav", ".wav", "wavenc"},
}

// fitRenderer checks a prepared file against what the device plays, and
// converts a song that it doesn't.
func (m *mediaSession) fitRenderer(it *queueItem, file, ct string) (string, string, error) {
	if name, ok := m.renderer.accepts(ct); ok {
		return file, name, nil
	}
	unsupported := fmt.Errorf("%s doesn't play %s", m.dev.Name, ct)
	if it.kind == "image" {
		return "", "", unsupported
	}
	if it.kind != "audio" { // a WebM file can be a song
		if v, _ := probeVideo(file); v.width > 0 {
			return "", "", unsupported
		}
	}
	for _, f := range songFormats {
		name, ok := m.renderer.accepts(f.contentType)
		if !ok {
			continue
		}
		element, _, _ := strings.Cut(f.encoder, " ")
		if !hasElement(element) {
			return "", "", &missingError{feature: "convert", missing: []string{"gst-plugins-good"}}
		}
		out, err := newCacheFile(strings.TrimSuffix(filepath.Base(file), path.Ext(file)) + f.ext)
		if err != nil {
			return "", "", err
		}
		it.files = append(it.files, out)
		err = runGst(m.ctx, "filesrc name=src ! decodebin ! audioconvert ! audioresample ! "+
			"audio/x-raw,format=S16LE,channels=[1,2],rate={44100,48000} ! "+f.encoder+" ! filesink name=sink",
			map[string]map[string]string{"src": {"location": file}, "sink": {"location": out}}, m.setItemProgress(it))
		return out, name, err
	}
	return "", "", unsupported
}

// didl describes an item to the device, for its display.
func didl(media mediaInfo) string {
	var b bytes.Buffer
	tag := func(name, value string) {
		if value != "" {
			b.WriteString("<" + name + ">")
			xml.EscapeText(&b, []byte(value))
			b.WriteString("</" + name + ">")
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
	b.WriteString(`<res protocolInfo="http-get:*:` + media.contentType + `:` + dlnaFeatures + `">`)
	xml.EscapeText(&b, []byte(media.url))
	b.WriteString("</res></item></DIDL-Lite>")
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

// rendererLoop is one queue playing on a device. Only its own goroutine
// touches it and gives the device orders, apart from the volume.
type rendererLoop struct {
	m *mediaSession
	r *renderer

	pending     *queueItem       // shown once it is prepared
	advance     <-chan time.Time // a photo is over, or a failed item was shown long enough
	unreachable <-chan time.Time

	playing   *queueItem // what the device was given, nil once it ended
	next      *queueItem // what it plays after that by itself
	noNext    bool       // it can't take a next item
	started   bool       // it played it
	confirmed bool       // it named our address as what it plays
	vague     bool       // it names an old address after going on by itself
	loadedAt  time.Time
	settled   time.Time // from then on its position counts again
	startAt   float64

	touched  bool             // it was given something of ours, so it is stopped at the end
	played   bool             // some song of this cast has
	misses   int              // unanswered requests in a row
	silent   time.Time        // when the first of them was
	again    <-chan time.Time // loads the item a silent device didn't take
	failures int              // items in a row that didn't play
	polls    int

	over bool // the session ends, with code and err
	code string
	err  error
}

func (l *rendererLoop) end(code string, err error) {
	if !l.over {
		l.over, l.code, l.err = true, code, err
	}
}

// answered keeps count of requests the device didn't answer.
func (l *rendererLoop) answered(err error) bool {
	if err == nil || refused(err) {
		l.misses = 0
		return true
	}
	if l.m.ctx.Err() == nil {
		if l.misses++; l.misses == 1 {
			l.silent = time.Now()
		}
		if !l.played && l.misses >= startMisses || l.played && time.Since(l.silent) >= lostAfter {
			l.end("deviceLost", err)
		}
	}
	return false
}

// do gives the device an order and reports whether it took it.
func (l *rendererLoop) do(action string, args ...string) error {
	_, err := l.r.transport(l.m.ctx, action, args...)
	if !l.answered(err) || err != nil {
		debugf("renderer: %v", err)
	}
	return err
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
	if err := r.learn(m.ctx); err != nil {
		return stopped("deviceLost", err)
	}
	level, canVolume := r.volume(m.ctx)
	m.mu.Lock()
	m.refuseYouTube()
	m.volume, m.canVolume, m.requestID = level, canVolume, 10
	m.renderer = r
	m.mu.Unlock()

	l := &rendererLoop{m: m, r: r, startAt: m.opts.StartAt}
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
	poll := time.NewTimer(rendererPoll)
	defer poll.Stop()
	for {
		if l.over {
			return stopped(l.code, l.err)
		}
		select {
		case <-m.ctx.Done():
			return "", nil
		case <-poll.C:
			l.poll()
			every := rendererPoll
			if m.status()["playerState"] == "PAUSED" || l.playing == nil {
				every *= 3
			}
			poll.Reset(every)
		case <-l.unreachable:
			l.unreachable = nil
			if !m.srv.fetched.Load() {
				l.end("serverUnreachable", fmt.Errorf("the device did not fetch anything from %s", m.srv.ln.Addr()))
			}
		case it := <-m.ready:
			if i := m.indexOf(it); it == l.pending && i >= 0 {
				l.show(i)
			}
		case <-l.again:
			l.show(m.index)
		case <-l.advance:
			l.advance = nil
			l.ended()
		case <-m.orders.added:
			if c, ok := m.orders.take(); ok {
				l.command(c)
			}
			poll.Reset(min(rendererPoll, 300*time.Millisecond))
		}
	}
}

func (l *rendererLoop) changed() {
	l.m.player.update(l.m)
	l.m.h.emitState()
}

// show plays the item at i, once it is prepared.
func (l *rendererLoop) show(i int) {
	m := l.m
	l.advance, l.again = nil, nil
	m.mu.Lock()
	if i != m.index {
		m.itemLeft = m.opts.Times
	}
	m.index = i
	it := m.items[i]
	status := it.status
	if status == "ready" {
		m.st = playerStatus{PlayerState: "BUFFERING", at: time.Now()}
	}
	m.mu.Unlock()
	m.prune()
	switch status {
	case "ready":
		l.pending = nil
		l.load(it)
	case "failed":
		l.pending = nil
		m.mu.Lock()
		code, err := it.code, it.err
		m.mu.Unlock()
		if m.allFailed() {
			l.end(code, err)
			return
		}
		m.setPhase("casting") // nothing may follow the last item
		l.failed(code, err)
	default:
		l.pending = it
		m.setPhase("converting")
	}
	m.prepareAhead()
	m.h.emitState()
}

// failed reports an item that can't be played and moves on after a moment.
func (l *rendererLoop) failed(code string, err error) {
	l.failures++
	l.playing, l.next = nil, nil
	if len(l.m.items) == 1 || l.failures > len(l.m.items) {
		l.end(code, err)
		return
	}
	l.m.h.emitError(code, err)
	l.advance = time.After(2 * rendererPoll)
}

func (l *rendererLoop) load(it *queueItem) {
	m := l.m
	m.mu.Lock()
	m.requestID++
	m.loadReq = m.requestID
	m.st = playerStatus{SessionID: m.requestID, PlayerState: "BUFFERING", at: time.Now()}
	photo, media := it.photo(), it.media
	if !photo {
		m.paused = false
	}
	m.mu.Unlock()
	l.playing, l.next, l.started, l.confirmed, l.touched = it, nil, false, false, true
	l.loadedAt, l.settled = time.Now(), time.Time{}

	args := []string{"CurrentURI", media.url, "CurrentURIMetaData", didl(media)}
	err := l.do("SetAVTransportURI", args...)
	if err != nil && m.ctx.Err() == nil {
		if refused(err) { // some only take it while stopped
			l.do("Stop")
		}
		err = l.do("SetAVTransportURI", args...)
	}
	if err == nil {
		err = l.play()
	}
	if err != nil && !refused(err) && m.ctx.Err() == nil {
		if !l.played {
			l.end("deviceLost", err)
			return
		}
		l.playing, l.again = nil, time.After(2*rendererPoll)
		return
	}
	switch {
	case m.ctx.Err() != nil:
	case refused(err):
		l.failed("loadFailed", fmt.Errorf("%s: %w", it.title, err))
	default:
		if !m.srv.fetched.Load() && l.unreachable == nil {
			l.unreachable = time.After(10 * time.Second)
		}
		if photo {
			m.setPhase("casting")
			if m.autoAdvance() {
				l.advance = time.After(time.Duration(m.opts.Interval) * time.Second)
			}
		}
	}
	m.player.update(m)
}

// play starts what was loaded. Some refuse while they still take in the address.
func (l *rendererLoop) play() (err error) {
	for range 4 {
		if err = l.do("Play", "Speed", "1"); !refused(err) {
			return err
		}
		select {
		case <-l.m.ctx.Done():
			return err
		case <-time.After(300 * time.Millisecond):
		}
	}
	return err
}

// ended goes on when an item ends by itself.
func (l *rendererLoop) ended() {
	m := l.m
	m.mu.Lock()
	i := m.afterEnd()
	photo := i == m.index && m.items[i].photo()
	m.mu.Unlock()
	switch {
	case i < 0 && len(m.items) == 1:
		l.end("", nil)
	case i < 0:
		l.playing, l.next = nil, nil
		m.mu.Lock()
		m.st.PlayerState, m.st.at = "IDLE", time.Now()
		m.mu.Unlock()
		m.setPhase("casting")
		l.changed()
	case photo: // stays for another interval
		if m.autoAdvance() {
			l.advance = time.After(time.Duration(m.opts.Interval) * time.Second)
		}
		m.h.emitState()
	default:
		l.show(i)
	}
}

func (l *rendererLoop) poll() {
	m := l.m
	info, err := l.r.transport(m.ctx, "GetTransportInfo")
	if !l.answered(err) {
		return
	}
	where, err := l.r.transport(m.ctx, "GetPositionInfo")
	if !l.answered(err) {
		return
	}
	if l.polls++; l.polls%5 == 0 {
		l.pollVolume()
	}
	if !l.touched {
		return
	}
	named := func(it *queueItem) bool {
		return it != nil && strings.HasSuffix(where["TrackURI"], path.Base(it.media.url))
	}
	fresh := time.Since(l.loadedAt) < loadTime
	switch uri := where["TrackURI"]; {
	case uri == "" || uri == "NOT_IMPLEMENTED":
	case !strings.Contains(uri, m.srv.prefix):
		if l.confirmed || !fresh {
			l.touched = false
			l.end("receiverStopped", errors.New("another app plays on the device"))
		}
		return
	case l.playing == nil:
		return
	case l.vague:
	case named(l.playing):
		l.confirmed = true
	case named(l.next) && l.pending != nil: // it plays until that is prepared
		l.playing, l.next = l.next, nil
	case named(l.next) && l.confirmed:
		l.wentOn(info, where)
		return
	default: // an item from before
		switch {
		case l.pending != nil:
		case l.confirmed:
			l.ended()
		case !fresh:
			l.failed("loadFailed", fmt.Errorf("%s: the device plays an earlier item", l.playing.title))
		}
		return
	}
	if l.playing != nil {
		l.follow(info, where)
	}
}

func (l *rendererLoop) pollVolume() {
	m := l.m
	level, ok := l.r.volume(m.ctx)
	m.mu.Lock()
	changed := ok && m.volume != level && time.Since(l.r.volumeSet) > settleTime
	if changed {
		m.volume = level
	}
	m.mu.Unlock()
	if changed {
		m.h.emitState()
	}
}

// wentOn follows the device to the item it was given ahead.
func (l *rendererLoop) wentOn(info, where map[string]string) {
	m := l.m
	it := l.next
	m.mu.Lock()
	i := m.afterEnd()
	if i < 0 || m.items[i] != it { // the queue changed and the device didn't take it
		m.mu.Unlock()
		if i >= 0 {
			l.show(i)
			return
		}
		l.do("Stop")
		l.ended()
		return
	}
	m.index, m.itemLeft = i, m.opts.Times
	m.requestID++
	m.loadReq = m.requestID
	m.st = playerStatus{SessionID: m.requestID, PlayerState: "BUFFERING", at: time.Now()}
	m.mu.Unlock()
	l.playing, l.next, l.started, l.loadedAt, l.settled = it, nil, false, time.Now(), time.Time{}
	m.prune()
	m.prepareAhead()
	l.follow(info, where)
	l.changed()
}

// follow takes over the state and position the device reports for the item it
// was given.
func (l *rendererLoop) follow(info, where map[string]string) {
	m := l.m
	it := l.playing
	m.mu.Lock()
	photo := it.photo()
	m.mu.Unlock()
	if photo {
		return // many show a photo and say they are stopped
	}
	state := map[string]string{"PLAYING": "PLAYING", "TRANSITIONING": "BUFFERING", "PAUSED_PLAYBACK": "PAUSED"}[info["CurrentTransportState"]]
	_, expected := m.position()
	at, hasPosition := parseClock(where["RelTime"])
	duration, _ := parseClock(where["TrackDuration"])

	m.mu.Lock()
	known := m.st.Duration
	m.mu.Unlock()
	atEnd := known > 0 && expected >= known-endSlack
	if state == "PLAYING" && l.next != nil && atEnd && hasPosition && at < endSlack && expected-at > endSlack && time.Now().After(l.settled) {
		l.vague, l.noNext = true, true
		l.wentOn(info, where)
		return
	}
	if state == "" {
		broken := info["CurrentTransportStatus"] == "ERROR_OCCURRED" || m.srv.brokeOff(it.media.url)
		switch {
		case l.pending != nil:
		case l.started && !atEnd && broken:
			l.failed("loadFailed", fmt.Errorf("%s: it broke off", it.title))
		case !l.started && (info["CurrentTransportStatus"] == "ERROR_OCCURRED" || time.Since(l.loadedAt) > loadTime):
			l.failed("loadFailed", fmt.Errorf("%s: the device doesn't play it", it.title))
		case !l.started:
		case known == 0 || atEnd:
			l.ended()
		default:
			l.touched = false
			l.end("receiverStopped", errors.New("playback was stopped on the device"))
		}
		return
	}

	m.mu.Lock()
	was := m.st
	m.st.PlayerState = state
	if duration > 0 {
		m.st.Duration = duration
	}
	if state != "BUFFERING" {
		m.paused = state == "PAUSED"
	}
	// The device counts in whole seconds; its position only counts where it
	// isn't what playing on from the last one gives.
	jumped := hasPosition && math.Abs(at-expected) > 1.5 && time.Now().After(l.settled)
	switch {
	case jumped:
		m.st.CurrentTime, m.st.at = at, time.Now()
	case state != was.PlayerState:
		m.st.CurrentTime, m.st.at = expected, time.Now()
	}
	changed := jumped || m.st.PlayerState != was.PlayerState || m.st.Duration != was.Duration || m.phase != "casting"
	m.phase = "casting"
	if l.pending != nil {
		m.phase = "converting"
	}
	m.mu.Unlock()

	if state == "PLAYING" {
		l.started, l.played, l.failures = true, true, 0
		if l.startAt > 1 {
			l.seek(l.startAt)
			changed = true
		}
		l.startAt = 0
	}
	if changed {
		l.changed()
	} else {
		m.player.setPosition(m)
	}
	if l.started {
		l.setNext()
	}
}

// setNext tells the device what follows, so that it goes on without a gap. Only
// for one that names what it plays: else a change of songs would go unnoticed.
func (l *rendererLoop) setNext() {
	if l.noNext || !l.confirmed || l.pending != nil {
		return
	}
	m := l.m
	m.mu.Lock()
	show, item := m.showLeft, m.itemLeft
	i := m.afterEnd()
	m.showLeft, m.itemLeft = show, item
	var want *queueItem
	if i >= 0 && i != m.index && m.items[i].status == "ready" && !m.items[i].photo() {
		want = m.items[i]
	}
	var media mediaInfo
	if want != nil {
		media = want.media
	}
	m.mu.Unlock()
	if want == l.next {
		return
	}
	uri, meta := "", ""
	if want != nil {
		uri, meta = media.url, didl(media)
	}
	switch err := l.do("SetNextAVTransportURI", "NextURI", uri, "NextURIMetaData", meta); {
	case refused(err):
		l.noNext = true
	case err == nil:
		l.next = want
	}
}

func (l *rendererLoop) seek(to float64) {
	m := l.m
	m.mu.Lock()
	if m.st.Duration > 0 {
		to = min(to, m.st.Duration)
	}
	m.mu.Unlock()
	to = math.Floor(max(to, 0))
	if l.do("Seek", "Unit", "REL_TIME", "Target", upnpClock(to)) != nil {
		return
	}
	m.mu.Lock()
	m.st.CurrentTime, m.st.at = to, time.Now()
	m.mu.Unlock()
	l.settled = time.Now().Add(settleTime)
}

// step goes delta items on, as far as there are any.
func (l *rendererLoop) step(delta int) {
	m := l.m
	one := 1
	if delta < 0 {
		one, delta = -1, -delta
	}
	m.mu.Lock()
	from, to := m.index, -1
	for range delta {
		i := m.stepTo(one)
		if i < 0 {
			break
		}
		m.index, to = i, i
	}
	m.index = from
	m.mu.Unlock()
	if to >= 0 {
		l.show(to)
	}
}

func (l *rendererLoop) command(c command) {
	m := l.m
	m.mu.Lock()
	photo := m.items[m.index].photo()
	m.mu.Unlock()
	advance := func() {
		l.advance = nil
		if photo && m.autoAdvance() {
			l.advance = time.After(time.Duration(m.opts.Interval) * time.Second)
		}
	}
	switch c.Cmd {
	case "step":
		l.step(c.Index)
	case "jump":
		if c.Index >= 0 && c.Index < len(m.items) {
			l.show(c.Index)
		}
	case "edit":
		if len(c.sources) == 0 {
			return
		}
		other := m.edit(c.sources, c.Index)
		m.mu.Lock()
		m.refuseYouTube()
		m.mu.Unlock()
		if other {
			l.show(m.index)
			return
		}
		if l.advance == nil && l.pending == nil {
			advance()
		}
		m.prune()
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
		m.mu.Unlock()
		advance()
		l.changed()
	case "pause", "resume":
		pause := c.Cmd == "pause"
		if !photo && l.playing != nil {
			_, at := m.position()
			args, state := []string{"Pause"}, "PAUSED"
			if !pause {
				args, state = []string{"Play", "Speed", "1"}, "PLAYING"
			}
			if l.do(args[0], args[1:]...) != nil {
				return
			}
			m.mu.Lock()
			m.st.PlayerState, m.st.CurrentTime, m.st.at = state, at, time.Now()
			m.mu.Unlock()
		}
		m.mu.Lock()
		m.paused = pause
		m.mu.Unlock()
		advance()
		l.changed()
	case "seek":
		if l.playing != nil && !photo {
			l.seek(c.Position)
			l.changed()
		}
	}
}
