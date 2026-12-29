package main

import (
	"bufio"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// privateBus starts a session bus of the test's own and returns a client's
// view of the player on it.
func privateBus(t *testing.T) (*dbus.Conn, dbus.BusObject) {
	t.Helper()
	cmd := exec.Command("dbus-daemon", "--session", "--nofork", "--print-address=1")
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Skip("dbus-daemon gave no address: ", err)
	}
	isolate(t)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", strings.TrimSpace(addr))
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, conn.Object(mprisName, mprisPath)
}

func property(o dbus.BusObject, name string) any {
	v, err := o.GetProperty(mprisPlayer + "." + name)
	if err != nil {
		return nil
	}
	return v.Value()
}

func invoke(t *testing.T, o dbus.BusObject, method string, args ...any) {
	t.Helper()
	if err := o.Call(mprisPlayer+"."+method, 0, args...).Err; err != nil {
		t.Fatal(method, ": ", err)
	}
}

func TestMprisSeek(t *testing.T) {
	conn, player := privateBus(t)
	signals := make(chan *dbus.Signal, 16)
	conn.Signal(signals)
	if err := conn.AddMatchSignal(dbus.WithMatchInterface(mprisPlayer), dbus.WithMatchMember("Seeked")); err != nil {
		t.Fatal(err)
	}
	c := startCast(t, queueOptions{}, 0, linkA, linkB)
	c.wait(t, "seekable player", func() bool { return property(player, "CanSeek") == true })
	seeked := func(from, to float64) {
		t.Helper()
		for timeout := time.After(3 * time.Second); ; {
			select {
			case s := <-signals:
				if s.Name != mprisPlayer+".Seeked" {
					continue
				}
				if at := float64(s.Body[0].(int64)) / 1e6; at < from || at > to {
					t.Errorf("Seeked to %v, want %v to %v", at, from, to)
				}
				return
			case <-timeout:
				t.Fatal("no Seeked signal")
			}
		}
	}

	// The position moves on between the receiver's reports.
	c.wait(t, "moving position", func() bool { at, _ := property(player, "Position").(int64); return at > 1e6 })

	invoke(t, player, "Seek", int64(30e6))
	seeked(31, 36)
	invoke(t, player, "Seek", int64(-90e6))
	seeked(0, 0.5)
	// Past the end it acts like Next.
	invoke(t, player, "Seek", int64(200e6))
	if loads := c.waitLoads(t, 2); !slices.Equal(loads, []string{"a.mp4", "b.mp4"}) {
		t.Errorf("loaded %v", loads)
	}
}

func TestMprisPlaysAndPausesAPhotoShow(t *testing.T) {
	_, player := privateBus(t)
	c := startCast(t, queueOptions{Interval: 30}, 0, "http://127.0.0.1:1/a.jpg", "http://127.0.0.1:1/b.jpg")
	c.playing(t)
	status := func(want string) {
		t.Helper()
		c.wait(t, want+" player", func() bool { return property(player, "PlaybackStatus") == want })
	}
	status("Playing")
	invoke(t, player, "PlayPause")
	status("Paused")
	invoke(t, player, "Play")
	status("Playing")
	// The timer off counts as paused, a new one as playing.
	c.control(command{Cmd: "slideshow", Interval: 0})
	c.control(command{Cmd: "pause"})
	status("Paused")
	c.control(command{Cmd: "slideshow", Interval: 10})
	status("Playing")
}

func TestMprisPlaysWhileASongLoads(t *testing.T) {
	_, player := privateBus(t)
	c := startCast(t, queueOptions{}, 0, linkA, linkB)
	c.playing(t)
	for _, s := range []struct {
		state, item, want string
		paused            bool
	}{
		{"BUFFERING", "ready", "Playing", false}, {"BUFFERING", "ready", "Paused", true},
		{"", "ready", "Playing", false}, {"", "failed", "Paused", false},
		{"PLAYING", "ready", "Playing", false}, {"IDLE", "ready", "Paused", false},
	} {
		c.mu.Lock()
		c.st.PlayerState, c.paused, c.items[0].status = s.state, s.paused, s.item
		c.mu.Unlock()
		c.player.update(c.mediaSession)
		if got := property(player, "PlaybackStatus"); got != s.want {
			t.Errorf("%q, %s, paused %v: %v, want %s", s.state, s.item, s.paused, got, s.want)
		}
	}
}

