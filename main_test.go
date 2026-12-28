package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// syncBuffer collects what a client or the log receives from several goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

// A plain cast-helper starts while the shared one may be serving a converted file.
func TestStaleRemuxCleanupSparesRunningHelpers(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir, err := cacheDir()
	if err != nil {
		t.Fatal(err)
	}
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	running, dead := strconv.Itoa(os.Getppid()), strconv.Itoa(gone.Process.Pid)
	kept := []string{running + "-1-remux.mp4", running + ".mp4"}
	removed := []string{dead + "-1-remux.mp4", dead + ".mp4", dead + ".mp4.part", strconv.Itoa(os.Getpid()) + "-old.jpg", "0-old.jpg"}
	if os.Getuid() != 0 {
		// PID 1 runs but isn't ours, as after a reboot gave a root service the
		// PID of a dead helper.
		removed = append(removed, "1-1-remux.mp4")
	}
	for _, name := range append(slices.Clone(kept), removed...) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	removeStaleRemuxes()

	var left []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		left = append(left, e.Name())
	}
	slices.Sort(kept)
	if !slices.Equal(left, kept) {
		t.Errorf("left %v, want %v", left, kept)
	}
}

// Cancelling a start leaves its lookup running; it must not end the browsing a
// later lookup still needs.
func TestDiscoveryLastsAsLongAsAnyLookup(t *testing.T) {
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent")
	h := newHelper()
	waitForSearches(t, h)
	found := map[string]chan string{}
	for _, id := range []string{"first", "second"} {
		c := make(chan string, 1)
		found[id] = c
		go func() {
			d, _ := h.lookup(id, anyDevice)
			c <- d.ID
		}()
	}
	time.Sleep(100 * time.Millisecond)
	arrive := func(id string) {
		h.mu.Lock()
		h.devices[id] = device{ID: id}
		h.mu.Unlock()
		if got := <-found[id]; got != id {
			t.Fatalf("lookup returned %q, want %q", got, id)
		}
	}
	browsing := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.stopDiscover != nil
	}

	arrive("first")
	if !browsing() {
		t.Error("discovery stopped while a lookup was still waiting")
	}
	arrive("second")
	eventually(t, "discovery stops after the last lookup", func() bool { return !browsing() })
}

// The feature named by the missing package shows which kind of cast started.
func TestMoveToAnAirPlayOnlyDeviceUsesAirPlay(t *testing.T) {
	fakeMissing = "doubletake,gst-plugin-pipewire"
	t.Cleanup(func() { fakeMissing = "" })
	for name, old := range map[string]func(h *helper) (activeSession, <-chan struct{}, chan struct{}){
		"from a Chromecast mirror": func(h *helper) (activeSession, <-chan struct{}, chan struct{}) {
			s := newSession(h, device{ID: "tv"}, castOptions{})
			return s, s.ctx.Done(), s.done
		},
		"from an AirPlay mirror": func(h *helper) (activeSession, <-chan struct{}, chan struct{}) {
			s := newAirplaySession(h, device{ID: "tv"}, castOptions{})
			return s, s.ctx.Done(), s.done
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHelper()
			events := &syncBuffer{}
			h.clients[newClient(events, nil)] = true
			h.devices["atv"] = device{ID: "atv", Protocol: "airplay", Protocols: []string{"airplay"}}
			s, stopped, done := old(h)
			h.sess, h.running = s, &runningCast{s, owner{}, make(chan struct{})}
			go func() { // what run does when stopped
				<-stopped
				close(done)
				h.endSession(s, "", nil)
			}()

			h.move("atv", nil)

			eventually(t, "the moved cast reports its missing package", func() bool {
				return strings.Contains(events.String(), `"code":"missingDependency"`)
			})
			if !strings.Contains(events.String(), `"feature":"airplay"`) {
				t.Errorf("not an AirPlay cast: %s", events)
			}
		})
	}
}

// gate holds up the first write to any of the clients sharing it.
type gate struct {
	once          sync.Once
	held, release chan struct{}
}

type gatedClient struct {
	syncBuffer
	g *gate
}

func (c *gatedClient) Write(p []byte) (int, error) {
	c.g.once.Do(func() {
		close(c.g.held)
		<-c.g.release
	})
	return c.syncBuffer.Write(p)
}

func TestClientsGetStatesInOrder(t *testing.T) {
	for range 30 { // the order clients are written in varies
		h := newHelper()
		g := &gate{held: make(chan struct{}), release: make(chan struct{})}
		clients := []*gatedClient{{g: g}, {g: g}}
		for _, c := range clients {
			h.clients[newClient(c, nil)] = true
		}
		var wg sync.WaitGroup
		emit := func(noCast string) {
			h.mu.Lock()
			h.noCast = []string{noCast}
			h.mu.Unlock()
			wg.Add(1)
			go func() { defer wg.Done(); h.emitState() }()
		}
		emit("old")
		<-g.held
		emit("new")
		time.Sleep(10 * time.Millisecond)
		close(g.release)
		wg.Wait()

		for _, c := range clients {
			lines := strings.Split(strings.TrimSpace(c.String()), "\n")
			if last := lines[len(lines)-1]; !strings.Contains(last, `"new"`) {
				t.Fatalf("a client ended on an older state: %v", lines)
			}
		}
	}
}

func TestLongCommandLines(t *testing.T) {
	for name, c := range map[string]struct {
		size     int
		answered bool
		logged   string
	}{
		"a queue of thousands of files is read": {4 << 20, true, ""},
		"one past the limit is logged":          {17 << 20, false, "token too long"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := &syncBuffer{}
			orig := log.Writer()
			log.SetOutput(logs)
			t.Cleanup(func() { log.SetOutput(orig) })
			replies := &syncBuffer{}
			long := `{"cmd":"hello","name":"` + strings.Repeat("x", c.size) + `"}`
			in := io.MultiReader(strings.NewReader(long+"\n"), strings.NewReader(`{"cmd":"check"}`+"\n"))

			newHelper().serveClient(newClient(replies, nil), in)

			if got := strings.Contains(replies.String(), `"event":"check"`); got != c.answered {
				t.Errorf("command after the long one answered: %v, want %v", got, c.answered)
			}
			if !strings.Contains(logs.String(), c.logged) {
				t.Errorf("log %.300q lacks %q", logs.String(), c.logged)
			}
		})
	}
}

