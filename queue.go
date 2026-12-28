package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// mediaSession plays a queue of files and links on the cast device: a single
// file is a queue of one, a slideshow a queue with an interval. The device
// fetches and decodes each item itself; the helper only prepares what the
// device can't take as it is (MKV, too large or unsupported video, huge
// photos, HEIC), one or two items ahead so the next one shows at once.
// A YouTube link plays alone, in the device's YouTube app.
type mediaSession struct {
	h    *helper
	dev  device
	opts queueOptions

	since  time.Time
	ctx    context.Context
	cancel context.CancelFunc
	told   atomic.Bool // to stop
	done   chan struct{}
	ready  chan *queueItem // an item finished preparing

	mu        sync.Mutex
	items     []*queueItem
	all       []*queueItem // every item the queue has held, for the cleanup at the end
	index     int
	paused    bool // a slideshow's auto-advance is held
	showLeft  int  // repeats of the show still to come, when Times is set
	itemLeft  int  // repeats of the current item still to come, when Times is set
	phase     string
	st        playerStatus
	subsOn    bool
	volume    float64
	canVolume bool
	cast      *castConn
	transport string
	requestID int64
	loadReq   int64 // the LOAD whose answer names the media session
	working   bool  // the preparing goroutine runs
	preparing *queueItem
	dropIt    context.CancelFunc // ends preparing it
	prep      sync.WaitGroup
	srv       *server
	video     *queueItem // what the YouTube app plays, nil in the media app
	stopMpris func()
	player    *Player
	loaded    *queueItem // what st is about: another item is shown while that is prepared, or failed
	startItem *queueItem // begins at startAt, until the device has been told
	startAt   float64
	early     []request // for the current item, which the device hasn't loaded yet
	seeking   int64     // the request of a seek the device hasn't answered
	seekTo    float64
	hold      atomic.Bool // a renderer pauses what plays next as soon as it does
	orders    *orders     // commands that wait for the run loop
	doing     *command    // the one it carries out, until its item is shown or it is done
	renderer  *renderer   // while playing on a DLNA renderer or Sonos speaker
}

type queueOptions struct {
	Interval      int     // seconds per photo; 0 = advance by hand
	Loop          bool    // start over after the last item; Repeat "show" with Times 0 says the same
	Repeat        string  // what plays again when it ends: "show", "item", or "" for nothing
	Times         int     // how often it plays again; 0 until stopped
	ShrinkPhotos  bool    // compress photos above 4K to 4K JPEG; off sends originals
	ConvertVideos bool    // convert to formats the device plays: video above 4K or in other codecs, HEIC
	Port          int     // file server port
	StartAt       float64 // position in the first item, for a moved cast
	Paused        bool    // it doesn't play until it is resumed, for a moved cast
}

// queueSource is one item as a client sends it. The metadata is optional; a
// song file's own tags fill in what's missing.
type queueSource struct {
	Source string `json:"-"`
	Title  string `json:"title,omitempty"`
	Artist string `json:"artist,omitempty"`
	Album  string `json:"album,omitempty"`
	Art    string `json:"art,omitempty"` // http(s) link or absolute path of a cover
}

type queueItem struct {
	source    string // absolute path or http(s) link
	title     string
	named     bool   // the title came from the client, not the file or link
	artist    string // songs
	album     string
	art       string
	kind      string // image, video, audio, link, youtube
	status    string // waiting, preparing, ready, failed
	progress  float64
	media     mediaInfo
	files     []string // temporary files to delete
	origin    origin   // of the link
	artFrom   origin   // of the cover's link
	err       error
	code      string
	refused   error // why the device didn't play it as it is; it is converted then
	converted bool  // it is a song that didn't fit the device
}

// photo says whether the item stays on screen until the slideshow moves on. A
// link's content type is only known once it is prepared. Called with mu held.
func (it *queueItem) photo() bool {
	return it.kind == "image" || strings.HasPrefix(it.media.contentType, "image/")
}

var parameter = regexp.MustCompile(`[;?&][^=]*=`)

// linkTitle names a link without giving away more than its file or server. The
// end of a path without a known extension can be a token, and one with a
// parameter in it can hold one.
func linkTitle(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return "Link"
	}
	file := path.Base(u.Path)
	if typeByExt(file) == "" || parameter.MatchString(file) {
		file = ""
	}
	return cmp.Or(cleanText(file), cleanText(u.Hostname()), "Link")
}

func newQueueItem(src queueSource) *queueItem {
	source := src.Source
	it := &queueItem{source: source, title: filepath.Base(source), status: "waiting",
		artist: src.Artist, album: src.Album, art: src.Art}
	if isLink(source) {
		it.title = linkTitle(source)
	}
	if src.Title != "" {
		it.title, it.named = src.Title, true
	}
	ct := typeByExt(source)
	switch {
	case isLink(source):
		it.kind = "link"
		if _, ok := parseYouTube(source); ok {
			it.kind = "youtube"
		}
	case isHEIC(source), strings.HasPrefix(ct, "image/"):
		it.kind = "image"
	case strings.HasPrefix(ct, "audio/"):
		it.kind = "audio"
	default:
		it.kind = "video"
	}
	return it
}

func newMediaSession(h *helper, d device, sources []queueSource, index int, opts queueOptions) *mediaSession {
	ctx, cancel := context.WithCancel(context.Background())
	m := &mediaSession{h: h, dev: d, opts: opts, since: time.Now(), ctx: ctx, cancel: cancel, done: make(chan struct{}),
		orders: newOrders(), ready: make(chan *queueItem, 8), phase: "starting", index: index}
	for _, s := range sources {
		m.items = append(m.items, newQueueItem(s))
	}
	m.all = m.items
	if index < 0 || index >= len(m.items) {
		m.index = 0
	}
	m.startItem, m.startAt = m.items[m.index], opts.StartAt
	if m.opts.Repeat == "" && m.opts.Loop {
		m.opts.Repeat = "show"
	}
	m.showLeft, m.itemLeft = m.opts.Times, m.opts.Times
	if m.paused = opts.Paused; m.paused && d.upnp != nil {
		m.hold.Store(true)
	} else if m.paused {
		m.early = []request{{m.items[m.index], "PAUSE", nil}}
	}
	return m
}

func (m *mediaSession) deviceID() string { return m.dev.ID }