func TestMprisShowsAFailedItem(t *testing.T) {
	_, player := privateBus(t)
	c := startCast(t, queueOptions{}, 0, linkA, "/nonexistent/b.mp4")
	c.playing(t)
	c.wait(t, "failed item", func() bool { return c.status()["queue"].([]map[string]any)[1]["status"] == "failed" })
	c.control(command{Cmd: "next"})
	c.wait(t, "its title", func() bool {
		md, _ := property(player, "Metadata").(map[string]dbus.Variant)
		return md["xesam:title"].Value() == "b.mp4" && property(player, "PlaybackStatus") == "Paused"
	})
}

func TestMprisButtonsFollowAnEdit(t *testing.T) {
	_, player := privateBus(t)
	c := startCast(t, queueOptions{}, 0, linkA)
	c.wait(t, "player without next", func() bool { return property(player, "CanGoNext") == false })
	c.edit(0, linkA, linkB)
	c.wait(t, "next button", func() bool { return property(player, "CanGoNext") == true })
	invoke(t, player, "Next")
	c.waitLoads(t, 2)
}

func TestMprisSetPositionIgnoresOutOfRange(t *testing.T) {
	_, player := privateBus(t)
	c := startCast(t, queueOptions{}, 0, linkA)
	c.wait(t, "seekable player", func() bool { return property(player, "CanSeek") == true })
	set := func(us int64) {
		invoke(t, player, "SetPosition", dbus.ObjectPath("/org/mpris/MediaPlayer2/cast/item"), us)
	}
	at := func(want float64) {
		t.Helper()
		c.wait(t, "position", func() bool { return c.status()["position"] == want })
	}
	set(50e6)
	at(50)
	set(-5e6)
	set(500e6)
	time.Sleep(300 * time.Millisecond)
	at(50)
	set(100e6) // the very end is in range
	at(100)
}

func TestMprisNextAndPreviousNeedAQueue(t *testing.T) {
	_, player := privateBus(t)
	// Repeating the show would load a single item again.
	c := startCast(t, queueOptions{Loop: true}, 0, linkA)
	c.wait(t, "player without next", func() bool {
		return property(player, "CanGoNext") == false && property(player, "CanSeek") == true
	})
	invoke(t, player, "Next")
	invoke(t, player, "Previous")
	time.Sleep(300 * time.Millisecond)
	if _, loads := c.tv.log(); len(loads) != 1 {
		t.Errorf("loaded %v", loads)
	}
}

func TestPositionTicksOnlyWhilePlayingWithAPlayer(t *testing.T) {
	m := newMediaSession(nil, device{}, asSources(linkA), 0, queueOptions{})
	for _, c := range []struct {
		player *Player
		state  string
		want   bool
	}{
		{nil, "PLAYING", false},
		{&Player{}, "PLAYING", true},
		{&Player{}, "PAUSED", false},
		{&Player{}, "", false},
	} {
		m.player, m.st.PlayerState = c.player, c.state
		if m.ticking() != c.want {
			t.Errorf("player %v, %q: ticking %v", c.player != nil, c.state, !c.want)
		}
	}
}