// serve.log is kept for bug reports; one command must not fill it.
func TestLongCommandsAreCutInTheLog(t *testing.T) {
	was := debug.Load()
	debug.Store(true)
	t.Cleanup(func() { debug.Store(was) })
	long := strings.Repeat("7", 1<<20)
	for name, line := range map[string]string{
		"bad JSON":        `{"cmd":` + long,
		"number overflow": `{"index":` + long + `}`,
		"valid command":   `{"cmd":"hello","name":"` + long + `"}`,
		"unknown command": `{"cmd":"` + long + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			logs := &syncBuffer{}
			orig := log.Writer()
			log.SetOutput(logs)
			t.Cleanup(func() { log.SetOutput(orig) })

			newHelper().serveClient(newClient(io.Discard, nil), strings.NewReader(line+"\n"))

			if got := logs.String(); got == "" || len(got) > 4<<10 {
				t.Errorf("logged %d bytes: %.200q", len(got), got)
			}
		})
	}
}

// castClient is a helper that knows some devices, and a client of it.
func castClient(t *testing.T, devs ...device) (*helper, *client, *testEvents) {
	h, events := newHelper(), &testEvents{}
	waitForSearches(t, h)
	c := newClient(events, nil)
	h.clients[c] = true
	h.setFound(t.Context(), "mdns", devs, nil)
	t.Cleanup(h.shutdown)
	return h, c, events
}

func (h *helper) current() activeSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sess
}

// early watches for a moment for what must not happen yet. A slow machine can
// make it miss that, but not see it wrongly.
func early(ok func() bool) bool {
	for end := time.Now().Add(150 * time.Millisecond); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if ok() {
			return true
		}
	}
	return false
}

// holdCleanup keeps a cast that plays from giving its device back until release.
func holdCleanup(m *mediaSession) (release func()) {
	hold := make(chan struct{})
	m.stopMpris = func() { <-hold }
	return func() { close(hold) }
}

func TestAQueueRightAfterAStopWaitsForTheLastOne(t *testing.T) {
	for _, again := range []int{1, 2} {
		t.Run(fmt.Sprintf("stopped and started %d times", again), func(t *testing.T) {
			isolate(t)
			tv := newFakeTV(t)
			h, c, events := castClient(t, device{ID: "tv", Host: "127.0.0.1", Port: tv.port, Protocols: []string{"chromecast"}})
			play := command{Cmd: "play", Device: "tv", Path: mediaFile(t, "a.mp3"), Port: 47833}
			h.handle(play, c)
			events.has(t, `"playerState":"PLAYING"`)
			first := h.current().(*mediaSession)
			release := holdCleanup(first)
			for range again {
				h.handle(command{Cmd: "stop"}, c)
				h.handle(play, c)
			}
			launches := func() int { l, _ := tv.log(); return len(l) }
			if early(func() bool { return launches() > 1 || len(events.errors()) > 0 }) {
				t.Error("the next cast began while the last one still used the TV")
			}
			release()
			eventually(t, "the next cast", func() bool { return launches() == 2 })
			if codes := events.errors(); len(codes) > 0 {
				t.Errorf("errors %v", codes)
			}
			tv.mu.Lock()
			defer tv.mu.Unlock()
			if !slices.Equal(tv.stops, []string{"s1"}) {
				t.Errorf("closed the apps %v", tv.stops)
			}
		})
	}
}

func TestWhichProtocolMirrors(t *testing.T) {
	for _, c := range []struct {
		protocols string
		airplay   bool // asked for
		want      string
	}{
		{"airplay chromecast", false, "*main.session"},
		{"airplay chromecast", true, "*main.airplaySession"},
		{"chromecast", true, "*main.session"},
		{"airplay", false, "*main.airplaySession"},
	} {
		s := newHelper().mirror(device{Protocols: strings.Fields(c.protocols)}, castOptions{Protocol: map[bool]string{true: "airplay"}[c.airplay]})
		if got := fmt.Sprintf("%T", s); got != c.want {
			t.Errorf("%s, AirPlay asked for: %v: got %s", c.protocols, c.airplay, got)
		}
	}
}

func TestAMovedMirrorKeepsItsOptions(t *testing.T) {
	both := device{ID: "tv2", Protocols: []string{"airplay", "chromecast"}}
	for _, protocol := range []string{"", "airplay"} {
		asked := castOptions{Audio: "both", Width: 2560, Height: 1440, FPS: 60, Kbps: 9000, Codec: "h264", Delay: 300, Protocol: protocol, AirplayPorts: "47840-47849"}
		for _, from := range []device{{ID: "tv", Protocols: []string{"chromecast"}}, {ID: "tv", Protocols: []string{"airplay"}}} {
			h := newHelper()
			var opts castOptions
			switch s := h.mirror(from, asked).(movable).again()(both).(type) {
			case *session:
				if opts = s.opts; protocol == "airplay" {
					t.Error("moved to Chromecast, though the user chose AirPlay")
				}
			case *airplaySession:
				if opts = s.opts; protocol != "airplay" {
					t.Error("moved to AirPlay")
				}
			}
			if opts != asked {
				t.Errorf("from %v: options %+v, want %+v", from.Protocols, opts, asked)
			}
		}
	}
}

