package main

import (
	"cmp"
	"errors"
	"log"
	"math"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/godbus/dbus/v5/prop"
)

const (
	mprisName   = "org.mpris.MediaPlayer2.cast"
	mprisPath   = dbus.ObjectPath("/org/mpris/MediaPlayer2")
	mprisRoot   = "org.mpris.MediaPlayer2"
	mprisPlayer = "org.mpris.MediaPlayer2.Player"

	propertiesInterface = "org.freedesktop.DBus.Properties"
)

// playerControls are what the MPRIS buttons do. A nil control is shown as
// unavailable; mirroring has only stop, so the shell's pause button ends it.
type playerControls struct {
	stop, playPause, next, previous func()
	seek                            func(seconds float64)
	seekBy                          func(seconds float64)
}

// Player is the MPRIS face of a running cast, shown by the island and the
// media widgets.
type Player struct {
	conn  *dbus.Conn
	props *playerProperties
	c     playerControls

	// Where playback was at the last update, to notice jumps.
	load, sessionID int64
	at, rate        float64
	since           time.Time
}

// playerProperties keeps the metadata itself. godbus changes a map it holds in
// place, also while it still encodes an answer with it, which can end the
// process, and it leaves entries that the new map doesn't have.
type playerProperties struct {
	*prop.Properties
	metadata atomic.Pointer[map[string]dbus.Variant] // replaced, never changed
}

func (p *playerProperties) Get(iface, name string) (dbus.Variant, *dbus.Error) {
	if iface == mprisPlayer && name == "Metadata" {
		return dbus.MakeVariant(*p.metadata.Load()), nil
	}
	return p.Properties.Get(iface, name)
}

func (p *playerProperties) GetAll(iface string) (map[string]dbus.Variant, *dbus.Error) {
	all, err := p.Properties.GetAll(iface)
	if err == nil && iface == mprisPlayer {
		all["Metadata"] = dbus.MakeVariant(*p.metadata.Load())
	}
	return all, err
}

type mprisRootMethods struct{}

func (mprisRootMethods) Raise() *dbus.Error { return nil }
func (mprisRootMethods) Quit() *dbus.Error  { return nil }

type mprisPlayerMethods struct{ p *Player }

func (m mprisPlayerMethods) Stop() *dbus.Error { m.p.c.stop(); return nil }
func (m mprisPlayerMethods) Pause() *dbus.Error {
	m.p.playPauseOr(m.p.c.stop, "Playing")
	return nil
}
func (m mprisPlayerMethods) PlayPause() *dbus.Error { m.p.playPauseOr(m.p.c.stop, ""); return nil }
func (m mprisPlayerMethods) Play() *dbus.Error      { m.p.playPauseOr(func() {}, "Paused"); return nil }
func (m mprisPlayerMethods) Next() *dbus.Error      { m.p.callIf("CanGoNext", m.p.c.next); return nil }
func (m mprisPlayerMethods) Previous() *dbus.Error {
	m.p.callIf("CanGoPrevious", m.p.c.previous)
	return nil
}

// SeekBy is MPRIS Seek; go vet wants a method named Seek to be io.Seeker's.
func (m mprisPlayerMethods) SeekBy(us int64) *dbus.Error {
	if m.p.c.seekBy != nil {
		m.p.c.seekBy(float64(us) / 1e6)
	}
	return nil
}

func (m mprisPlayerMethods) SetPosition(_ dbus.ObjectPath, us int64) *dbus.Error {
	if m.p.c.seek != nil {
		m.p.c.seek(float64(us) / 1e6)
	}
	return nil
}
func (mprisPlayerMethods) OpenUri(string) *dbus.Error { return nil }

// callIf runs f while the property says the button works.
func (p *Player) callIf(can string, f func()) {
	if v, err := p.props.Get(mprisPlayer, can); err == nil && v.Value() == true && f != nil {
		f()
	}
}

// playPauseOr toggles when the player can, only from the given status when
// one is named, and otherwise runs fallback.
func (p *Player) playPauseOr(fallback func(), only string) {
	if p.c.playPause == nil {
		fallback()
		return
	}
	if only != "" {
		if v, err := p.props.Get(mprisPlayer, "PlaybackStatus"); err != nil || v.Value() != only {
			return
		}
	}
	p.c.playPause()
}

