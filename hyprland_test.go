package main

import (
	"bufio"
	"encoding/json"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Two browser windows of one size on a 1.5 scale monitor: the stream of a
// window share is its logical size times the scale, rounded.
func twoZenWindows() []hyprWindow {
	return []hyprWindow{
		{Address: "0x55abbec6e620", Title: "Docs — Zen Browser", Size: [2]int{1267, 1384}, Monitor: 0},
		{Address: "0x55abbec6f000", Title: "Mail — Zen Browser", Size: [2]int{1267, 1384}, Monitor: 0},
		{Address: "0x55abbea55f50", Title: "~", Size: [2]int{800, 600}, Monitor: 0},
	}
}

func fixedList(ws []hyprWindow) func() ([]hyprWindow, map[int]float64, error) {
	return func() ([]hyprWindow, map[int]float64, error) { return ws, map[int]float64{0: 1.5}, nil }
}

func TestWindowTrackerEndsOnlyForTheSharedWindow(t *testing.T) {
	tr := &windowTracker{w: 1901, h: 2076, list: fixedList(twoZenWindows())}
	if tr.event("closewindow>>55abbec6e620") {
		t.Fatal("a close before the share was announced ended the cast")
	}
	tr.event("screencastv2>>1,window,Docs — Zen Browser")
	if tr.event("closewindow>>55abbec6f000") {
		t.Fatal("closing the other browser window ended the cast")
	}
	if tr.event("activewindowv2>>55abbec6e620") {
		t.Fatal("an unrelated event ended the cast")
	}
	if !tr.event("closewindow>>55abbec6e620") {
		t.Fatal("closing the shared window did not end the cast")
	}
}

func TestWindowTrackerIgnoresOtherShares(t *testing.T) {
	tr := &windowTracker{w: 1901, h: 2076, list: fixedList(twoZenWindows())}
	tr.event("screencastv2>>1,monitor,DP-2")              // a monitor share
	tr.event("screencastv2>>0,window,Docs — Zen Browser") // a share pausing is no announcement
	if tr.candidates != nil {
		t.Fatalf("matched windows from events that announce no window share: %v", tr.candidates)
	}
	// A window of another size, shared by another app, doesn't match it.
	tr.event("screencastv2>>1,window,~")
	if tr.candidates["55abbea55f50"] {
		t.Fatal("took a window of another size for the shared one")
	}
	if tr.event("closewindow>>55abbea55f50") {
		t.Fatal("ended for a window of another size")
	}
}

func TestWindowTrackerStaleTitleFallsBackToSize(t *testing.T) {
	tr := &windowTracker{w: 1901, h: 2076, list: fixedList(twoZenWindows())}
	tr.event("screencastv2>>1,window,Title from an earlier cast")
	if tr.event("closewindow>>55abbec6e620") {
		t.Fatal("ended while another window of the stream's size is open")
	}
	if tr.event("closewindow>>55abbea55f50") {
		t.Fatal("ended for a window of another size")
	}
	if !tr.event("closewindow>>55abbec6f000") {
		t.Fatal("did not end once every window of the stream's size closed")
	}
}

func TestWindowTrackerWaitsForAllLookalikes(t *testing.T) {
	ws := twoZenWindows()
	ws[1].Title = ws[0].Title
	tr := &windowTracker{w: 1901, h: 2076, list: fixedList(ws)}
	tr.event("screencastv2>>1,window,Docs — Zen Browser")
	if tr.event("closewindow>>55abbec6e620") {
		t.Fatal("ended while a window that may be the shared one is still open")
	}
	if !tr.event("closewindow>>55abbec6f000") {
		t.Fatal("did not end once every candidate closed")
	}
}

func TestWindowTrackerNarrowsLookalikes(t *testing.T) {
	ws := twoZenWindows()
	ws[1].Title = ws[0].Title
	list := ws
	tr := &windowTracker{w: 1901, h: 2076, list: func() ([]hyprWindow, map[int]float64, error) { return list, map[int]float64{0: 1.5}, nil }}
	tr.event("screencastv2>>1,window,Docs — Zen Browser")
	// After a resize Hyprland announces the share again under the current title.
	list = append([]hyprWindow(nil), ws...)
	list[0].Title, list[0].Size = "Other page — Zen Browser", [2]int{900, 700}
	tr.event("screencastv2>>1,window,Other page — Zen Browser")
	if !tr.event("closewindow>>55abbec6e620") {
		t.Fatal("did not end after the announcement singled out the shared window")
	}
}

// Hyprland flaps screencastv2 0/1 about twice a second for the whole cast.
// Once the shared window is found, an unchanged title costs no requests.
func TestWindowTrackerFlappingShareAsksOnce(t *testing.T) {
	calls := 0
	tr := &windowTracker{w: 1901, h: 2076, list: func() ([]hyprWindow, map[int]float64, error) {
		calls++
		return twoZenWindows(), map[int]float64{0: 1.5}, nil
	}}
	for range 3 {
		tr.event("screencastv2>>1,window,Docs — Zen Browser")
		tr.event("screencastv2>>0,window,Docs — Zen Browser")
	}
	if calls != 1 {
		t.Errorf("listed the windows %d times for one title, want 1", calls)
	}
	tr.event("screencastv2>>1,window,Mail — Zen Browser")
	if calls != 2 {
		t.Errorf("a new title did not list the windows again (%d calls)", calls)
	}
}

// Users attach logs to issues, so they hold no window titles beyond the shared
// window's, and no list of the windows that are open.
func TestWindowTrackerLogsNoOtherTitles(t *testing.T) {
	var log strings.Builder
	defer captureDebug(&log)()
	tr := &windowTracker{w: 5000, h: 5000, list: fixedList(twoZenWindows())}
	tr.event("screencastv2>>1,window,Nothing like it")
	tr.event("closewindow>>55abbea55f50")
	for _, secret := range []string{"Docs", "Mail", "~"} {
		if strings.Contains(log.String(), secret) {
			t.Errorf("log names another window (%q): %s", secret, log.String())
		}
	}
}

func TestWindowTrackerTitleCutAt1024Bytes(t *testing.T) {
	long := strings.Repeat("x", 1100)
	ws := []hyprWindow{{Address: "0xabc", Title: long, Size: [2]int{100, 100}}}
	tr := &windowTracker{w: 100, h: 100, list: func() ([]hyprWindow, map[int]float64, error) { return ws, map[int]float64{}, nil }}
	sent := long[:1024-len("1,window,")]
	tr.event("screencastv2>>1,window," + sent)
	if !tr.event("closewindow>>abc") {
		t.Fatal("a title cut by the event socket was not matched")
	}
}

func TestWindowTrackerTitleAsSent(t *testing.T) {
	ws := []hyprWindow{{Address: "0xabc", Title: "a, b\nc", Size: [2]int{100, 100}}}
	tr := &windowTracker{w: 100, h: 100, list: func() ([]hyprWindow, map[int]float64, error) { return ws, map[int]float64{}, nil }}
	tr.event("screencastv2>>1,window,a, b c")
	if !tr.event("closewindow>>abc") {
		t.Fatal("a title with a comma and a newline was not matched")
	}
}

// captureDebug turns debug logging on and sends the log to w until the
// returned func restores both.
func captureDebug(w io.Writer) func() {
	prev := debug.Swap(true)
	log.SetOutput(w)
	return func() { log.SetOutput(os.Stderr); debug.Store(prev) }
}

func TestScaledSizeMatches(t *testing.T) {
	for _, c := range []struct {
		logical, pixels int
		scale           float64
		want            bool
	}{
		{1267, 1901, 1.5, true},
		{1267, 1900, 1.5, true},
		{1267, 1800, 1.5, false},
		{800, 800, 1, true},
		{800, 803, 1, false},
	} {
		if got := scaledSizeMatches(c.logical, c.scale, c.pixels); got != c.want {
			t.Errorf("scaledSizeMatches(%d, %v, %d) = %v, want %v", c.logical, c.scale, c.pixels, got, c.want)
		}
	}
}

func TestWatchHyprlandWindowOffHyprland(t *testing.T) {
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "")
	closed, stop := watchHyprlandWindow(100, 100)
	defer stop()
	if closed != nil {
		t.Fatal("a watch started without Hyprland")
	}
}