// Clients follow the show by the kind, queue and index of the session.
func TestAMovedCastThatWaitsShowsItsQueue(t *testing.T) {
	queue := func(h *helper) activeSession {
		return newMediaSession(h, device{ID: "tv", Name: "Living room"}, asSources(linkA, linkB), 1, queueOptions{Interval: 8})
	}
	mirror := func(h *helper) activeSession { return newSession(h, device{ID: "tv"}, castOptions{}) }
	for name, c := range map[string]struct {
		cast     func(*helper) activeSession
		to, name string
		kind     string
	}{
		"queue":                   {queue, "tv2", "Bedroom", "media"},
		"queue to an unknown one": {queue, "unknown", "", "media"},
		"mirror":                  {mirror, "tv2", "Bedroom", "mirror"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := helperWithAStuckCast(t, c.cast, device{ID: "tv2", Name: "Bedroom", Protocols: []string{"chromecast"}})
				h.move(c.to, nil)
				st := h.stateEvent()["session"].(map[string]any)
				if name, known := st["name"]; known != (c.name != "") || known && name != c.name {
					t.Errorf("waits under the name %v, want %q", name, c.name)
				}
				if st["device"] != c.to || st["phase"] != "starting" || st["kind"] != c.kind || st["since"] != time.Now().Unix() {
					t.Errorf("waits as %v", st)
				}
				if c.kind == "media" {
					if queue, _ := st["queue"].([]map[string]any); st["index"] != 1 || st["interval"] != 8 || len(queue) != 2 || queue[1]["source"] != linkB {
						t.Errorf("waits as %v", st)
					}
				}
			})
		})
	}
}

// helperWithAStuckCast knows some devices and has a cast that never ends, so
// the next one only waits. It never searches the network. For a synctest
// bubble, which it leaves without anything still running.
func helperWithAStuckCast(t *testing.T, cast func(*helper) activeSession, devs ...device) *helper {
	h := newHelper()
	h.stopDiscover, h.listShown = func() {}, true
	h.setFound(t.Context(), "mdns", devs, nil)
	s := cast(h)
	last := s
	if _, waits := s.(*pendingSession); waits {
		last = newSession(h, device{ID: "last"}, castOptions{})
	}
	h.sess, h.running = s, &runningCast{last, owner{}, make(chan struct{})}
	t.Cleanup(func() {
		h.stop()
		time.Sleep(stopWait + time.Second) // what waits gives up by then
	})
	return h
}

func TestMovingAgainBeforeItPlaysKeepsThePosition(t *testing.T) {
	m := newMediaSession(newHelper(), device{ID: "tv"}, asSources(linkA), 0, queueOptions{})
	m.st, m.loaded = playerStatus{PlayerState: "PAUSED", CurrentTime: 50, at: time.Now()}, m.items[0]
	next := m.again()(device{ID: "tv2"}).(*mediaSession)
	last := next.again()(device{ID: "tv3"}).(*mediaSession)
	if next.opts.StartAt != 50 || last.opts.StartAt != 50 {
		t.Errorf("goes on at %v, then at %v", next.opts.StartAt, last.opts.StartAt)
	}
}

// The app of the last cast would stay open on the TV otherwise.
func TestQuittingWaitsForACastThatIsStillStopping(t *testing.T) {
	for name, then := range map[string]command{
		"stopped": {}, "stopped and started again": {Cmd: "play", Device: "tv", URL: linkB}, "moved": {Cmd: "move", Device: "tv2"},
	} {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent") // tv2 is searched
			tv := newFakeTV(t)
			known := device{ID: "tv", Host: "127.0.0.1", Port: tv.port, Protocols: []string{"chromecast"}}
			other := known
			other.ID = "tv2"
			h, c, events := castClient(t, known, other)
			h.handle(command{Cmd: "play", Device: "tv", URL: linkA}, c)
			events.has(t, `"playerState":"PLAYING"`)
			first := h.current().(*mediaSession)
			if then.Cmd != "move" {
				h.handle(command{Cmd: "stop"}, c)
			}
			if then.Cmd != "" {
				h.handle(then, c)
			}
			h.shutdown()
			select {
			case <-first.done:
			default:
				t.Error("quit while the cast was still stopping")
			}
			eventually(t, "the app is closed", func() bool { tv.mu.Lock(); defer tv.mu.Unlock(); return slices.Equal(tv.stops, []string{"s1"}) })
		})
	}
}

func TestADeviceIsForgottenAfterItsCast(t *testing.T) {
	gone := device{ID: "dlna:a", Protocol: "dlna", Protocols: []string{"dlna"}, Host: "10.0.0.6"}
	other := device{ID: "chromecast:b", Protocol: "chromecast", Protocols: []string{"chromecast"}, Host: "10.0.0.5"}
	listed := func(h *helper) (ids []string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return slices.Sorted(maps.Keys(h.devices))
	}
	t.Run("with a start given up while the list is closed", func(t *testing.T) {
		h := newHelper()
		h.devices[gone.ID], h.sess = gone, &pendingSession{id: gone.ID}
		h.stop()
		if ids := listed(h); len(ids) > 0 {
			t.Errorf("%v would keep its address for good", ids)
		}
	})
	t.Run("only once its cast is over", func(t *testing.T) {
		h := newHelper()
		s := newMediaSession(h, gone, asSources("/a.mp3"), 0, queueOptions{})
		h.devices[gone.ID] = gone
		h.sess, h.running = s, &runningCast{s, owner{}, make(chan struct{})}
		h.listShown, h.stopDiscover = true, func() {}
		s.Stop()
		h.mu.Lock()
		h.reserveLocked(gone.ID, nil)
		h.mu.Unlock()
		h.stop()
		h.setDiscovery(&client{}, false) // nor does closing the list forget it
		if ids := listed(h); !slices.Equal(ids, []string{gone.ID}) {
			t.Errorf("listed %v, so the next start has to search it again", ids)
		}
		h.endSession(s, "", nil)
		if ids := listed(h); len(ids) > 0 {
			t.Errorf("%v would keep its address for good", ids)
		}
	})
	t.Run("while the next cast starts", func(t *testing.T) {
		h := newHelper()
		h.setFound(t.Context(), "upnp", []device{gone}, nil)
		s := newMediaSession(h, gone, asSources("/a.mp3"), 0, queueOptions{})
		h.sess = s
		h.setFound(t.Context(), "upnp", nil, nil) // unplugged
		h.setFound(t.Context(), "mdns", []device{other}, nil)
		s.Stop()
		h.mu.Lock()
		h.sess = newMediaSession(h, other, asSources("/b.mp3"), 0, queueOptions{})
		h.mu.Unlock()
		h.endSession(s, "", nil)
		if ids := listed(h); !slices.Equal(ids, []string{other.ID}) {
			t.Errorf("listed %v", ids)
		}
	})
}