// metadata has no xesam:artist on purpose: the shell then shows the
// identity as the subtitle and skips its lyrics and artwork lookups.
func metadata(title string, length float64) map[string]dbus.Variant {
	md := map[string]dbus.Variant{
		"mpris:trackid": dbus.MakeVariant(dbus.ObjectPath("/org/mpris/MediaPlayer2/cast/item")),
		"xesam:title":   dbus.MakeVariant(title),
	}
	if length > 0 {
		md["mpris:length"] = dbus.MakeVariant(int64(length * 1e6))
	}
	return md
}

// StartPlayer exports the player and claims the bus name.
func StartPlayer(conn *dbus.Conn, title string, c playerControls) (*Player, error) {
	p := &Player{conn: conn, c: c}
	ro := func(v any) *prop.Prop { return &prop.Prop{Value: v, Emit: prop.EmitTrue} }
	props, err := prop.Export(conn, mprisPath, prop.Map{
		mprisRoot: {
			"Identity":            ro("Cast"),
			"CanQuit":             ro(false),
			"CanRaise":            ro(false),
			"HasTrackList":        ro(false),
			"SupportedUriSchemes": ro([]string{}),
			"SupportedMimeTypes":  ro([]string{}),
		},
		mprisPlayer: {
			"PlaybackStatus": ro("Playing"),
			"Metadata":       ro(metadata(title, 0)),
			"Position":       &prop.Prop{Value: int64(0), Emit: prop.EmitFalse}, // clients poll it
			"Rate":           ro(1.0),
			"MinimumRate":    ro(1.0),
			"MaximumRate":    ro(1.0),
			"CanGoNext":      ro(c.next != nil),
			"CanGoPrevious":  ro(c.previous != nil),
			"CanPlay":        ro(true), // playerctl skips players with CanPlay false for metadata
			"CanPause":       ro(c.playPause != nil),
			"CanSeek":        ro(false),
			"CanControl":     ro(true),
		},
	})
	if err != nil {
		return nil, err
	}
	p.props = &playerProperties{Properties: props}
	first := metadata(title, 0)
	p.props.metadata.Store(&first)
	if err := conn.Export(p.props, mprisPath, propertiesInterface); err != nil {
		return nil, err
	}
	if err := conn.Export(mprisRootMethods{}, mprisPath, mprisRoot); err != nil {
		return nil, err
	}
	rename := map[string]string{"SeekBy": "Seek"}
	if err := conn.ExportWithMap(mprisPlayerMethods{p}, rename, mprisPath, mprisPlayer); err != nil {
		return nil, err
	}
	methods := introspect.Methods(mprisPlayerMethods{})
	for i := range methods {
		methods[i].Name = cmp.Or(rename[methods[i].Name], methods[i].Name)
	}
	node := &introspect.Node{Name: string(mprisPath), Interfaces: []introspect.Interface{
		introspect.IntrospectData, prop.IntrospectData,
		{Name: mprisRoot, Methods: introspect.Methods(mprisRootMethods{}), Properties: props.Introspection(mprisRoot)},
		{Name: mprisPlayer, Methods: methods, Properties: props.Introspection(mprisPlayer),
			Signals: []introspect.Signal{{Name: "Seeked", Args: []introspect.Arg{{Name: "Position", Type: "x"}}}}},
	}}
	if err := conn.Export(introspect.NewIntrospectable(node), mprisPath, "org.freedesktop.DBus.Introspectable"); err != nil {
		return nil, err
	}
	// DoNotQueue: a second helper must fail loudly rather than wait for the name.
	reply, err := conn.RequestName(mprisName, dbus.NameFlagDoNotQueue)
	if err != nil {
		return nil, err
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		return nil, errors.New("another cast player owns " + mprisName)
	}
	return p, nil
}

// set changes a property only when it differs, so clients see few signals.
func (p *Player) set(name string, v any) {
	if cur, err := p.props.Get(mprisPlayer, name); err == nil && equalVariant(cur.Value(), v) {
		return
	}
	md, ok := v.(map[string]dbus.Variant)
	if !ok {
		p.props.SetMust(mprisPlayer, name, v)
		return
	}
	p.props.metadata.Store(&md)
	p.conn.Emit(mprisPath, propertiesInterface+".PropertiesChanged", mprisPlayer, map[string]dbus.Variant{name: dbus.MakeVariant(md)}, []string{})
}

func equalVariant(a, b any) bool {
	am, aok := a.(map[string]dbus.Variant)
	bm, bok := b.(map[string]dbus.Variant)
	if aok && bok {
		if len(am) != len(bm) {
			return false
		}
		for k, v := range am {
			if bv, ok := bm[k]; !ok || bv.String() != v.String() {
				return false
			}
		}
		return true
	}
	return a == b
}

