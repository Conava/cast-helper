// Command cast-helper casts the screen to Chromecast and AirPlay devices, and
// media to Chromecast, DLNA and Sonos devices. Clients send one JSON command per
// line and get one JSON event per line; PROTOCOL.md lists them.
//
//	cast-helper          talks over stdin and stdout, exits when stdin closes
//	cast-helper serve    the shared helper, on a socket in $XDG_RUNTIME_DIR
//	cast-helper attach   connects stdin and stdout to it, starting it if needed
//	cast-helper install-missing [all|required]   installs what's missing, in a terminal
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// device is one TV or speaker. One that speaks Chromecast and AirPlay is a
// single device: it keeps its Chromecast id and lists both protocols. So is one
// with AirPlay and DLNA, with its AirPlay id.
type device struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Model       string   `json:"model"`
	Protocol    string   `json:"protocol"` // what plays files: chromecast when there is one
	Protocols   []string `json:"protocols"`
	Host        string   `json:"-"`
	Port        int      `json:"-"` // Cast control port
	AirplayPort int      `json:"-"`
	Speakers    int      `json:"speakers,omitempty"` // 9: in a Sonos group

	upnp *upnpDevice // DLNA renderers and Sonos speakers
	also []string    // the ids of its other entries, such as DLNA for a TV with AirPlay
	seen time.Time   // when it was first listed
}

func (d device) has(protocol string) bool { return slices.Contains(d.Protocols, protocol) }

type command struct {
	Cmd      string  `json:"cmd"`
	On       bool    `json:"on"`
	Device   string  `json:"device"`
	Level    float64 `json:"level"`
	Path     string  `json:"path"`
	URL      string  `json:"url"`
	Port     int     `json:"port"` // file server port, 0 tries 47830 first
	Pin      string  `json:"pin"`  // AirPlay pairing PIN or password
	Position float64 `json:"position"`
	Size     int     `json:"size"` // thumbnail width
	// hello
	Client string `json:"client"`
	Name   string `json:"name"`
	// play, and each queue item
	queueSource
	Items         []commandItem `json:"items"`
	sources       []queueSource // edit: Items with playlists expanded
	Index         int           `json:"index"`
	Interval      int           `json:"interval"`
	Loop          bool          `json:"loop"`
	Repeat        string        `json:"repeat"` // queue and repeat: "show", "item" or ""
	Times         int           `json:"times"`  // queue and repeat: 0 until stopped
	ShrinkPhotos  *bool         `json:"shrinkPhotos"`
	ConvertVideos *bool         `json:"convertVideos"`
	castOptions
}

type commandItem struct {
	Path, URL string
	queueSource
}

// source is the path or link of a play command or queue item. Its errors don't
// repeat what it got, which can be a link with a login.
func source(path, link string) (string, error) {
	if link != "" {
		link = strings.TrimSpace(link)
		if !isLink(link) {
			return "", errors.New("not an http(s) link")
		}
		return link, nil
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("not an absolute path")
	}
	return path, nil
}

// queueSources checks a queue's items and expands the playlist files among them.
func queueSources(items []commandItem) []queueSource {
	var srcs []queueSource
	add := func(path, link string, meta queueSource) {
		if src, err := source(path, link); err == nil {
			meta.Source = src
			srcs = append(srcs, meta)
		}
	}
	for _, it := range items {
		if it.URL == "" && isPlaylist(it.Path) {
			entries, _ := readPlaylist(it.Path)
			for _, e := range entries {
				add(e.Path, e.URL, queueSource{Title: e.Title})
			}
			continue
		}
		add(it.Path, it.URL, it.queueSource)
	}
	return srcs
}

func orTrue(b *bool) bool { return b == nil || *b }

// activeSession is a mirroring cast or a file playing on the TV.
type activeSession interface {
	deviceID() string
	status() map[string]any
	run() (code string, err error)
	Stop()
	Wait(time.Duration)
	SetVolume(level float64)
}

// pendingSession holds the slot while the device is looked up and the cast
// before it still cleans up. It is over once it has lost the slot.
type pendingSession struct {
	id     string
	since  time.Time
	create func(device) activeSession // may run more than once, so it has no effects
	moved  activeSession              // never runs: what a moved cast will look like
	early  []command                  // for the queue, once it runs
}