func TestAStopIsToldApartFromAnEnd(t *testing.T) {
	h := newHelper()
	m, s, a := newMediaSession(h, device{}, asSources(linkA), 0, queueOptions{}), newSession(h, device{}, castOptions{}), newAirplaySession(h, device{}, castOptions{})
	for _, c := range []struct {
		s   activeSession
		end func()
	}{{m, m.cancel}, {s, s.cancel}, {a, a.cancel}} {
		if ending(c.s) || toldToStop(c.s) {
			t.Errorf("%T ends before anything happened", c.s)
		}
		if c.end(); !ending(c.s) || toldToStop(c.s) {
			t.Errorf("%T that ended by itself: ending %v, told to stop %v", c.s, ending(c.s), toldToStop(c.s))
		}
		if c.s.Stop(); !toldToStop(c.s) {
			t.Errorf("%T doesn't know of the stop", c.s)
		}
	}
}

func TestAMoveDuringEditsKeepsIndexAndQueueTogether(t *testing.T) {
	m := newMediaSession(newHelper(), device{}, asSources("/0"), 0, queueOptions{})
	stop, stopped := make(chan struct{}), make(chan struct{})
	defer func() { close(stop); <-stopped }()
	go func() {
		defer close(stopped)
		for i := 0; ; i++ { // the last item of a queue of one or three
			select {
			case <-stop:
				return
			default:
			}
			m.edit(asSources([]string{"/0", "/1", "/2"}[:1+i%2*2]...), i%2*2)
		}
	}()
	for range 5000 {
		moved := m.again()(device{}).(*mediaSession)
		if n := len(moved.items); moved.index != n-1 {
			t.Fatalf("goes on at %d of %d", moved.index, n)
		}
	}
}

// A client can send a queue and edit it before it plays, or during a move.
func TestCommandsForACastThatWaitsReachIt(t *testing.T) {
	seek := func(to float64) command { return command{Cmd: "seek", Position: to} }
	edit := command{Cmd: "edit", Items: []commandItem{{URL: linkA}}}
	next := command{Cmd: "next"}
	many := []command{}
	for i := range 2 * maxEarly {
		many = append(many, seek(float64(i)))
	}
	replace := []command{{Cmd: "stop"}, {Cmd: "queue", Device: "a", Items: []commandItem{{URL: linkB}}}}
	move := func(to string) command { return command{Cmd: "move", Device: to} }
	for name, c := range map[string]struct{ sent, want []command }{
		"in their order":                           {append(replace, seek(1), edit, next, seek(2), next), []command{seek(1), edit, next, seek(2), next}},
		"not without end":                          {append(replace, many...), many[:maxEarly]},
		"after a move":                             {[]command{move("a"), edit, next}, []command{edit, next}},
		"also after a second move":                 {[]command{move("a"), edit, move("b"), next}, []command{edit, next}},
		"also those the moved one had no time for": {[]command{edit, next, move("a"), seek(1)}, []command{edit, next, seek(1)}},
		"but not after a stop":                     {append(slices.Clone(append(replace, edit)), append(replace, next)...), []command{next}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				queue := func(h *helper) activeSession {
					return newMediaSession(h, device{ID: "tv"}, asSources(linkA, linkB), 0, queueOptions{})
				}
				// These speak nothing, so their casts end before they read a command.
				h := helperWithAStuckCast(t, queue, device{ID: "a"}, device{ID: "b"})
				stuck := h.current()
				for _, c := range c.sent {
					h.handle(c, &client{w: io.Discard})
				}
				var begun *mediaSession
				synctest.Wait() // it has its device, and waits for the stuck cast
				h.mu.Lock()
				waiting := h.sess.(*pendingSession)
				create := waiting.create
				waiting.create = func(d device) activeSession { begun = create(d).(*mediaSession); return begun }
				h.mu.Unlock()
				h.endSession(stuck, "", nil)
				synctest.Wait()
				got := begun.unread()
				if len(got) != len(c.want) {
					t.Fatalf("got %v, want %v", got, c.want)
				}
				for i, want := range c.want {
					if got[i].Cmd != want.Cmd || got[i].Position != want.Position || len(got[i].sources) != len(want.Items) {
						t.Errorf("command %d: %v, want %v", i, got[i], want)
					}
				}
			})
		})
	}
}

// A renderer merges the commands that wait for it.
func TestCommandsLeftByARenderer(t *testing.T) {
	m := newMediaSession(newHelper(), device{upnp: &upnpDevice{}}, asSources(linkA), 0, queueOptions{})
	names := func(cmds []command) (names []string) {
		for _, c := range cmds {
			names = append(names, c.Cmd)
		}
		return names
	}
	expect := func(cmds ...string) {
		for _, c := range cmds {
			m.control(command{Cmd: c})
		}
	}
	expect("next", "pause", "next")
	if got := names(m.unread()); !slices.Equal(got, []string{"next", "next"}) {
		t.Errorf("left %v", got)
	}
	m.orders.miss(command{Cmd: "seek"}) // the device didn't answer
	expect("pause")
	if got := names(m.unread()); !slices.Equal(got, []string{"seek", "pause"}) {
		t.Errorf("left %v", got)
	}
	expect("previous", "previous", "next", "repeat")
	if got := names(m.unread()); !slices.Equal(got, []string{"previous", "repeat"}) {
		t.Errorf("left %v", got)
	}
}