// startMpris shows a mirroring cast until the returned function runs.
// Failing to register only costs that display. The stop button is for what is
// cast at that time, which can be a moved cast already.
func (s *session) startMpris() func() {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		log.Printf("mpris: %v", err)
		return func() {}
	}
	if _, err := StartPlayer(conn, "Casting to "+s.dev.Name, playerControls{stop: s.h.stop}); err != nil {
		log.Printf("mpris: %v", err)
	}
	return func() { conn.Close() }
}

// startMpris shows file playback with real controls. They are for what is cast at
// that time as well.
func (m *mediaSession) startMpris() func() {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		log.Printf("mpris: %v", err)
		return func() {}
	}
	send := func(cmd string, position float64) { m.h.handle(command{Cmd: cmd, Position: position}, nil) }
	c := playerControls{
		stop: m.h.stop,
		playPause: func() {
			m.mu.Lock()
			paused := m.paused || m.st.PlayerState == "PAUSED"
			m.mu.Unlock()
			if paused {
				send("resume", 0)
			} else {
				send("pause", 0)
			}
		},
		// MPRIS has SetPosition ignore anything outside the track.
		seek: func(s float64) {
			m.mu.Lock()
			length := m.st.Duration
			m.mu.Unlock()
			if s >= 0 && s <= length {
				send("seek", s)
			}
		},
		// Past the end it acts like Next, as MPRIS asks.
		seekBy: func(s float64) {
			m.mu.Lock()
			length := m.st.Duration
			m.mu.Unlock()
			if length <= 0 {
				return
			}
			if _, at := m.position(); at+s > length {
				send("next", 0)
			} else {
				send("seek", max(at+s, 0))
			}
		},
		next:     func() { send("next", 0) },
		previous: func() { send("previous", 0) },
	}
	m.mu.Lock()
	title, several := m.items[m.index].title, len(m.items) > 1
	m.mu.Unlock()
	p, err := StartPlayer(conn, title, c)
	if err != nil {
		log.Printf("mpris: %v", err)
	} else {
		p.set("CanGoNext", several)
		p.set("CanGoPrevious", several)
	}
	m.mu.Lock()
	m.player = p
	m.mu.Unlock()
	return func() { conn.Close() }
}

// ticking says whether the position moves and there is a player to show it.
func (m *mediaSession) ticking() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.player != nil && m.st.PlayerState == "PLAYING"
}

// update copies the session's state to the MPRIS properties.
func (p *Player) update(m *mediaSession) {
	if p == nil {
		return
	}
	st := m.status()
	m.mu.Lock()
	it := m.items[m.index]
	photo, loading := it.photo(), it.status != "failed" && (st["playerState"] == "BUFFERING" || st["playerState"] == "")
	load, sessionID, several := m.loadReq, m.st.SessionID, len(m.items) > 1
	m.mu.Unlock()
	status := "Playing"
	switch {
	case photo && st["paused"] == true:
		status = "Paused"
	case photo && several && st["interval"] != 0:
	case loading && st["paused"] != true:
	case loading, st["playerState"] == "PAUSED", st["interval"] == 0 && st["playerState"] != "PLAYING" && several:
		status = "Paused"
	}
	p.set("PlaybackStatus", status)
	p.set("Metadata", metadata(st["title"].(string), st["duration"].(float64)))
	p.set("CanSeek", st["duration"].(float64) > 0)
	p.set("CanGoNext", several)
	p.set("CanGoPrevious", several)

	at := p.setPosition(m)
	if sessionID == 0 {
		return // loading
	}
	// MPRIS wants a signal when the position jumps rather than plays on.
	expected := p.at + time.Since(p.since).Seconds()*p.rate
	if load == p.load && sessionID == p.sessionID && math.Abs(at-expected) > 1 {
		p.conn.Emit(mprisPath, mprisPlayer+".Seeked", int64(at*1e6))
	}
	p.load, p.sessionID, p.at, p.since, p.rate = load, sessionID, at, time.Now(), 0
	if st["playerState"] == "PLAYING" {
		p.rate = st["rate"].(float64)
	}
}

// setPosition stores where playback is now; clients poll it.
func (p *Player) setPosition(m *mediaSession) float64 {
	if p == nil {
		return 0
	}
	_, at := m.position()
	m.mu.Lock()
	if m.st.Duration > 0 {
		at = min(at, m.st.Duration)
	}
	m.mu.Unlock()
	p.props.SetMust(mprisPlayer, "Position", int64(at*1e6))
	return at
}