// maxEarly bounds the commands a waiting cast keeps, more than anyone sends in
// a few seconds.
const maxEarly = 100

func (p *pendingSession) keepLocked(c command) {
	if len(p.early) >= maxEarly { // a move can bring more
		log.Printf("dropped %s: too many commands before the cast began", c.Cmd)
		return
	}
	p.early = append(p.early, c)
}

func (p *pendingSession) deviceID() string { return p.id }
func (p *pendingSession) status() map[string]any {
	st := map[string]any{"device": p.id, "phase": "starting", "since": p.since.Unix()}
	if p.moved != nil {
		// Clients follow the queue and its index through a move.
		st = p.moved.status()
		if st["name"] == "" {
			delete(st, "name") // not found yet
		}
	}
	return st
}
func (p *pendingSession) run() (string, error) { return "", nil }
func (p *pendingSession) Stop()                {}
func (p *pendingSession) Wait(time.Duration)   {}
func (p *pendingSession) SetVolume(float64)    {}

// runningCast is a cast from its start until everything it used is free again.
// That can be after it left the slot, because stopping takes a while.
type runningCast struct {
	activeSession
	owner owner
	over  chan struct{}
}

type helper struct {
	cmu     sync.Mutex
	clients map[*client]bool
	serving bool          // cast-helper serve: quits when idle
	idle    chan struct{} // nothing connected and nothing casting

	// Held from taking a state snapshot until every client has it, so that an
	// older one can't arrive last. Taken before mu.
	stateMu sync.Mutex
	sent    []byte // the last one, guarded by stateMu

	mu           sync.Mutex
	devices      map[string]device
	found        map[string][]device // the parts of devices, by how they were found
	pairs        []tvPair            // the newest at the end
	noCast       []string
	stopDiscover context.CancelFunc
	searchAgain  chan struct{}  // makes the search for renderers ask again at once
	portFree     chan struct{}  // closed once that search has given back its port
	searches     sync.WaitGroup // until both halves of each search have returned
	listShown    bool           // some client shows the device list
	lookups      int            // starts waiting for their device
	lookupSteps  int            // how often each looks for it, 200 ms apart
	sess         activeSession
	owner        owner                  // the client that started sess
	running      *runningCast           // the only one that may use a device, a port or doubletake
	cleaning     map[activeSession]bool // casts that ran and can still have files to remove
	quitting     bool
	turn         int // counts starts, moves and stops, so that a move that waited sees a later one
}

// owner names the client that started a session, so every client can say
// where it plays from.
type owner struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func newHelper() *helper {
	return &helper{clients: map[*client]bool{}, devices: map[string]device{}, cleaning: map[activeSession]bool{}, lookupSteps: 30, idle: make(chan struct{}, 1)}
}

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	log.SetPrefix("")
	var err error
	switch mode := strings.Join(os.Args[1:], " "); mode {
	case "":
		err = runStdio()
	case "serve":
		err = runServe()
	case "attach":
		err = runAttach()
	case "version", "--version":
		fmt.Println(version)
	case "install-missing", "install-missing all":
		err = installMissing(true)
	case "install-missing required":
		err = installMissing(false)
	default:
		err = fmt.Errorf("unknown command %q; use serve, attach, install-missing [all|required] or no argument", mode)
	}
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

// runStdio serves one client on stdin and stdout and stops its cast when
// stdin closes.
func runStdio() error {
	h := newHelper()
	removeStaleRemuxes()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		h.serveClient(newClient(os.Stdout, nil), os.Stdin)
		close(done)
	}()
	select {
	case <-sig:
	case <-done:
	}
	h.shutdown()
	return nil
}

// maxCommand is the longest command line: a queue of tens of thousands of files.
const maxCommand = 16 << 20

// maxLogged bounds how much of a command goes into the log.
const maxLogged = 1 << 10