func TestAnEditBeforeTheCastBeginsPlays(t *testing.T) {
	isolate(t)
	tv := newFakeTV(t)
	h, c, events := castClient(t, device{ID: "tv", Host: "127.0.0.1", Port: tv.port, Protocols: []string{"chromecast"}})
	h.handle(command{Cmd: "play", Device: "tv", URL: linkA}, c)
	events.has(t, `"playerState":"PLAYING"`)
	first := h.current().(*mediaSession)
	release := holdCleanup(first)
	h.handle(command{Cmd: "stop"}, c)
	h.handle(command{Cmd: "play", Device: "tv", URL: linkA}, c)
	h.handle(command{Cmd: "edit", Items: []commandItem{{URL: linkB}}}, c)
	release()
	eventually(t, "the edited queue plays", func() bool {
		_, loads := tv.log()
		return loads[len(loads)-1] == "b.mp4"
	})
}

// A TV that only its DLNA half is known of may have AirPlay, so moving a mirror
// there waits for the search. What the user does meanwhile counts more.
func TestAMoveThatWaitsForAirPlayCanBeOvertaken(t *testing.T) {
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent") // a second search fails, which clients see
	mirror := func(h *helper) activeSession { return newSession(h, device{ID: "tv"}, castOptions{}) }
	pending := func(h *helper) activeSession {
		return h.reserveLocked("tv", func(d device) activeSession { return h.mirror(d, castOptions{}) })
	}
	move := func(to string) command { return command{Cmd: "move", Device: to} }
	start := command{Cmd: "start", Device: "b"}
	for name, c := range map[string]struct {
		cast  func(h *helper) activeSession
		then  []command
		found bool
		want  string
		codes []string
	}{
		"not overtaken":              {mirror, nil, true, "dlna:x", nil},
		"not overtaken, not found":   {mirror, nil, false, "tv", []string{"launchRefused"}},
		"of one that only starts":    {pending, nil, true, "dlna:x", nil},
		"by a move":                  {mirror, []command{move("b")}, true, "b", nil},
		"by a move, not found":       {mirror, []command{move("b")}, false, "b", nil},
		"by a move that waits too":   {mirror, []command{move("dlna:y"), move("dlna:x")}, true, "dlna:x", nil},
		"by staying":                 {mirror, []command{move("tv")}, true, "tv", nil},
		"by a stop":                  {pending, []command{{Cmd: "stop"}}, false, "", nil},
		"by a stop of one that runs": {mirror, []command{{Cmd: "stop"}}, false, "tv", nil}, // it still ends
		"by a stop and a start":      {pending, []command{{Cmd: "stop"}, start}, true, "b", nil},
		"by its end":                 {mirror, []command{{Cmd: "ended"}}, false, "", nil},
		"by its end and a start":     {mirror, []command{{Cmd: "ended"}, start}, true, "b", nil},
	} {
		for _, shown := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, list shown: %v", name, shown), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					known := device{ID: "b", Protocols: []string{"chromecast"}}
					set(t, &stopWait, time.Hour) // only the wait for the search is meant
					h := helperWithAStuckCast(t, c.cast, known)
					h.listShown = shown
					events := &testEvents{}
					client := newClient(events, nil)
					h.clients[client] = true
					h.handle(move("dlna:x"), client)
					synctest.Wait()
					for _, then := range c.then {
						if then.Cmd == "ended" { // by itself
							h.mu.Lock()
							h.sess = nil
							h.mu.Unlock()
							continue
						}
						h.handle(then, client)
						synctest.Wait()
					}
					if c.found {
						h.setFound(t.Context(), "mdns", []device{known, {ID: "airplay:x", Host: "10.0.0.5", AirplayPort: 7000, Protocol: "airplay", Protocols: []string{"airplay"}}}, nil)
						h.setFound(t.Context(), "upnp", []device{{ID: "dlna:x", Host: "10.0.0.5", Protocol: "dlna", Protocols: []string{"dlna"}, upnp: &upnpDevice{}}}, nil)
					}
					time.Sleep(10 * time.Second)
					got := ""
					if s := h.current(); s != nil {
						got = s.deviceID()
					}
					if got != c.want || !slices.Equal(events.errors(), c.codes) {
						t.Errorf("casts to %q with the errors %v, want %q and %v", got, events.errors(), c.want, c.codes)
					}
				})
			})
		}
	}
}

// The device can only be told once it has loaded the item.
func TestCommandsBeforeAnItemIsLoadedReachIt(t *testing.T) {
	seek := func(to float64) command { return command{Cmd: "seek", Position: to} }
	pause, resume, next := command{Cmd: "pause"}, command{Cmd: "resume"}, command{Cmd: "next"}
	for name, c := range map[string]struct {
		sent  []command
		load  string // the last one
		state string
		at    float64
	}{
		"a pause":                     {[]command{pause}, "a.mp4", "PAUSED", 0},
		"a pause taken back":          {[]command{pause, resume}, "a.mp4", "PLAYING", 0},
		"the last seek":               {[]command{seek(20), seek(30)}, "a.mp4", "PLAYING", 30},
		"none for another item":       {[]command{pause, seek(30), next}, "b.mp4", "PLAYING", 0},
		"one for the item it goes to": {[]command{next, seek(30)}, "b.mp4", "PLAYING", 30},
	} {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			tv := newFakeTV(t)
			m := newMediaSession(newHelper(), device{ID: "tv", Host: "127.0.0.1", Port: tv.port, Protocols: []string{"chromecast"}}, asSources(linkA, linkB), 0, queueOptions{})
			for _, c := range c.sent {
				m.control(c)
			}
			go m.run()
			t.Cleanup(func() { m.Stop(); m.Wait(5 * time.Second) })
			done := func() bool {
				_, loads := tv.log()
				st := m.status()
				return len(loads) > 0 && loads[len(loads)-1] == c.load && st["playerState"] == c.state && st["paused"] == (c.state == "PAUSED") && st["position"] == c.at
			}
			eventually(t, "the commands took effect", done)
			if early(func() bool { return !done() }) {
				t.Errorf("it changed again: %v", m.status())
			}
		})
	}
}