func (m *mediaSession) status() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	index := m.leadsTo()
	cur, st, phase, paused := m.items[index], m.st, m.phase, m.paused
	coming := index != m.index
	if coming {
		paused = paused && cur.photo() // a song plays then
		switch {
		case phase == "starting":
		case cur.status == "ready" || cur.status == "failed":
			phase = "casting"
		default:
			phase = "converting"
		}
	}
	if coming || cur != m.loaded { // the device may still play the one before
		st = playerStatus{PlayerState: st.PlayerState, CurrentTime: m.startOf(cur)}
		switch {
		case m.dev.upnp != nil && !coming: // says it already
		case phase == "starting" || phase == "authorizing":
		case cur.status == "failed":
			st.PlayerState = "IDLE"
		default:
			st.PlayerState = "BUFFERING"
		}
	}
	title := cur.title
	if st.Title != "" && !cur.named && (cur.kind == "youtube" || cur.kind == "link") {
		title = st.Title
	}
	at := int64(0)
	if !st.at.IsZero() {
		at = st.at.UnixMilli()
	}
	queue := make([]map[string]any, len(m.items))
	for i, it := range m.items {
		q := map[string]any{"source": it.source, "title": it.title, "artist": it.artist, "album": it.album, "kind": it.kind, "status": it.status, "progress": it.progress}
		if isLink(it.art) {
			q["art"] = it.art
		}
		if it.status == "failed" {
			q["error"] = it.code
			var miss *missingError
			if errors.As(it.err, &miss) {
				q["feature"], q["missing"] = miss.feature, miss.missing
				if len(miss.deps) > 0 {
					q["deps"] = miss.deps // 6
				}
			}
		}
		queue[i] = q
	}
	interval := m.opts.Interval
	if paused {
		interval = 0
	}
	return map[string]any{"kind": "media", "device": m.dev.ID, "name": m.dev.Name, "phase": phase, "since": m.since.Unix(),
		"title": title, "progress": cur.progress, "playerState": st.PlayerState, "position": st.CurrentTime,
		"positionAt": at, "duration": st.Duration, "rate": max(st.Rate, 1),
		"subtitles": cur.media.subURL != "", "subtitlesOn": m.subsOn, "volume": m.volume, "canVolume": m.canVolume,
		"queue": queue, "index": index, "interval": interval, "paused": paused,
		"loop": m.wraps(), "repeat": m.opts.Repeat, "times": m.opts.Times}
}

// leadsTo is the item that the commands waiting for a renderer lead to. That can
// take seconds to answer the one before. Called with mu held.
func (m *mediaSession) leadsTo() int {
	if m.dev.upnp == nil {
		return m.index
	}
	waiting := m.orders.list()
	if m.doing != nil && m.doing.Cmd != "edit" { // which has changed the queue by now
		waiting = append([]command{*m.doing}, waiting...)
	}
	at := m.place()
	for _, c := range waiting {
		switch c.Cmd {
		case "step":
			at.walk(c.Index)
		case "jump":
			if c.Index >= 0 && c.Index < at.items {
				at.index = c.Index
			}
		case "repeat":
			at.repeat, at.times, at.left = c.Repeat, max(c.Times, 0), max(c.Times, 0)
		case "edit":
			return at.index
		}
	}
	return at.index
}

// position is where the current item is now.
func (m *mediaSession) position() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.positionLocked()
}

func (m *mediaSession) positionLocked() float64 {
	cur := m.items[m.index]
	if cur != m.loaded {
		return m.startOf(cur)
	}
	at := m.st.CurrentTime
	if m.st.PlayerState == "PLAYING" && !m.st.at.IsZero() {
		at += time.Since(m.st.at).Seconds() * max(m.st.Rate, 1)
	}
	return at
}

// startOf is where an item begins that the device hasn't been moved to yet.
// Called with mu held.
func (m *mediaSession) startOf(it *queueItem) float64 {
	if it != m.startItem {
		return 0
	}
	return m.startAt
}

func (m *mediaSession) sources() []queueSource {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sourcesLocked()
}

func (m *mediaSession) sourcesLocked() []queueSource {
	s := make([]queueSource, len(m.items))
	for i, it := range m.items {
		s[i] = queueSource{Source: it.source, Artist: it.artist, Album: it.album, Art: it.art}
		if it.named {
			s[i].Title = it.title
		}
	}
	return s
}

func (m *mediaSession) setPhase(p string) {
	m.mu.Lock()
	m.phase = p
	m.mu.Unlock()
	m.h.emitState()
}

// Stop ends playback; run closes the media app on the device and cleans up.
func (m *mediaSession) Stop() { m.told.Store(true); m.cancel() }

func (m *mediaSession) Wait(d time.Duration) {
	select {
	case <-m.done:
	case <-time.After(d):
	}
}

func (m *mediaSession) SetVolume(level float64) {
	m.mu.Lock()
	if r := m.renderer; r != nil {
		if m.canVolume {
			r.want(level)
		}
		m.mu.Unlock()
		return
	}
	c, can := m.cast, m.canVolume
	m.requestID++
	id := m.requestID
	m.mu.Unlock()
	if c != nil && can {
		c.send(platformID, nsReceiver, map[string]any{"type": "SET_VOLUME", "volume": map[string]any{"level": level}, "requestId": id})
	}
}

// control hands a command to the run loop, which owns the queue.
func (m *mediaSession) control(c command) {
	if m.dev.upnp == nil {
		m.orders.put(c)
		return
	}
	m.mu.Lock()
	items := len(m.items)
	m.mu.Unlock()
	m.orders.add(c, items)
}

// take is the next command to carry out. A stopped session leaves the rest, for
// the one that goes on elsewhere.
func (m *mediaSession) take() (c command, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return c, false
	}
	if c, ok = m.orders.take(); ok {
		m.doing = &c
	}
	return c, ok
}

// did notes that a command is done, unless a stop could have cut it short.
func (m *mediaSession) did() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() == nil {
		m.doing = nil
	}
}

// staysPaused says whether the cast is paused after a move. A skip while it is
// paused plays the next video or song once that is there. Called with mu held.
func (m *mediaSession) staysPaused() bool {
	cur := m.items[m.index]
	return m.paused && (cur == m.loaded || cur.photo() || m.hold.Load() || m.holds(cur, "PAUSE"))
}

// unread takes the commands that a stopped session has left, first those for the
// item that it hadn't loaded, then the one it was at.
func (m *mediaSession) unread() (left []command) {
	m.mu.Lock()
	cur := m.items[m.index]
	for _, r := range m.early {
		switch {
		case r.it != cur:
		case r.typ == "SEEK":
			left = append(left, command{Cmd: "seek", Position: r.extra["currentTime"].(float64)})
		case r.typ == "EDIT_TRACKS_INFO":
			left = append(left, command{Cmd: "subtitles", On: len(r.extra["activeTrackIds"].([]int)) > 0})
		}
	}
	if cur == m.loaded && cur.media.subURL != "" && !m.subsOn && !m.holds(cur, "EDIT_TRACKS_INFO") {
		left = append(left, command{Cmd: "subtitles"}) // they come on with a new cast
	}
	if m.doing != nil {
		m.orders.putBack(*m.doing)
		m.doing = nil
	}
	m.mu.Unlock()
	m.orders.restore()
	for {
		c, ok := m.orders.take()
		if !ok {
			return left
		}
		if c.Cmd != "step" {
			left = append(left, c)
			continue
		}
		c.Cmd = "next"
		if c.Index < 0 {
			c.Cmd, c.Index = "previous", -c.Index
		}
		left = append(left, slices.Repeat([]command{c}, c.Index)...)
	}
}