// godbus encodes an answer after giving up its lock, so a map it was given
// must not change any more: that can end the process.
func TestMprisMetadataIsReplacedNotChanged(t *testing.T) {
	conn, player := privateBus(t)
	changes := make(chan *dbus.Signal, 16)
	conn.Signal(changes)
	if err := conn.AddMatchSignal(dbus.WithMatchInterface(propertiesInterface), dbus.WithMatchMember("PropertiesChanged")); err != nil {
		t.Fatal(err)
	}
	own, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { own.Close() })
	p, err := StartPlayer(own, "first", playerControls{})
	if err != nil {
		t.Fatal(err)
	}
	p.set("Metadata", metadata("song", 100))
	answer, _ := p.props.Get(mprisPlayer, "Metadata")
	all, _ := p.props.GetAll(mprisPlayer)
	p.set("Metadata", metadata("radio", 0))
	for _, held := range []any{answer.Value(), all["Metadata"].Value()} {
		if md := held.(map[string]dbus.Variant); len(md) != 3 || md["xesam:title"].Value() != "song" {
			t.Errorf("an answer that is being sent changed to %v", md)
		}
	}
	// The length of the last song doesn't stay either, also not in the signal.
	want := metadata("radio", 0)
	var props map[string]dbus.Variant
	if err := player.Call(propertiesInterface+".GetAll", 0, mprisPlayer).Store(&props); err != nil {
		t.Fatal(err)
	}
	for how, md := range map[string]any{"Get": property(player, "Metadata"), "GetAll": props["Metadata"].Value()} {
		if !equalVariant(md, want) {
			t.Errorf("%s answers %v, want %v", how, md, want)
		}
	}
	p.set("Metadata", metadata("radio", 0)) // the same again, no signal
	p.set("CanSeek", true)
	for _, want := range []map[string]any{{"Metadata": "song"}, {"Metadata": "radio"}, {"CanSeek": true}} {
		got := nextChange(t, changes)
		if md, ok := got["Metadata"].(map[string]dbus.Variant); ok {
			got["Metadata"] = md["xesam:title"].Value()
		}
		if !maps.Equal(got, want) {
			t.Errorf("signal %v, want %v", got, want)
		}
	}
}

func nextChange(t *testing.T, signals <-chan *dbus.Signal) map[string]any {
	t.Helper()
	for {
		select {
		case s := <-signals:
			if s.Name != propertiesInterface+".PropertiesChanged" {
				continue
			}
			got := map[string]any{}
			for name, v := range s.Body[1].(map[string]dbus.Variant) {
				got[name] = v.Value()
			}
			return got
		case <-time.After(30 * time.Second):
			t.Fatal("no signal")
		}
	}
}

// The player of the last cast is still there while the next one waits for it.
func TestMprisStopEndsWhatIsCastNow(t *testing.T) {
	for name, start := range map[string]func(h *helper) (activeSession, func() func()){
		"queue": func(h *helper) (activeSession, func() func()) {
			m := newMediaSession(h, device{ID: "tv"}, asSources(linkA), 0, queueOptions{})
			return m, m.startMpris
		},
		"mirror": func(h *helper) (activeSession, func() func()) {
			s := newSession(h, device{ID: "tv"}, castOptions{})
			return s, s.startMpris
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, player := privateBus(t)
			h := newHelper()
			s, startMpris := start(h)
			h.sess = s
			t.Cleanup(startMpris())
			h.mu.Lock()
			h.reserveLocked("tv2", nil) // a move
			h.mu.Unlock()
			invoke(t, player, "Stop")
			if h.current() != nil {
				t.Error("the moved cast goes on")
			}
			h.mu.Lock()
			h.sess = s
			h.mu.Unlock()
			invoke(t, player, "Stop")
			if !toldToStop(s) {
				t.Error("the cast goes on")
			}
		})
	}
}

// The buttons are for what is cast now, too.
func TestMprisButtonsReachAMovedCast(t *testing.T) {
	_, player := privateBus(t)
	h := newHelper()
	m := newMediaSession(h, device{ID: "tv"}, asSources(linkA, linkB), 0, queueOptions{})
	m.st = playerStatus{PlayerState: "PAUSED", Duration: 100}
	p := &pendingSession{id: "tv2"}
	h.sess = p
	t.Cleanup(m.startMpris())
	invoke(t, player, "Next")
	invoke(t, player, "Previous")
	invoke(t, player, "PlayPause")
	m.mu.Lock()
	m.st.PlayerState = "PLAYING"
	m.mu.Unlock()
	invoke(t, player, "PlayPause")
	invoke(t, player, "Seek", int64(5e6))
	invoke(t, player, "Seek", int64(500e6))
	invoke(t, player, "SetPosition", dbus.ObjectPath("/org/mpris/MediaPlayer2/cast/item"), int64(7e6))
	h.mu.Lock()
	defer h.mu.Unlock()
	var got string
	for _, c := range p.early {
		got += fmt.Sprintf("%s %v ", c.Cmd, c.Position)
	}
	if want := "next 0 previous 0 resume 0 pause 0 seek 5 next 0 seek 7 "; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