// fakeHyprland serves Hyprland's two sockets: requests on .socket.sock and
// the event stream on .socket2.sock, fed from events.
func fakeHyprland(t *testing.T, windows []hyprWindow, events <-chan string) {
	t.Helper()
	rt := t.TempDir()
	dir := filepath.Join(rt, "hypr", "sig")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", rt)
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "sig")

	req, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	ev, err := net.Listen("unix", filepath.Join(dir, ".socket2.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { req.Close(); ev.Close() })
	go func() {
		for {
			c, err := req.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 64)
			n, _ := c.Read(buf)
			switch string(buf[:n]) {
			case "j/clients":
				json.NewEncoder(c).Encode(windows)
			case "j/monitors":
				c.Write([]byte(`[{"id":0,"scale":1.5}]`))
			}
			c.Close()
		}
	}()
	go func() {
		c, err := ev.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		w := bufio.NewWriter(c)
		for e := range events {
			w.WriteString(e + "\n")
			w.Flush()
		}
	}()
}

func TestWatchHyprlandWindowEndsOnClose(t *testing.T) {
	events := make(chan string, 4)
	t.Cleanup(func() { close(events) })
	fakeHyprland(t, twoZenWindows(), events)
	closed, stop := watchHyprlandWindow(1901, 2076)
	defer stop()
	if closed == nil {
		t.Fatal("no watch on Hyprland")
	}
	events <- "screencastv2>>1,window,Docs — Zen Browser"
	events <- "closewindow>>55abbec6f000"
	select {
	case <-closed:
		t.Fatal("ended for the other window")
	case <-time.After(200 * time.Millisecond):
	}
	events <- "closewindow>>55abbec6e620"
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("closing the shared window did not end the cast")
	}
}

func TestWatchHyprlandWindowStop(t *testing.T) {
	events := make(chan string)
	defer close(events)
	fakeHyprland(t, twoZenWindows(), events)
	before := runtime.NumGoroutine()
	closed, stop := watchHyprlandWindow(1901, 2076)
	stop()
	stop() // twice is harmless
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Errorf("%d goroutines after stop, %d before: the watcher did not exit", n, before)
	}
	select {
	case <-closed:
		t.Fatal("stopping the watch reported a closed window")
	case <-time.After(100 * time.Millisecond):
	}
}