// What is loaded plays on while the next item is prepared, or converted. A
// pause is for both, a seek only for the item that clients see.
func TestCommandsWhileTheNextItemIsPrepared(t *testing.T) {
	isolate(t)
	tv := newFakeTV(t)
	m := newMediaSession(newHelper(), device{ID: "tv", Host: "127.0.0.1", Port: tv.port, Protocols: []string{"chromecast"}}, asSources(linkA, linkB), 0, queueOptions{})
	go m.run()
	t.Cleanup(func() { m.Stop(); m.Wait(5 * time.Second) })
	tvIs := func(state string, at float64) func() bool {
		return func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.st.PlayerState == state && m.st.CurrentTime == at
		}
	}
	next := m.items[1]
	status := func() string { m.mu.Lock(); defer m.mu.Unlock(); return next.status }
	eventually(t, "both are ready", func() bool { return status() == "ready" && tvIs("PLAYING", 0)() })
	m.mu.Lock()
	next.status = "preparing" // stands for a long conversion
	m.mu.Unlock()
	m.control(command{Cmd: "next"})
	m.control(command{Cmd: "pause"})
	eventually(t, "the first one holds", tvIs("PAUSED", 0))
	m.control(command{Cmd: "seek", Position: 30})
	if early(tvIs("PLAYING", 30)) {
		t.Error("the first one was moved")
	}
	m.mu.Lock()
	next.status = "ready"
	m.mu.Unlock()
	m.ready <- next
	eventually(t, "the next one is loaded", func() bool { _, loads := tv.log(); return loads[len(loads)-1] == "b.mp4" })
	eventually(t, "its commands arrive", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.loaded == next && len(m.early) == 0 })
	if st := m.status(); st["paused"] != true || st["index"] != 1 {
		t.Errorf("state %v", st)
	}
}

// loadOn gives a session a connection that swallows everything.
func loadOn(t *testing.T, m *mediaSession, it *queueItem) {
	t.Helper()
	here, there := net.Pipe()
	t.Cleanup(func() { here.Close() })
	go io.Copy(io.Discard, there)
	m.cast = &castConn{conn: here}
	m.load(it)
}

// Loading resets what the user chose for the item before it was loaded.
func TestWhatIsHeldForAnItem(t *testing.T) {
	photo := "http://127.0.0.1:1/a.jpg"
	loaded := playerStatus{SessionID: 1, PlayerState: "BUFFERING"}
	tracks := func(ids ...int) map[string]any { return map[string]any{"activeTrackIds": ids} }
	for name, c := range map[string]struct {
		source       string
		do           func(m *mediaSession)
		paused, subs bool
	}{
		"nothing":                        {linkA, func(m *mediaSession) {}, false, true},
		"a pause":                        {linkA, func(m *mediaSession) { m.paused = true; m.send("PAUSE", nil) }, true, true},
		"no pause of an earlier item":    {linkA, func(m *mediaSession) { m.paused = true }, false, true},
		"a pause of a photo":             {photo, func(m *mediaSession) { m.paused = true; m.send("PAUSE", nil) }, true, true},
		"a slideshow started after that": {photo, func(m *mediaSession) { m.paused = true; m.send("PAUSE", nil); m.paused = false }, false, true},
		"subtitles off":                  {linkA, func(m *mediaSession) { m.subsOn = false; m.send("EDIT_TRACKS_INFO", tracks()) }, false, false},
		"subtitles off and on again": {linkA, func(m *mediaSession) {
			m.subsOn = false
			m.send("EDIT_TRACKS_INFO", tracks())
			m.subsOn = true
			m.send("EDIT_TRACKS_INFO", tracks(1))
		}, false, true},
		"no pause of an item that was replaced": {linkA, func(m *mediaSession) { m.paused = true; m.send("PAUSE", nil); m.edit(asSources(linkB), 0) }, false, false},
		"no pause of the round before":          {linkA, func(m *mediaSession) { m.paused = true; m.send("PAUSE", nil); m.showing(1); m.showing(0) }, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMediaSession(newHelper(), device{}, asSources(c.source, linkB), 0, queueOptions{Repeat: "show", Interval: 5})
			m.items[0].media.subURL = "http://127.0.0.1:1/a.vtt"
			c.do(m)
			loadOn(t, m, m.items[0])
			m.sendEarly()
			m.st = loaded
			m.sendEarly()
			if m.paused != c.paused || m.subsOn != c.subs || len(m.early) > 0 {
				t.Errorf("paused %v, subtitles %v, %d still to send", m.paused, m.subsOn, len(m.early))
			}
		})
	}
}

// A Chromecast names the media before its player can take a command.
func TestNothingIsSentToAPlayerThatHasNothingYet(t *testing.T) {
	m := newMediaSession(newHelper(), device{}, asSources(linkA), 0, queueOptions{})
	loadOn(t, m, m.items[0])
	m.st = playerStatus{SessionID: 1, PlayerState: "IDLE"}
	m.send("PAUSE", nil)
	m.sendEarly()
	if len(m.early) != 1 {
		t.Error("the pause was sent")
	}
	m.st.PlayerState = "BUFFERING"
	m.sendEarly()
	if len(m.early) > 0 {
		t.Error("the pause wasn't sent")
	}
}

func TestAMoveTakesWhatIsHeldForAnItem(t *testing.T) {
	seek := map[string]any{"currentTime": 30.0}
	for name, c := range map[string]struct {
		source string
		do     func(m *mediaSession)
		want   []command
	}{
		"a pause":       {linkA, func(m *mediaSession) { m.paused = true; m.send("PAUSE", nil) }, []command{{Cmd: "pause"}}},
		"a seek":        {linkA, func(m *mediaSession) { m.send("SEEK", seek) }, []command{{Cmd: "seek", Position: 30}}},
		"subtitles off": {linkA, func(m *mediaSession) { m.send("EDIT_TRACKS_INFO", map[string]any{"activeTrackIds": []int{}}) }, []command{{Cmd: "subtitles"}}},
		"subtitles on":  {linkA, func(m *mediaSession) { m.send("EDIT_TRACKS_INFO", map[string]any{"activeTrackIds": []int{1}}) }, []command{{Cmd: "subtitles", On: true}}},
		"before later ones": {linkA, func(m *mediaSession) {
			m.send("SEEK", seek)
			m.control(command{Cmd: "seek", Position: 40})
		}, []command{{Cmd: "seek", Position: 30}, {Cmd: "seek", Position: 40}}},
		"missed before an edit": {linkA, func(m *mediaSession) {
			m.orders.miss(command{Cmd: "pause"})
			m.control(command{Cmd: "edit", Index: 7})
		}, []command{{Cmd: "pause"}, {Cmd: "edit"}}},
		"subtitles that are off":          {linkA, func(m *mediaSession) { m.loaded = m.items[0]; m.items[0].media.subURL = linkB }, []command{{Cmd: "subtitles"}}},
		"none that are on":                {linkA, func(m *mediaSession) { m.loaded, m.subsOn = m.items[0], true; m.items[0].media.subURL = linkB }, nil},
		"none for another item":           {linkA, func(m *mediaSession) { m.send("SEEK", seek); m.index = 1 }, nil},
		"no pause of a show that goes on": {"http://127.0.0.1:1/a.jpg", func(m *mediaSession) { m.paused = true; m.send("PAUSE", nil); m.paused = false }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := helperWithAStuckCast(t, func(h *helper) activeSession {
					m := newMediaSession(h, device{ID: "tv"}, asSources(c.source, linkB), 0, queueOptions{})
					c.do(m)
					return m
				}, device{ID: "a"})
				h.handle(command{Cmd: "move", Device: "a"}, &client{w: io.Discard})
				got := h.current().(*pendingSession).early
				if !slices.EqualFunc(got, c.want, func(a, b command) bool { return a.Cmd == b.Cmd && a.Position == b.Position && a.On == b.On }) {
					t.Errorf("took %v, want %v", got, c.want)
				}
			})
		})
	}
}

func TestAStateIsSentOnce(t *testing.T) {
	h, events := newHelper(), &testEvents{}
	h.clients[newClient(events, nil)] = true
	states := func(e *testEvents) int { return len(e.told()) }
	h.emitState()
	h.emitState()
	if n := states(events); n != 1 {
		t.Errorf("sent %d times", n)
	}
	setName := func(name string) { h.mu.Lock(); h.noCast = []string{name}; h.mu.Unlock() }

	// A new client gets it, and what it was told is no reason to keep a change
	// from it: here one that is over before the others heard of it.
	setName("TV")
	in, out := io.Pipe()
	defer out.Close()
	late := &testEvents{}
	go h.serveClient(newClient(late, nil), in)
	eventually(t, "state for the new client", func() bool { return states(late) == 1 })
	h.mu.Lock()
	h.noCast = nil
	h.mu.Unlock()
	h.emitState()
	if n := states(late); n != 2 {
		t.Errorf("the new client got %d states, want the one that counts now as well", n)
	}
}

// slowDisk is a cast whose files can only be removed later.
type slowDisk struct {
	activeSession
	free chan struct{}
}

func (s *slowDisk) run() (string, error) { return "", nil }
func (s *slowDisk) Wait(d time.Duration) {
	select {
	case <-s.free:
	case <-time.After(d):
	}
}

func TestQuittingWaitsForTheFilesOfEveryCast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHelper()
		h.stopDiscover, h.listShown = func() {}, true
		h.setFound(t.Context(), "mdns", []device{{ID: "tv"}}, nil)
		var casts []*slowDisk
		for range 2 {
			s := &slowDisk{&refusedMirror{device{ID: "tv"}}, make(chan struct{})}
			casts = append(casts, s)
			h.start("tv", &client{w: io.Discard}, func(device) activeSession { return s })
			synctest.Wait()
		}
		close(casts[1].free)
		quit := make(chan struct{})
		go func() { h.shutdown(); close(quit) }()
		synctest.Wait()
		select {
		case <-quit:
			t.Error("left the files of the older cast")
		default:
		}
		close(casts[0].free)
		<-quit

		// Not for longer than for one.
		h.mu.Lock()
		for range 2 {
			h.cleaning[&slowDisk{&refusedMirror{}, make(chan struct{})}] = true
		}
		h.mu.Unlock()
		began := time.Now()
		if h.shutdown(); time.Since(began) != stopWait {
			t.Errorf("took %v", time.Since(began))
		}
	})
}

// A move can bring more than the limit already.
func TestAWaitingCastDoesntKeepCommandsWithoutEnd(t *testing.T) {
	p := &pendingSession{early: make([]command, maxEarly+1)}
	p.keepLocked(command{Cmd: "pause"})
	if n := len(p.early); n != maxEarly+1 {
		t.Errorf("%d commands wait", n)
	}
}