// serveClient reads one client's commands until it disconnects.
func (h *helper) serveClient(c *client, r io.Reader) {
	h.stateMu.Lock()
	h.cmu.Lock()
	h.clients[c] = true
	h.cmu.Unlock()
	c.send(h.stateEvent())
	h.sent = nil // the others may not have this one yet
	h.stateMu.Unlock()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxCommand)
	for sc.Scan() {
		var cmd command
		if err := json.Unmarshal(sc.Bytes(), &cmd); err != nil {
			log.Printf("bad command %q: %.*v", loggedCommand(sc.Bytes()), maxLogged, err)
			continue
		}
		// Bug reports include this log: pair carries a PIN, start the portal's restore token.
		if cmd.Cmd == "pair" || cmd.Cmd == "start" {
			debugf("command from %s: %s", cmp.Or(c.owner.ID, "client"), cmd.Cmd)
		} else if debug.Load() {
			log.Printf("command from %s: %s", cmp.Or(c.owner.ID, "client"), loggedCommand(sc.Bytes()))
		}
		h.handle(cmd, c)
	}
	if err := sc.Err(); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Printf("reading commands from %s: %v", cmp.Or(c.owner.ID, "client"), err)
	}
	h.cmu.Lock()
	delete(h.clients, c)
	h.cmu.Unlock()
	h.setDiscovery(c, false)
	c.close()
	h.checkIdle()
}

// version is this release; the release workflow checks the tag against it.
const version = "0.4.0"

// protocolVersion goes up when commands or events are added. Changes are
// additive, so a client needs a helper with at least its own number.
const protocolVersion = 9

func (h *helper) handle(c command, from *client) {
	switch c.Cmd {
	case "hello":
		from.owner = owner{ID: c.Client, Name: c.Name}
	case "check":
		rescan() // 6: sees what was installed or removed since the start
		report := dependencyReport()
		report["version"] = version
		from.send(report)
	case "discover":
		h.setDiscovery(from, c.On)
	case "start":
		h.start(c.Device, from, func(d device) activeSession { return h.mirror(d, c.castOptions) })
	case "pair":
		h.mu.Lock()
		a, _ := h.sess.(*airplaySession)
		h.mu.Unlock()
		if a != nil {
			a.pair(c.Pin)
		}
	case "play":
		src, err := source(c.Path, c.URL)
		if err != nil {
			from.send(errorEvent("unsupportedLink", err))
			return
		}
		opts := queueOptions{ShrinkPhotos: c.ShrinkPhotos != nil && *c.ShrinkPhotos, ConvertVideos: orTrue(c.ConvertVideos), Port: c.Port}
		item := c.queueSource
		item.Source = src
		h.start(c.Device, from, func(d device) activeSession { return newMediaSession(h, d, []queueSource{item}, 0, opts) })
	case "playlist":
		go h.expandPlaylist(c.Path, from)
	case "queue":
		srcs := queueSources(c.Items)
		if len(srcs) == 0 {
			from.send(errorEvent("unsupportedLink", errors.New("empty queue")))
			return
		}
		opts := queueOptions{Interval: c.Interval, Loop: c.Loop, Repeat: c.Repeat, Times: max(c.Times, 0), ShrinkPhotos: c.ShrinkPhotos != nil && *c.ShrinkPhotos,
			ConvertVideos: orTrue(c.ConvertVideos), Port: c.Port}
		h.start(c.Device, from, func(d device) activeSession { return newMediaSession(h, d, srcs, c.Index, opts) })
	case "move":
		h.move(c.Device, from)
	case "thumbnail":
		go h.thumbnail(c.Path, c.Size, from)
	case "pause", "resume", "seek", "subtitles", "next", "previous", "jump", "slideshow", "edit", "repeat":
		if c.Cmd == "edit" {
			c.sources = queueSources(c.Items)
		}
		h.mu.Lock() // or a move could leave it behind
		slow := false
		switch s := h.sess.(type) {
		case *pendingSession:
			s.keepLocked(c)
		case *mediaSession:
			s.control(c)
			slow = s.dev.upnp != nil
		}
		h.mu.Unlock()
		if slow {
			h.emitState() // where it leads to, before the device has followed
		}
	case "stop":
		h.stop()
	case "volume":
		h.mu.Lock()
		s := h.sess
		h.mu.Unlock()
		if s != nil {
			s.SetVolume(c.Level)
		}
	case "debug":
		debug.Store(c.On)
		log.Printf("detailed logging: %v", c.On)
	default:
		log.Printf("unknown command %.*q", maxLogged, c.Cmd)
	}
}