// request is a media command for one item.
type request struct {
	it    *queueItem
	typ   string
	extra map[string]any
}

// send issues a media command for the current item, or keeps it until that is
// loaded. What still plays until then pauses and goes on as well.
func (m *mediaSession) send(typ string, extra map[string]any) {
	m.mu.Lock()
	c, tr, sid := m.cast, m.transport, m.st.SessionID
	waits, another := m.awaitsLoad(), m.loaded != m.items[m.index]
	if waits {
		cur := m.items[m.index]
		m.early = slices.DeleteFunc(m.early, func(r request) bool {
			return r.it != cur || r.typ == typ || r.typ == "PLAY" && typ == "PAUSE" || r.typ == "PAUSE" && typ == "PLAY"
		})
		m.early = append(m.early, request{cur, typ, extra})
	}
	m.requestID++
	id := m.requestID
	m.mu.Unlock()
	if c == nil || sid == 0 || waits && !(another && (typ == "PAUSE" || typ == "PLAY")) {
		return
	}
	req := map[string]any{"type": typ, "mediaSessionId": sid, "requestId": id}
	for k, v := range extra {
		req[k] = v
	}
	if typ == "SEEK" {
		m.mu.Lock()
		m.seeking, m.seekTo = id, extra["currentTime"].(float64)
		m.mu.Unlock()
	}
	c.send(tr, nsMedia, req)
}

// awaitsLoad says whether the device can't take commands for the current item
// yet. Called with mu held.
func (m *mediaSession) awaitsLoad() bool {
	return m.loaded != m.items[m.index] || m.st.SessionID == 0 || m.st.PlayerState == "IDLE" && m.st.IdleReason == ""
}

// holds says whether a command for an item waits until that is loaded. Called
// with mu held.
func (m *mediaSession) holds(it *queueItem, typ string) bool {
	return slices.ContainsFunc(m.early, func(r request) bool { return r.it == it && r.typ == typ })
}

// sendEarly issues what came before the current item was loaded.
func (m *mediaSession) sendEarly() {
	m.mu.Lock()
	var now []request
	if !m.awaitsLoad() {
		now, m.early = m.early, nil
	}
	now = slices.DeleteFunc(now, func(r request) bool { return r.it != m.loaded })
	m.mu.Unlock()
	for _, r := range now {
		m.send(r.typ, r.extra)
	}
}

// passPause hands a pause that waits for an item that failed to the one that plays
// after it. Called with mu held.
func (m *mediaSession) passPause(to *queueItem) {
	for i := range m.early {
		if m.early[i].typ == "PAUSE" {
			m.early[i].it = to
		}
	}
}

// silence stops the video or song that plays on when an item that can't be played
// is shown. Without its session, the answer isn't taken for a stop on the device.
func (m *mediaSession) silence() {
	m.mu.Lock()
	c, tr, sid := m.cast, m.transport, m.st.SessionID
	plays := m.loaded != nil && !m.loaded.photo() && sid != 0 && m.st.PlayerState != "IDLE"
	if plays {
		m.st = playerStatus{PlayerState: "IDLE", at: time.Now()}
	}
	m.requestID++
	id := m.requestID
	m.mu.Unlock()
	if plays {
		c.send(tr, nsMedia, map[string]any{"type": "STOP", "mediaSessionId": sid, "requestId": id})
	}
}