// What a device was told but hadn't done yet moves along, and nothing twice.
func TestAMoveTakesTheCommandInWorkAlong(t *testing.T) {
	seek := command{Cmd: "seek", Position: 40}
	for name, c := range map[string]struct {
		send  command
		stuck string
		want  func(to *fakeRenderer) bool
		index int
	}{
		"a seek":   {seek, "Seek", func(to *fakeRenderer) bool { return to.playsAt(40) }, 0},
		"a pause":  {command{Cmd: "pause"}, "Pause", func(to *fakeRenderer) bool { return to.has(func() bool { return to.state == "PAUSED_PLAYBACK" }) }, 0},
		"one step": {command{Cmd: "next"}, "SetAVTransportURI", func(to *fakeRenderer) bool { return to.playsAt(0) }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			from, to := newFakeRenderer(t, "Study", false), newFakeRenderer(t, "Kitchen", true)
			h, client, events := castClient(t, from.device())
			h.setFound(t.Context(), "upnp", []device{to.device()}, nil)
			var q []commandItem
			for _, n := range []string{"a.mp3", "b.mp3", "c.mp3"} {
				q = append(q, commandItem{Path: song(t, n).Source})
			}
			h.handle(command{Cmd: "queue", Device: "dlna:Study", Items: q}, client)
			events.has(t, `"playerState":"PLAYING"`)
			never := make(chan struct{})
			t.Cleanup(func() { close(never) })
			was := count(from.did(), c.stuck)
			from.set(func() { from.late[c.stuck] = never })
			h.handle(c.send, client)
			eventually(t, "the device has it", func() bool { return count(from.did(), c.stuck) > was })
			h.handle(command{Cmd: "move", Device: "sonos:Kitchen"}, client)
			eventually(t, "it arrives", func() bool { return c.want(to) })
			if early(func() bool { return !c.want(to) || h.current().status()["index"] != c.index }) {
				t.Errorf("the device did %v, state %v", to.did(), h.current().status())
			}
		})
	}
	t.Run("a seek on a Chromecast", func(t *testing.T) {
		isolate(t)
		tv, tv2 := newFakeTV(t), newFakeTV(t)
		tv.deaf = "SEEK"
		dev := func(id string, tv *fakeTV) device {
			return device{ID: id, Host: "127.0.0.1", Port: tv.port, Protocols: []string{"chromecast"}}
		}
		h, c, events := castClient(t, dev("tv", tv), dev("tv2", tv2))
		h.handle(command{Cmd: "play", Device: "tv", URL: linkA}, c)
		events.has(t, `"playerState":"PLAYING"`)
		m := h.current().(*mediaSession)
		h.handle(seek, c)
		eventually(t, "it is sent", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.seeking != 0 })
		h.handle(command{Cmd: "move", Device: "tv2"}, c)
		eventually(t, "it goes on", func() bool { _, loads := tv2.log(); return len(loads) == 1 })
		tv2.mu.Lock()
		defer tv2.mu.Unlock()
		if at := tv2.starts[0]; at != 40 {
			t.Errorf("goes on at %v", at)
		}
	})
}

// Whatever the cast is at when it moves, each step counts once.
func TestAStepRightBeforeAMove(t *testing.T) {
	run := func(t *testing.T, items []commandItem, ids [2]string, devs ...device) {
		h, c, _ := castClient(t, devs...)
		if devs[0].upnp != nil {
			h.setFound(t.Context(), "upnp", devs, nil)
		}
		h.handle(command{Cmd: "queue", Device: ids[0], Items: items, Repeat: "show"}, c)
		want := 0
		for i := range 30 {
			step := []string{"next", "previous", "next", "next"}[i%4]
			want += map[string]int{"next": 1, "previous": len(items) - 1}[step]
			cast := func() bool {
				m, plays := h.current().(*mediaSession)
				return plays && m.status()["phase"] == "casting"
			}
			if i%3 > 0 { // else it is still starting
				eventually(t, "it plays", cast)
			}
			h.handle(command{Cmd: step}, c)
			h.handle(command{Cmd: "move", Device: ids[(i+1)%2]}, c)
		}
		index := func() any { return h.current().status()["index"] }
		eventually(t, "the last one begins", func() bool { _, plays := h.current().(*mediaSession); return plays })
		eventually(t, "all steps are done", func() bool { return index() == want%len(items) })
		if early(func() bool { return index() != want%len(items) }) {
			t.Errorf("at %v instead of %d", index(), want%len(items))
		}
	}
	t.Run("Chromecast", func(t *testing.T) {
		isolate(t)
		dev := func(id string) device {
			return device{ID: id, Host: "127.0.0.1", Port: newFakeTV(t).port, Protocols: []string{"chromecast"}}
		}
		links := []commandItem{{URL: linkA}, {URL: linkB}, {URL: photoA}, {URL: photoB}, {URL: linkA + "?2"}}
		run(t, links, [2]string{"tv", "tv2"}, dev("tv"), dev("tv2"))
	})
	t.Run("DLNA", func(t *testing.T) {
		isolate(t)
		var songs []commandItem
		for _, name := range []string{"a.mp3", "b.mp3", "c.mp3", "d.mp3", "e.mp3"} {
			songs = append(songs, commandItem{Path: song(t, name).Source})
		}
		run(t, songs, [2]string{"dlna:Study", "dlna:Attic"}, newFakeRenderer(t, "Study", false).device(), newFakeRenderer(t, "Attic", false).device())
	})
}

// The move reads the item and the command one after the other, while the loop
// of the old cast can still be at it.
func TestTheCommandInWork(t *testing.T) {
	for _, dev := range []device{{}, {upnp: &upnpDevice{}}} {
		cast := func() *mediaSession {
			m := newMediaSession(newHelper(), dev, asSources(linkA, linkB), 0, queueOptions{})
			m.control(command{Cmd: "next"})
			m.control(command{Cmd: "seek", Position: 5})
			if c, ok := m.take(); !ok || c.Cmd == "seek" {
				t.Fatalf("took %q first", c.Cmd)
			}
			return m
		}
		left := func(m *mediaSession) (names string) {
			for _, c := range m.unread() {
				names += c.Cmd + " "
			}
			return names
		}
		m := cast()
		m.Stop()
		if m.did(); m.showing(1) != nil || m.index != 0 {
			t.Error("the stopped cast goes on")
		}
		if c, ok := m.take(); ok {
			t.Errorf("the stopped cast took %q", c.Cmd)
		}
		if got := left(m); got != "next seek " {
			t.Errorf("not shown yet: left %q", got)
		}
		m = cast()
		m.showing(1)
		m.Stop()
		if got := left(m); got != "seek " {
			t.Errorf("shown: left %q", got)
		}
		m = cast()
		m.did()
		m.Stop()
		if got := left(m); got != "seek " {
			t.Errorf("done: left %q", got)
		}
	}
}