// emit sends an event to every client.
func (h *helper) emit(v any) {
	h.cmu.Lock()
	clients := make([]*client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.cmu.Unlock()
	for _, c := range clients {
		c.send(v)
	}
}

func (h *helper) emitError(code string, err error) { h.emit(errorEvent(code, err)) }

func errorEvent(code string, err error) map[string]any {
	log.Printf("error %s: %v", code, err)
	msg := map[string]any{"event": "error", "code": code}
	var m *missingError
	if errors.As(err, &m) {
		msg["feature"], msg["missing"] = m.feature, m.missing
		if len(m.deps) > 0 {
			msg["deps"] = m.deps // 6: why an installed package isn't usable
		}
	}
	var old *oldPipeWireError
	if errors.As(err, &old) {
		msg["pipewire"] = old.version // 7: the installed version, older than fully supported
	}
	if err != nil {
		msg["detail"] = err.Error()
	}
	return msg
}

// missingError says which packages a feature needs; the plugin names them.
type missingError struct {
	feature string
	missing []string
	deps    []map[string]any // those in missing whose package is installed
}

func (e *missingError) Error() string {
	return e.feature + " needs " + strings.Join(e.missing, ", ")
}

// need returns a missingError when a feature's packages aren't installed.
func need(feature string) error {
	distro := distroFamily()
	missing := missingFor(distro, feature)
	if len(missing) == 0 {
		return nil
	}
	rescan()
	if slices.ContainsFunc(missing, func(d depState) bool { return d.ID == gpuPackage || d.ID == cpuPackage }) {
		forgetFailedNVENC() // the cast or conversion tests it again
	}
	missing = missingFor(distro, feature)
	if len(missing) == 0 {
		return nil
	}
	err := &missingError{feature: feature}
	for _, d := range missing {
		err.missing = append(err.missing, d.ID)
		if d.gap != nil {
			dep := map[string]any{"id": d.ID}
			d.gap.addTo(dep)
			err.deps = append(err.deps, dep)
		}
	}
	return err
}

// emitState pushes the full state when it changed; clients keep no state of their
// own.
func (h *helper) emitState() {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	state, err := json.Marshal(h.stateEvent())
	if err != nil {
		log.Printf("encode state: %v", err)
		return
	}
	if !bytes.Equal(state, h.sent) {
		h.sent = state
		h.emit(json.RawMessage(state))
	}
}

// repeatState has the next state sent even if nothing changed. Clients can show
// at once what they asked for, and have to hear when the device refused it.
func (h *helper) repeatState() {
	h.stateMu.Lock()
	h.sent = nil
	h.stateMu.Unlock()
}

func (h *helper) stateEvent() map[string]any {
	h.mu.Lock()
	devs := make([]device, 0, len(h.devices))
	for _, d := range h.devices {
		devs = append(devs, d)
	}
	noCast := h.noCast
	var sess any
	if h.sess != nil {
		st := h.sess.status()
		if h.owner.ID != "" {
			st["owner"] = h.owner
		}
		sess = st
	}
	h.mu.Unlock()
	slices.SortFunc(devs, func(a, b device) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.ID, b.ID))
	})
	return map[string]any{"event": "state", "devices": devs, "noCast": noCast, "session": sess}
}

// setDiscovery browses while any client shows a device list.
func (h *helper) setDiscovery(from *client, on bool) {
	h.cmu.Lock()
	from.discover = on
	on = false
	for c := range h.clients {
		on = on || c.discover
	}
	h.cmu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if on == h.listShown {
		return
	}
	h.listShown = on
	h.updateDiscoveryLocked()
}

func (h *helper) updateDiscoveryLocked() {
	wanted := (h.listShown || h.lookups > 0) && !h.quitting
	if wanted && h.stopDiscover == nil {
		ctx, cancel := context.WithCancel(context.Background())
		h.stopDiscover = cancel
		settings, again := ssdp, make(chan struct{}, 1)
		lastPort, portFree := h.portFree, make(chan struct{})
		h.searchAgain, h.portFree = again, portFree
		h.searches.Go(func() {
			defer close(portFree)
			if lastPort != nil {
				<-lastPort // only the port: the other half can take seconds to look for missing packages
			}
			searchRenderers(ctx, settings, again, func(devs []device) { h.setFound(ctx, "upnp", devs, nil) })
		})
		h.searches.Go(func() {
			err := discover(ctx, func(devs []device, noCast []string) { h.setFound(ctx, "mdns", devs, noCast) })
			if err != nil && ctx.Err() == nil {
				if missing := need("discovery"); missing != nil {
					h.emitError("missingDependency", missing)
				} else {
					h.emitError("avahi", err)
				}
			}
		})
	}
	if !wanted && h.stopDiscover != nil {
		h.stopDiscover()
		h.stopDiscover = nil
		// Keeps the device being cast to until the cast ends.
		h.noCast, h.found = nil, nil
		h.mergeFoundLocked()
		go h.emitState()
	}
}