func (m *mediaSession) run() (code string, err error) {
	var undo cleanups
	defer func() {
		m.mu.Lock()
		m.cancel() // also when the device ended the session
		m.mu.Unlock()
		undo.run()
		// Opening the next file can hang for as long as its disk does. The next
		// cast doesn't wait for that, only the files that can be written until then.
		go func() {
			defer close(m.done)
			m.prep.Wait()
			m.mu.Lock()
			defer m.mu.Unlock()
			for _, it := range m.all {
				it.removeFiles()
			}
		}()
	}()
	stopped := func(c string, e error) (string, error) {
		if m.ctx.Err() != nil {
			return "", nil
		}
		return c, e
	}

	undo.add(func() {
		if m.srv != nil {
			m.srv.close()
		}
	})
	if m.dev.upnp != nil {
		return m.runRenderer(&undo, stopped)
	}
	if !m.dev.has("chromecast") {
		return "airplayNoMedia", errors.New("files and links play over Chromecast only")
	}
	youtube := onlyYouTube(m.sources())
	m.mu.Lock()
	markYouTube(m.items, nil)
	m.mu.Unlock()
	if !youtube {
		if code, err := m.serveFiles(m.sources()); err != nil {
			return code, err
		}
		// Start preparing while the device app launches.
		m.prepareAhead()
	}

	cast, err := dialCast(net.JoinHostPort(m.dev.Host, strconv.Itoa(m.dev.Port)))
	if err != nil {
		return stopped("deviceLost", err)
	}
	undo.add(cast.Close)
	m.mu.Lock()
	m.cast = cast
	m.mu.Unlock()
	if m.ctx.Err() != nil {
		return "", nil
	}
	var transport, sessionID string
	undo.add(func() {
		if sessionID != "" {
			cast.send(platformID, nsReceiver, map[string]any{"type": "STOP", "sessionId": sessionID, "requestId": 2})
			time.Sleep(200 * time.Millisecond)
		}
	})
	// launch starts the app the queue needs, replacing the one that runs.
	launch := func() (string, error) {
		app := defaultMediaAppID
		if youtube {
			app = youtubeAppID
		}
		tr, sid, st, code, err := launchApp(m.ctx, cast, app, func() { m.setPhase("authorizing") })
		sessionID = cmp.Or(sid, sessionID) // also with an error
		if err != nil {
			return code, err
		}
		transport = tr
		m.updateVolume(st)
		m.mu.Lock()
		m.transport = tr
		m.mu.Unlock()
		return "", nil
	}
	playYouTube := func() error {
		m.mu.Lock()
		m.video = m.items[m.index]
		m.subsOn, m.paused = false, m.paused && m.holds(m.video, "PAUSE") // the app itself can only start playing
		m.loaded = m.video
		yt, _ := parseYouTube(m.video.source)
		yt.start = max(yt.start, int(m.startOf(m.video)))
		m.st, m.startItem = playerStatus{follow: true, PlayerState: "BUFFERING", CurrentTime: float64(yt.start)}, nil
		m.seeking = 0
		m.mu.Unlock()
		if err := playOnYouTube(m.ctx, cast, transport, yt); err != nil {
			return err
		}
		cast.send(transport, nsMedia, map[string]any{"type": "GET_STATUS", "requestId": 9})
		return nil
	}
	if code, err := launch(); err != nil {
		return stopped(code, err)
	}
	m.mu.Lock()
	m.requestID = 10
	m.mu.Unlock()
	m.stopMpris = m.startMpris()
	undo.add(func() { m.stopMpris() })

	if youtube {
		if err := playYouTube(); err != nil {
			return stopped("youtubeFailed", err)
		}
	}

	var pending *queueItem // an item waiting to be shown once it's prepared
	var advance <-chan time.Time
	var failing bool // advance passes over an item that didn't play
	var unreachable <-chan time.Time
	var failCode string // why the cast has to end, with failErr
	var failErr error
	// switchApp replaces the running app; it reports false when that fails.
	switchApp := func(toYouTube bool) bool {
		youtube = toYouTube
		advance, failing, pending, unreachable = nil, false, nil, nil
		m.mu.Lock()
		m.st = playerStatus{}
		if !youtube {
			m.video = nil
			markYouTube(m.items, nil)
		}
		m.mu.Unlock()
		m.setPhase("starting")
		code, err := launch()
		failCode, failErr = code, err
		return err == nil
	}
	show := func(i int) {
		if youtube {
			m.mu.Lock()
			it, video := m.items[i], m.video
			m.mu.Unlock()
			switch {
			case it == video:
				return
			case it.kind == "youtube":
				// Not worth stopping the video for.
				m.h.emitError("youtubeInQueue", errors.New("YouTube links play alone"))
				return
			case !switchApp(false):
				return
			}
		}
		advance, failing = nil, false
		m.mu.Lock()
		it := m.showing(i)
		if it == nil {
			m.mu.Unlock()
			return
		}
		status, photo := it.status, it.photo()
		m.mu.Unlock()
		debugf("showing %d of %d: %q (%s)", i+1, len(m.items), it.title, status)
		m.prune()
		switch status {
		case "ready":
			pending = nil
			m.load(it)
			m.prune() // of what played until now
			if m.srv != nil && (it.kind != "link" || m.relays(it.source)) && unreachable == nil && !m.srv.fetched.Load() {
				unreachable = time.After(unreachableAfter)
			}
			if photo && m.autoAdvance() {
				advance = time.After(time.Duration(m.opts.Interval) * time.Second)
			}
		case "failed":
			pending = nil
			if m.allFailed() {
				failCode, failErr = it.code, it.err
				return
			}
			m.silence()
			m.setPhase("casting") // nothing may follow the last item
			m.h.emitError(it.code, it.err)
			if len(m.items) > 1 {
				advance, failing = time.After(2*time.Second), true
			}
		default:
			pending, unreachable = it, nil // the device has nothing to fetch meanwhile
		}
		m.prepareAhead()
		m.player.update(m)
		m.h.emitState()
	}
	// step moves by delta, wrapping while the show repeats; it reports false at an
	// end. Like every command for another item, it gives the device the full time
	// to fetch that. A slideshow doesn't start this wait over.
	step := func(delta int) bool {
		m.mu.Lock()
		if youtube {
			delta = m.pastYouTube(delta)
		}
		i := m.stepTo(delta)
		m.mu.Unlock()
		if i < 0 {
			return false
		}
		unreachable = nil
		show(i)
		return true
	}
	// ended moves on when an item ends by itself, which the repeat setting
	// decides; it reports false when nothing follows.
	ended := func() bool {
		m.mu.Lock()
		var i int
		if failing {
			failing = false
			if i = m.afterFailed(); i >= 0 {
				m.passPause(m.items[i])
			}
		} else {
			i = m.afterEnd()
		}
		photo := i == m.index && m.items[i].photo()
		m.mu.Unlock()
		if i < 0 {
			return false
		}
		// A repeated photo stays on screen for another interval.
		if photo {
			advance = nil // it has fired, and an edit starts a new one
			if m.autoAdvance() {
				advance = time.After(time.Duration(m.opts.Interval) * time.Second)
			}
			m.h.emitState()
			return true
		}
		show(i)
		return true
	}
	// startTimer gives the photo on screen a new interval, unless the slideshow
	// is held.
	startTimer := func() {
		if failing {
			return // passes over the item whatever the slideshow does
		}
		advance = nil
		m.mu.Lock()
		photo := m.items[m.index].photo()
		m.mu.Unlock()
		if photo && pending == nil && m.autoAdvance() {
			advance = time.After(time.Duration(m.opts.Interval) * time.Second)
		}
	}
	if !youtube {
		show(m.index)
	}

	var ticker *time.Ticker // updates the MPRIS position, only while it moves
	var position <-chan time.Time
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		switch ticking := m.ticking(); {
		case ticking && ticker == nil:
			ticker = time.NewTicker(500 * time.Millisecond)
			position = ticker.C
		case !ticking && ticker != nil:
			ticker.Stop()
			ticker, position = nil, nil
		}
		if failErr != nil {
			return stopped(failCode, failErr)
		}
		m.did()
		select {
		case <-m.ctx.Done():
			return "", nil
		case <-position:
			m.player.setPosition(m)
		case <-unreachable:
			unreachable = nil
			if !m.srv.fetched.Load() {
				return stopped("serverUnreachable", fmt.Errorf("the device did not fetch anything from %s", m.srv.ln.Addr()))
			}
		case it := <-m.ready:
			if it != pending {
				continue
			}
			if i := m.indexOf(it); i >= 0 {
				show(i)
			}
		case <-advance:
			if !ended() {
				advance = nil
			}
		case <-m.orders.added:
			c, _ := m.take()
			switch c.Cmd {
			case "next":
				step(1)
			case "previous":
				step(-1)
			case "jump":
				if c.Index >= 0 && c.Index < len(m.items) {
					unreachable = nil
					show(c.Index)
				}
			case "edit":
				if len(c.sources) == 0 {
					continue
				}
				// A YouTube link alone plays in the YouTube app, everything
				// else in the media app.
				wantYouTube := onlyYouTube(c.sources)
				if !wantYouTube {
					if code, err := m.serveFiles(c.sources); err != nil {
						m.h.emitError(code, err)
						continue
					}
				}
				changed := m.edit(c.sources, c.Index)
				// A YouTube video that stays at index plays on, and the app is
				// only replaced once something else is shown.
				if wantYouTube {
					switched := !youtube
					if switched && !switchApp(true) {
						continue
					}
					if switched || changed {
						if err := playYouTube(); err != nil {
							return stopped("youtubeFailed", err)
						}
					}
				} else if changed {
					if youtube && !switchApp(false) {
						continue
					}
					unreachable = nil
					show(m.index)
					continue
				}
				// The photo on screen may have had no timer: it was alone, or
				// the last. One that runs is left alone.
				if advance == nil {
					startTimer()
				}
				m.prune()
				m.prepareAhead()
				m.player.update(m)
				m.h.emitState()
			case "repeat":
				m.mu.Lock()
				m.opts.Repeat, m.opts.Times = c.Repeat, max(c.Times, 0)
				m.showLeft, m.itemLeft = m.opts.Times, m.opts.Times
				m.mu.Unlock()
				m.prepareAhead()
				m.h.emitState()
			case "slideshow":
				m.mu.Lock()
				m.opts.Interval, m.paused = c.Interval, false
				m.mu.Unlock()
				startTimer()
				m.player.update(m)
				m.h.emitState()
			case "pause":
				m.mu.Lock()
				m.paused = true
				m.mu.Unlock()
				startTimer()
				m.send("PAUSE", nil)
				m.player.update(m)
				m.h.emitState()
			case "resume":
				m.mu.Lock()
				m.paused = false
				m.mu.Unlock()
				m.send("PLAY", nil)
				startTimer()
				m.player.update(m)
				m.h.emitState()
			case "seek":
				m.send("SEEK", map[string]any{"currentTime": max(c.Position, 0)})
			case "subtitles":
				ids := []int{}
				if c.On {
					ids = []int{1}
				}
				m.mu.Lock()
				cur := m.items[m.index]
				m.subsOn = c.On && (cur != m.loaded || cur.media.subURL != "")
				m.mu.Unlock()
				m.send("EDIT_TRACKS_INFO", map[string]any{"activeTrackIds": ids})
				m.h.emitState()
			}
		case msg, ok := <-cast.msgs:
			if !ok {
				return stopped("deviceLost", fmt.Errorf("cast channel closed"))
			}
			switch {
			case msg.ns == nsMedia:
				m.mu.Lock()
				// Until the LOAD is answered, other statuses belong to the
				// media it replaced.
				if m.st.SessionID == 0 && !m.st.follow && requestIDOf(msg.payload) != m.loadReq {
					m.mu.Unlock()
					continue
				}
				idle, err := m.st.update(msg.payload)
				moved := m.seeking != 0 && requestIDOf(msg.payload) == m.seeking
				if moved {
					m.seeking = 0
				}
				cur := m.items[m.index]
				title, photo := cur.title, cur.photo()
				passedOver := cur.status == "failed" && cur != m.loaded
				if s := m.st.PlayerState; cur == m.loaded && !photo && (s == "PLAYING" || s == "PAUSED") && !m.holds(cur, "PAUSE") {
					m.paused = s == "PAUSED" // somebody can do that on the device
				}
				m.mu.Unlock()
				if moved {
					m.h.repeatState() // or refused to
				}
				if passedOver { // the item before had not answered its LOAD yet
					m.silence()
					if err != nil {
						continue // it doesn't matter any more
					}
				}
				m.sendEarly()
				m.player.update(m)
				if pending != nil && idle != "CANCELLED" {
					m.h.emitState()
					continue // the one before may go on or end meanwhile
				}
				if err != nil {
					if len(m.items) == 1 {
						return stopped("loadFailed", err)
					}
					m.mu.Lock()
					m.st, m.phase = playerStatus{PlayerState: "IDLE", at: time.Now()}, "casting" // nothing may follow the last item
					m.mu.Unlock()
					m.h.emitError("loadFailed", fmt.Errorf("%s: %w", title, err))
					m.player.update(m)
					m.h.emitState()
					advance, failing = time.After(2*time.Second), true
					continue
				}
				switch {
				case idle == "CANCELLED":
					return "", nil // stopped on the device
				case idle == "FINISHED" && youtube:
					// The YouTube app idles between playlist videos.
				case idle == "FINISHED" && !photo:
					if !ended() {
						if len(m.items) == 1 {
							return "", nil
						}
						m.setPhase("casting")
					}
					continue
				}
				m.setPhase("casting")
			case msg.ns == nsReceiver && typeOf(msg.payload) == "RECEIVER_STATUS":
				st := parseReceiverStatus(msg.payload)
				m.updateVolume(st)
				running := false
				for _, a := range st.Status.Applications {
					running = running || a.SessionID == sessionID
				}
				if !running {
					return stopped("receiverStopped", fmt.Errorf("the media app was closed on the device"))
				}
			case msg.ns == nsConnection && msg.src == transport && typeOf(msg.payload) == "CLOSE":
				return stopped("receiverStopped", fmt.Errorf("the device closed the media session"))
			}
		}
	}
}

func onlyYouTube(srcs []queueSource) bool {
	return len(srcs) == 1 && newQueueItem(srcs[0]).kind == "youtube"
}

// appSession is the session id of appID in a receiver status, or "".
func appSession(p []byte, appID string) string {
	for _, a := range parseReceiverStatus(p).Status.Applications {
		if a.AppID == appID && a.TransportID != "" {
			return a.SessionID
		}
	}
	return ""
}

// pastYouTube widens a step from the YouTube app past other YouTube links, which
// a queue can't play. Called with mu held.
func (m *mediaSession) pastYouTube(delta int) int {
	n := len(m.items)
	for k := 1; k < n; k++ {
		if m.items[((m.index+k*delta)%n+n)%n].kind != "youtube" {
			return k * delta
		}
	}
	return delta
}

// markYouTube fails the YouTube links that share the queue with other items,
// except the one playing; a link on its own needs no preparing.
func markYouTube(items []*queueItem, playing *queueItem) {
	for _, it := range items {
		switch {
		case it.kind != "youtube":
		case len(items) == 1 || it == playing:
			it.status, it.code, it.err = "ready", "", nil
		default:
			it.status, it.code, it.err = "failed", "youtubeInQueue", errors.New("YouTube links play alone")
		}
	}
}

// serveFiles starts the file server once the queue has something to serve: a
// file, a link that has to go through it, or a cover of either kind. A cover is
// no reason to fail.
func (m *mediaSession) serveFiles(srcs []queueSource) (code string, err error) {
	if m.srv != nil {
		return "", nil
	}
	items := slices.ContainsFunc(srcs, func(s queueSource) bool {
		return !isLink(s.Source) || m.relays(s.Source) && newQueueItem(s).kind == "link"
	})
	covers := slices.ContainsFunc(srcs, func(s queueSource) bool { return filepath.IsAbs(s.Art) || m.relays(s.Art) })
	if !items && !covers {
		return "", nil
	}
	code, err = m.startServer()
	if err != nil && !items {
		log.Printf("casting without covers: %v", err)
		return "", nil
	}
	return code, err
}

func (m *mediaSession) startServer() (code string, err error) {
	ip, err := sourceIP(m.dev.Host)
	if err != nil {
		return "deviceLost", err
	}
	srv, err := m.newServer(ip)
	if err != nil {
		return "portInUse", err
	}
	if m.dev.upnp != nil && m.dev.upnp.sonos {
		srv.wait = sonosWait
	}
	m.mu.Lock()
	m.srv = srv
	m.mu.Unlock()
	return "", nil
}

const filePort = 47830 // tried first when the client names no port, so a firewall can let it in

// newServer starts the file server for the device.
func (m *mediaSession) newServer(ip string) (*server, error) {
	var dlna func(contentType string) string
	if m.dev.upnp != nil {
		dlna = func(contentType string) string {
			m.mu.Lock()
			r := cmp.Or(m.renderer, &renderer{})
			m.mu.Unlock()
			return r.features(contentType)
		}
	}
	if m.opts.Port == 0 {
		if srv, err := newServer(net.JoinHostPort(ip, strconv.Itoa(filePort)), m.dev.Host, dlna); err == nil {
			return srv, nil
		}
	}
	return newServer(net.JoinHostPort(ip, strconv.Itoa(m.opts.Port)), m.dev.Host, dlna)
}

func (m *mediaSession) server() *server {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.srv
}

func (m *mediaSession) allFailed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !slices.ContainsFunc(m.items, func(it *queueItem) bool { return it.status != "failed" })
}

func (m *mediaSession) autoAdvance() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.opts.Interval > 0 && !m.paused && len(m.items) > 1
}

// load sends a prepared item to the device.
func (m *mediaSession) load(it *queueItem) {
	m.mu.Lock()
	m.requestID++
	id := m.requestID
	m.loadReq = id
	start := m.startOf(it)
	m.st, m.loaded, m.startItem, m.seeking = playerStatus{PlayerState: "BUFFERING", CurrentTime: start}, it, nil, 0
	if it.media.subURL == "" {
		m.early = slices.DeleteFunc(m.early, func(r request) bool { return r.typ == "EDIT_TRACKS_INFO" })
		m.subsOn = false
	} else if !m.holds(it, "EDIT_TRACKS_INFO") {
		m.subsOn = true
	}
	if !it.photo() && !m.holds(it, "PAUSE") {
		m.paused = false // a video or song plays as soon as it is loaded
	}
	c, tr, req := m.cast, m.transport, loadRequest(it.media, id, start)
	req["autoplay"] = it.photo() || !m.holds(it, "PAUSE")
	m.mu.Unlock()
	c.send(tr, nsMedia, req)
}

func requestIDOf(p []byte) int64 {
	var m struct {
		RequestID int64 `json:"requestId"`
	}
	json.Unmarshal(p, &m)
	return m.RequestID
}

// prepareAhead keeps the current item and the next ones prepared, one at a
// time: the current one first, then the next video or the next two photos.
func (m *mediaSession) prepareAhead() {
	m.mu.Lock()
	if m.preparing != nil && m.holdsUp(m.preparing) {
		m.dropIt()
	}
	if m.working || m.ctx.Err() != nil || m.srv == nil && !m.hasLinks() {
		m.mu.Unlock()
		return
	}
	m.working = true
	m.prep.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.prep.Done()
		for {
			m.mu.Lock()
			it := m.nextToPrepare()
			if it == nil || m.ctx.Err() != nil {
				m.working = false
				m.mu.Unlock()
				return
			}
			ctx, cancel := context.WithCancel(m.ctx)
			it.status = "preparing"
			had := len(it.files)
			m.preparing, m.dropIt = it, cancel
			m.mu.Unlock()
			m.h.emitState()

			err := m.prepare(ctx, it)
			dropped := err != nil && ctx.Err() != nil
			cancel()
			m.mu.Lock()
			m.preparing = nil
			var miss *missingError
			switch {
			case dropped:
				it.status, it.code, it.progress = "waiting", "", 0
			case err == nil:
				it.status = "ready"
			default:
				it.status, it.err = "failed", err
				if errors.As(err, &miss) {
					it.code = "missingDependency"
				} else if it.code == "" {
					it.code = "unsupportedFile"
				}
			}
			switch {
			case dropped || !slices.Contains(m.items, it):
				it.removeFiles()
			case err != nil: // what it had before can still be played
				deleteAll(it.files[had:])
				it.files = it.files[:had]
			}
			m.mu.Unlock()
			m.h.emitState()
			if dropped {
				continue
			}
			if err != nil {
				log.Printf("preparing %q: %v", it.title, err) // a link can be a secret
			}
			select {
			case m.ready <- it:
			case <-m.ctx.Done():
				return
			}
		}
	}()
}

// holdsUp says whether preparing it is of no use any more: it left the queue, or
// another item that is needed sooner waits for it. Called with mu held.
func (m *mediaSession) holdsUp(it *queueItem) bool {
	for _, other := range m.lookAhead() {
		switch {
		case other == it:
			return false
		case other.status == "waiting":
			return true
		}
	}
	return !slices.Contains(m.items, it)
}

// removeFiles deletes what was prepared. An item that could be played from it has
// to be prepared again then. Called with mu held.
func (it *queueItem) removeFiles() {
	deleteAll(it.files)
	asItIs := it.refused != nil && !it.converted
	if len(it.files) > 0 && (it.status == "ready" || it.status == "failed" && asItIs) {
		it.status = "waiting"
		if asItIs { // the device gets to try it before it is converted
			it.refused = nil
		}
	}
	it.files = nil
}

func deleteAll(files []string) {
	for _, f := range files {
		os.Remove(f)
	}
}

// artURL is where the device fetches an item's cover from the client: a file,
// and a link it can't open itself, over the file server.
func (m *mediaSession) artURL(it *queueItem) string {
	srv := m.server()
	switch {
	case m.relays(it.art):
		if srv != nil {
			return srv.relay(fmt.Sprintf("%p-art", it), it.art, "", &it.artFrom)
		}
	case isLink(it.art):
		return it.art
	case filepath.IsAbs(it.art) && srv != nil:
		if _, err := os.Stat(it.art); err == nil {
			return srv.add(fmt.Sprintf("%p-art%s", it, path.Ext(it.art)), it.art, typeByExt(it.art))
		}
	}
	return ""
}

func (m *mediaSession) hasLinks() bool {
	for _, it := range m.items {
		if it.kind == "link" {
			return true
		}
	}
	return false
}

// place is where a show is, to find out where commands lead.
type place struct {
	index, items int
	repeat       string
	times, left  int // of the show
}

// place is called with mu held.
func (m *mediaSession) place() place {
	return place{m.index, len(m.items), m.opts.Repeat, m.opts.Times, m.showLeft}
}

