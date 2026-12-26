package main

import (
	"bytes"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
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
	for range 300 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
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
	found := map[string]chan string{}
	for _, id := range []string{"first", "second"} {
		c := make(chan string, 1)
		found[id] = c
		go func() {
			d, _ := h.lookup(id)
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
			h.sess = s
			go func() { // what run does when stopped
				<-stopped
				h.mu.Lock()
				h.sess = nil
				h.mu.Unlock()
				close(done)
			}()

			h.move("atv")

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