// lookup finds a device, browsing for a few seconds if it isn't known yet
// (the Control Center tile starts a cast without showing the list). With only
// one half of a TV known that doesn't suit the cast, it waits for the other.
func (h *helper) lookup(id string, suits func(device) bool) (device, bool) {
	enough := func(d device) bool { return !h.mayGrow(d) || suits(d) }
	h.mu.Lock()
	d, ok := byID(h.devices, id)
	if ok && enough(d) {
		h.mu.Unlock()
		return d, true
	}
	h.lookups++
	searching := h.stopDiscover != nil
	h.updateDiscoveryLocked()
	again := h.searchAgain
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.lookups--
		h.updateDiscoveryLocked()
		h.mu.Unlock()
	}()
	for i := range h.lookupSteps {
		// A round of the search is longer than this wait, so don't leave it at that.
		if i == h.lookupSteps/2 || i == 0 && searching {
			select {
			case again <- struct{}{}:
			default:
			}
		}
		time.Sleep(200 * time.Millisecond)
		h.mu.Lock()
		d, ok = byID(h.devices, id)
		h.mu.Unlock()
		if ok && enough(d) {
			break
		}
	}
	return d, ok
}

// mayGrow says whether waiting for the other half of a device is worth it. One
// that was listed for as long as a lookup takes has none.
func (h *helper) mayGrow(d device) bool {
	return d.isHalf() && (len(d.also) > 0 || time.Since(d.seen) < time.Duration(h.lookupSteps)*200*time.Millisecond)
}

// isHalf says whether AirPlay or DLNA may still be found on the same TV.
func (d device) isHalf() bool {
	return !d.has("chromecast") && d.Protocol != "sonos" && (d.upnp == nil) != (d.AirplayPort == 0)
}

// suited says whether what create makes can run on a device.
func suited(create func(device) activeSession) func(device) bool {
	media := sync.OnceValue(func() bool { _, ok := create(device{}).(*mediaSession); return ok })
	return func(d device) bool {
		if media() {
			return d.upnp != nil || d.has("chromecast")
		}
		_, refused := create(d).(*refusedMirror)
		return !refused
	}
}

// stopWait is how long the next cast waits for a stopped one, and quitting too.
// Connecting to a Chromecast that is gone takes 5 seconds to fail.
var stopWait = 6 * time.Second

// ending says whether a session is over and only still cleans up.
func ending(s activeSession) bool {
	e, ok := s.(interface{ ending() bool })
	return ok && e.ending()
}

func (m *mediaSession) ending() bool   { return m.ctx.Err() != nil }
func (s *session) ending() bool        { return s.ctx.Err() != nil }
func (a *airplaySession) ending() bool { return a.ctx.Err() != nil }

// toldToStop says whether Stop was called, unlike for one that ended by itself.
func toldToStop(s activeSession) bool {
	e, ok := s.(interface{ toldToStop() bool })
	return ok && e.toldToStop()
}

func (m *mediaSession) toldToStop() bool   { return m.told.Load() }
func (s *session) toldToStop() bool        { return s.told.Load() }
func (a *airplaySession) toldToStop() bool { return a.told.Load() }

// movable is a session that can go on elsewhere: again returns what creates
// the same cast on another device, playback at the same item and time. Called
// with the helper's mu held.
type movable interface {
	again() func(device) activeSession
}

func (p *pendingSession) again() func(device) activeSession { return p.create }