// wraps says whether the show starts over after its last item.
func (p *place) wraps() bool { return p.repeat == "show" && (p.times == 0 || p.left > 0) }

// step goes to the item delta away, wrapping around while the show repeats. Going
// past the last item uses up a repeat. At an end it stays and reports false.
func (p *place) step(delta int) bool {
	i, n := p.index+delta, p.items
	if i < 0 || i >= n {
		if !p.wraps() {
			return false
		}
		if delta > 0 && p.times > 0 {
			p.left--
		}
		i = (i%n + n) % n
	}
	p.index = i
	return true
}

// walk goes delta items on one by one, as far as there are any. It reports whether
// it got anywhere.
func (p *place) walk(delta int) (moved bool) {
	one := 1
	if delta < 0 {
		one, delta = -1, -delta
	}
	for range delta {
		if !p.step(one) {
			break
		}
		moved = true
	}
	return moved
}

// wraps is called with mu held.
func (m *mediaSession) wraps() bool {
	p := m.place()
	return p.wraps()
}

// stepTo is the item delta away from the current one, or -1 at an end. Called with
// mu held.
func (m *mediaSession) stepTo(delta int) int {
	p := m.place()
	if !p.step(delta) {
		return -1
	}
	m.showLeft = p.left
	return p.index
}

// showing makes the item at i the current one, which is all of a command that
// asks for it. Once the session is stopped it returns nil and leaves everything
// to the cast that goes on elsewhere, or that would move twice. Clients see the
// item together with what goes on, or it would seem to play already. Called with
// mu held.
func (m *mediaSession) showing(i int) *queueItem {
	if m.ctx.Err() != nil {
		return nil
	}
	m.doing = nil
	if i != m.index {
		m.itemLeft = m.opts.Times
	}
	m.index = i
	it := m.items[i]
	m.early = slices.DeleteFunc(m.early, func(r request) bool { return r.it != it })
	if it != m.startItem {
		m.startItem = nil
	}
	switch {
	case it.status != "ready" && it.status != "failed":
		m.phase = "converting"
	case m.phase == "converting":
		m.phase = "casting"
	}
	return it
}

// afterEnd is what plays when the current item ends by itself: the same one
// again while it repeats, otherwise the next one, or -1. Called with mu held.
func (m *mediaSession) afterEnd() int {
	it := m.items[m.index]
	if m.opts.Repeat == "item" && it.status != "failed" && (m.opts.Times == 0 || m.itemLeft > 0) {
		if m.opts.Times > 0 {
			m.itemLeft--
		}
		return m.index
	}
	return m.afterFailed()
}

// afterFailed is afterEnd for an item that can't be played, which isn't
// repeated. Called with mu held.
func (m *mediaSession) afterFailed() int {
	it := m.items[m.index]
	i := m.stepTo(1)
	// A cast that started on items it can't play tries the earlier ones too.
	if i < 0 && it.status == "failed" && m.loadReq == 0 {
		i = slices.IndexFunc(m.items, func(it *queueItem) bool { return it.status != "failed" })
	}
	return i
}

// lookAhead lists the items to have prepared, the one needed first in front.
// Called with mu held.
func (m *mediaSession) lookAhead() (near []*queueItem) {
	n := len(m.items)
	for ahead := 0; ahead <= 2 && ahead < n; ahead++ {
		i := m.index + ahead
		if i >= n {
			if !m.wraps() {
				break
			}
			i %= n
		}
		if ahead == 2 && m.items[i].kind != "image" {
			break // converting a video two ahead would compete with the current one
		}
		near = append(near, m.items[i])
	}
	return near
}

// nextToPrepare is nil when nothing waits. Called with mu held.
func (m *mediaSession) nextToPrepare() *queueItem {
	for _, it := range m.lookAhead() {
		if it.status == "waiting" {
			return it
		}
	}
	return nil
}

// prune frees the prepared copies of items left well behind, so a long
// slideshow doesn't fill the cache, and of those an edit dropped. What the
// device plays, or has got to play next, stays.
func (m *mediaSession) prune(next ...*queueItem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.items)
	for _, it := range m.all {
		if it.status == "preparing" || len(it.files) == 0 || it == m.loaded || slices.Contains(next, it) {
			continue
		}
		i := slices.Index(m.items, it)
		// When looping, the items at the start are also the ones coming up.
		far := m.index-i > 2
		if m.wraps() {
			behind := (m.index - i + n) % n
			far = behind > 2 && behind < n-2
		}
		if i < 0 || far && (it.status == "ready" || it.status == "failed") {
			it.removeFiles()
		}
	}
}

// edit replaces the queue with srcs, shown from index. Items still in it keep
// what was prepared for them, and the current one keeps playing when it is
// at index. It reports whether the device has to show another item.
func (m *mediaSession) edit(srcs []queueSource, index int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.items[m.index]
	index = max(0, min(index, len(srcs)-1))
	unused := slices.Clone(m.items)
	take := func(src string, want *queueItem) *queueItem {
		for i, it := range unused {
			if it != nil && it.source == src && (want == nil || it == want) {
				unused[i] = nil
				return it
			}
		}
		return nil
	}
	items := make([]*queueItem, len(srcs))
	if srcs[index].Source == cur.source {
		items[index] = take(cur.source, cur)
	}
	for i, src := range srcs {
		if items[i] != nil {
			continue
		}
		if items[i] = take(src.Source, nil); items[i] == nil {
			items[i] = newQueueItem(src)
			m.all = append(m.all, items[i])
		}
	}
	markYouTube(items, m.video)
	m.items, m.index = items, index
	if items[index] == cur {
		return false
	}
	m.itemLeft = m.opts.Times
	return true
}

// indexOf is where an item is in the queue now, or -1 once it was dropped.
func (m *mediaSession) indexOf(it *queueItem) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Index(m.items, it)
}

func (m *mediaSession) setItemProgress(it *queueItem) func(float64) {
	return func(p float64) {
		m.mu.Lock()
		it.progress = p
		m.mu.Unlock()
		m.h.emitState()
	}
}

// prepare makes one item ready to load: its URL on the file server, after
// any conversion the device needs.
func (m *mediaSession) prepare(ctx context.Context, it *queueItem) error {
	if it.kind == "link" && m.relays(it.source) {
		return m.prepareRelay(ctx, it)
	}
	if it.kind == "link" {
		media := mediaInfo{url: it.source, contentType: remoteType(ctx, it.source, &it.origin), title: it.title,
			artist: it.artist, album: it.album, coverURL: m.artURL(it)}
		m.mu.Lock()
		it.media = media
		m.mu.Unlock()
		return nil
	}
	if _, err := os.Stat(it.source); err != nil {
		return err
	}
	var file, ct string
	var err error
	if it.kind == "image" {
		file, ct, err = m.prepareImage(ctx, it)
	} else {
		file, ct, err = m.prepareVideo(ctx, it)
	}
	if err == nil && m.dev.upnp != nil {
		file, ct, err = m.fitRenderer(ctx, it, file, ct)
	}
	if err != nil {
		return err
	}
	media := mediaInfo{url: m.srv.add(fmt.Sprintf("%p%s", it, path.Ext(file)), file, ct), contentType: ct, title: it.title}
	// Only this goroutine writes these, but status reads them, so they are
	// stored at the end under the lock.
	title, artist, album := it.title, it.artist, it.album
	if it.kind == "audio" {
		song := probeSong(it.source)
		if song.title != "" && !it.named {
			title = song.title
		}
		artist = cmp.Or(artist, song.artist)
		album = cmp.Or(album, song.album)
		media.title, media.artist, media.album = title, artist, album
		switch cover := folderCover(it.source); {
		case it.art != "":
			media.coverURL = m.artURL(it)
		case song.cover != nil:
			media.coverURL = m.srv.addBytes(fmt.Sprintf("%p-cover", it), song.cover, song.coverType)
		case cover != "":
			media.coverURL = m.srv.add(fmt.Sprintf("%p-cover%s", it, path.Ext(cover)), cover, typeByExt(cover))
		}
	}
	if it.kind == "video" {
		if sub := sidecarSubtitle(it.source); sub != "" {
			if vtt, err := loadSubtitle(sub); err == nil {
				media.subURL, media.subLang = m.srv.addBytes(fmt.Sprintf("%p.vtt", it), vtt, "text/vtt"), "und"
			}
		}
	}
	if m.dev.upnp != nil {
		m.describeSong(it, &media)
	}
	m.mu.Lock()
	it.media, it.title, it.artist, it.album = media, title, artist, album
	m.mu.Unlock()
	return nil
}

func (m *mediaSession) playsMP4() bool {
	_, ok := m.renderer.accepts("video/mp4")
	return ok
}

// prepareVideo converts what the device can't play, remuxes MKV so it can
// seek, and passes everything else through untouched.
func (m *mediaSession) prepareVideo(ctx context.Context, it *queueItem) (string, string, error) {
	file, ct := it.source, typeByExt(it.source)
	if it.kind == "video" {
		v, err := probeVideo(file)
		switch {
		case err != nil:
			log.Printf("probe %s: %v", file, err)
		case v.needsConvert() && !m.opts.ConvertVideos:
			return "", "", fmt.Errorf("%dx%d %s needs converting, which is off", v.width, v.height, v.codec)
		case v.width > 0 && !m.playsMP4() && (v.needsConvert() || isMatroska(file) && !m.renderer.takes("video/x-matroska")):
			return "", "", fmt.Errorf("%s plays no videos", m.dev.Name)
		case v.needsConvert():
			if err := need("convert"); err != nil {
				return "", "", err
			}
			out, err := convertVideo(ctx, file, v, m.setItemProgress(it))
			if out != "" {
				it.files = append(it.files, out, out+".part")
			}
			return out, "video/mp4", err
		}
	}
	if isMatroska(file) && !m.renderer.takes("video/x-matroska") {
		if err := need("mkv"); err != nil {
			return "", "", err
		}
		out, err := remuxMKV(ctx, file, "auto", -1)
		if out != "" {
			it.files = append(it.files, out, out+".part")
		}
		return out, "video/mp4", err
	}
	if ct == "" {
		return "", "", fmt.Errorf("unknown file type %q", filepath.Ext(file))
	}
	return file, ct, nil
}

// prepareImage decodes HEIC and shrinks photos larger than 4K, which the
// device would otherwise download and scale itself, slowly.
func (m *mediaSession) prepareImage(ctx context.Context, it *queueItem) (string, string, error) {
	file := it.source
	if isHEIC(file) {
		if !m.opts.ConvertVideos {
			return "", "", errors.New("HEIC needs converting, which is off")
		}
		if err := need("heic"); err != nil {
			return "", "", err
		}
		out, err := cacheFile(fmt.Sprintf("%p.jpg", it))
		if err != nil {
			return "", "", err
		}
		it.files = append(it.files, out)
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		tool := heifTool()
		if b, err := exec.CommandContext(ctx, tool, "-q", "90", file, out).CombinedOutput(); err != nil {
			return "", "", fmt.Errorf("%s: %v: %s", tool, err, strings.TrimSpace(string(b)))
		}
		file = out
	}
	ct := typeByExt(file)
	if !m.opts.ShrinkPhotos || !needsShrink(file) {
		return file, ct, nil
	}
	if err := need("photos"); err != nil {
		log.Printf("sending %s as it is: %v", file, err)
		return file, ct, nil
	}
	out, err := cacheFile(fmt.Sprintf("%p-4k.jpg", it))
	if err != nil {
		return "", "", err
	}
	it.files = append(it.files, out)
	shrinking, cancel := context.WithTimeout(ctx, photoTime) // some broken files never end
	defer cancel()
	// videoflip applies the camera's orientation tag; the caps let videoscale
	// pick the largest size within 4K that keeps the aspect ratio.
	err = runGst(shrinking, "filesrc name=src ! decodebin ! videoflip video-direction=auto ! videoconvert ! videoscale ! "+
		"video/x-raw,width=[1,3840],height=[1,2160],pixel-aspect-ratio=1/1 ! jpegenc quality=90 snapshot=true ! filesink name=sink",
		map[string]map[string]string{"src": {"location": file}, "sink": {"location": out}}, nil)
	if err != nil && shrinking.Err() != nil && ctx.Err() == nil {
		log.Printf("sending %s as it is: shrinking it takes too long", file)
		os.Remove(out)
		return file, ct, nil
	}
	if err != nil {
		return "", "", err
	}
	return out, "image/jpeg", nil
}

var photoTime = time.Minute // tests shorten it

// needsShrink: photos above 4K, or big files, load slowly on the device.
func needsShrink(file string) bool {
	st, err := os.Stat(file)
	if err != nil {
		return false
	}
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return st.Size() > 4<<20 // WebP and other formats Go doesn't read
	}
	return cfg.Width*cfg.Height > maxPixels || st.Size() > 4<<20
}

func isHEIC(file string) bool {
	switch strings.ToLower(filepath.Ext(file)) {
	case ".heic", ".heif":
		return true
	}
	return false
}

func (m *mediaSession) updateVolume(st receiverStatus) {
	v := st.Status.Volume
	if v == nil {
		return
	}
	m.mu.Lock()
	changed := m.volume != v.Level || m.canVolume != (v.ControlType != "fixed")
	m.volume, m.canVolume = v.Level, v.ControlType != "fixed"
	m.mu.Unlock()
	if changed {
		m.h.emitState()
	}
}