func (m *mediaSession) again() func(device) activeSession {
	m.mu.Lock() // once for all of it, or an edit could come in between
	index, opts, srcs := m.index, m.opts, m.sourcesLocked()
	opts.StartAt = m.positionLocked() // also of an item that still waits to be moved there
	opts.Paused = m.staysPaused()
	if m.seeking != 0 && m.items[index] == m.loaded {
		opts.StartAt = m.seekTo
	}
	m.mu.Unlock()
	return func(d device) activeSession { return newMediaSession(m.h, d, srcs, index, opts) }
}

func (s *session) again() func(device) activeSession {
	s.mu.Lock()
	opts := s.opts
	s.mu.Unlock()
	return func(d device) activeSession { return s.h.mirror(d, opts) }
}

func (a *airplaySession) again() func(device) activeSession {
	return func(d device) activeSession { return a.h.mirror(d, a.opts) }
}

// mirror creates a mirroring cast: over Chromecast, unless the device has only
// AirPlay for it or the user chose that for one with both.
func (h *helper) mirror(d device, opts castOptions) activeSession {
	switch {
	case d.has("airplay") && (opts.Protocol == "airplay" || !d.has("chromecast")):
		return newAirplaySession(h, d, opts)
	case d.upnp != nil:
		return &refusedMirror{d}
	}
	return newSession(h, d, opts)
}

// start casts to a device for a client.
func (h *helper) start(id string, from *client, create func(device) activeSession) {
	h.mu.Lock()
	var busy error
	switch {
	case h.quitting:
		busy = errors.New("the helper is quitting")
	case h.sess != nil && !ending(h.sess):
		busy = fmt.Errorf("already casting to %s", h.sess.deviceID())
	}
	if busy != nil {
		h.mu.Unlock()
		from.send(errorEvent("busy", busy))
		return
	}
	h.turn++
	h.owner = from.owner
	p := h.reserveLocked(id, create)
	h.mu.Unlock()
	h.emitState()
	go h.begin(p, from)
}

// reserveLocked takes the slot, so that no other start can.
func (h *helper) reserveLocked(id string, create func(device) activeSession) *pendingSession {
	p := &pendingSession{id: id, since: time.Now(), create: create}
	h.sess = p
	return p
}

// begin runs the cast that p holds the slot for, once its device is known and
// the last cast is over.
func (h *helper) begin(p *pendingSession, from *client) {
	tooLong := time.After(stopWait)
	d, found := h.lookup(p.id, suited(p.create))
	h.mu.Lock()
	last := h.running
	h.mu.Unlock()
	if last != nil {
		select {
		case <-last.over:
		case <-tooLong:
		}
	}
	h.mu.Lock()
	switch last := h.running; {
	case h.sess != p: // stopped or moved
		h.mu.Unlock()
		return
	case !found:
		h.mu.Unlock()
		h.endSession(p, "deviceNotFound", fmt.Errorf("%s did not show up on the network", p.id))
		return
	case last != nil:
		h.sess, h.owner = last.activeSession, last.owner
		h.mu.Unlock()
		from.send(errorEvent("busy", fmt.Errorf("the cast to %s is still ending", last.deviceID())))
		h.emitState()
		return
	}
	s := p.create(d)
	if m, ok := s.(*mediaSession); ok {
		for _, c := range p.early {
			m.control(c)
		}
	}
	h.sess, h.running = s, &runningCast{s, h.owner, make(chan struct{})}
	h.cleaning[s] = true
	h.mu.Unlock()
	h.emitState()
	code, err := s.run()
	h.endSession(s, code, err)
	s.Wait(math.MaxInt64) // for as long as a slow disk takes
	h.mu.Lock()
	delete(h.cleaning, s)
	h.mu.Unlock()
}

func (h *helper) endSession(s activeSession, code string, err error) {
	h.mu.Lock()
	shown := h.sess == s
	if shown {
		h.sess = nil
	}
	if h.running != nil && h.running.activeSession == s {
		close(h.running.over)
		h.running = nil
	}
	// Also with the list closed: the device would keep its address for good.
	h.mergeFoundLocked()
	h.mu.Unlock()
	switch {
	case code == "":
	case shown && !toldToStop(s):
		h.emitError(code, err)
	default: // clients would take it for an error of the next cast
		log.Printf("a cast that was stopped or replaced ended with %s: %v", code, err)
	}
	h.emitState()
	h.checkIdle()
}

// stop ends what is casting, or what waits to.
func (h *helper) stop() {
	// Under the lock, so that a move can't replace the cast in between.
	h.mu.Lock()
	h.turn++
	p, waiting := h.sess.(*pendingSession)
	if waiting {
		h.sess = nil
	} else if h.sess != nil {
		h.sess.Stop()
	}
	h.mu.Unlock()
	if waiting {
		h.endSession(p, "", nil)
	}
}

// move ends what is casting and starts the same on another device.
func (h *helper) move(id string, from *client) {
	h.mu.Lock()
	h.turn++
	h.moveAndUnlock(id, from)
}

func (h *helper) moveAndUnlock(id string, from *client) {
	s := h.sess
	to, known := byID(h.devices, id)
	m, ok := s.(movable)
	if !ok || s.deviceID() == id || to.goesBy(s.deviceID()) || toldToStop(s) || h.quitting {
		h.mu.Unlock()
		return
	}
	to.ID = id
	// The id says it even when no search has found the device yet.
	renderer := strings.HasPrefix(id, "dlna:")
	if !known && (renderer || strings.HasPrefix(id, "sonos:")) {
		to.upnp = &upnpDevice{}
	}
	if m, plays := s.(*mediaSession); plays {
		m.Stop() // from here on, it carries out no command that the next one does
	}
	create := m.again()
	moved := create(to)
	if _, refused := moved.(*refusedMirror); refused {
		turn := h.turn
		h.mu.Unlock()
		if !known && renderer || known && h.mayGrow(to) {
			go h.moveOverAirplay(id, from, create, turn)
			return
		}
		h.emitError("launchRefused", errNoMirror) // keep the running one
		return
	}
	p := h.reserveLocked(id, create)
	p.moved = moved
	s.Stop()
	switch s := s.(type) { // what it didn't get to
	case *pendingSession:
		p.early = s.early
	case *mediaSession:
		p.early = s.unread()
	}
	h.mu.Unlock()
	h.emitState()
	go h.begin(p, from)
}

// moveOverAirplay moves a mirroring cast to a renderer that may have AirPlay,
// which no search has found yet. The cast goes on until then.
func (h *helper) moveOverAirplay(id string, from *client, create func(device) activeSession, turn int) {
	h.mu.Lock()
	h.lookups++ // until the move has begun, so that it doesn't search again
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.lookups--
		h.updateDiscoveryLocked()
		h.mu.Unlock()
	}()
	d, found := h.lookup(id, suited(create))
	h.mu.Lock()
	switch {
	case h.turn != turn || h.sess == nil: // it no longer counts
		h.mu.Unlock()
	case found && d.has("airplay"):
		h.moveAndUnlock(id, from) // clients wait for the id they sent
	default:
		h.mu.Unlock()
		h.emitError("launchRefused", errNoMirror)
	}
}

func (h *helper) shutdown() {
	h.mu.Lock()
	h.quitting = true
	if h.stopDiscover != nil {
		h.stopDiscover()
		h.stopDiscover = nil
	}
	h.mu.Unlock()
	h.stop()
	h.mu.Lock()
	cleaning := slices.Collect(maps.Keys(h.cleaning))
	h.mu.Unlock()
	end := time.Now().Add(stopWait)
	for _, s := range cleaning {
		s.Wait(time.Until(end))
	}
}

// removeStaleRemuxes deletes MP4 copies and other temporary files that a
// crashed helper left in the cache. File names start with the PID of their
// helper; a plain cast-helper can run next to the shared one.
func removeStaleRemuxes() {
	cache, err := os.UserCacheDir()
	if err != nil {
		return
	}
	stale, _ := filepath.Glob(filepath.Join(cache, "dms", "cast", "[0-9]*-*"))
	// Helpers up to 0.0.2 named remuxes <pid>.mp4.
	old, _ := filepath.Glob(filepath.Join(cache, "dms", "cast", "[0-9]*.mp4*"))
	for _, f := range append(stale, old...) {
		name := filepath.Base(f)
		pid, _ := strconv.Atoi(name[:strings.IndexAny(name, "-.")])
		// Our own PID can only be on a file from before it was reused.
		if pid != os.Getpid() && ours(pid) {
			continue
		}
		os.Remove(f)
	}
}

// ours reports whether pid is a running process of this user, the only kind
// that can own a file in the cache.
func ours(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }
