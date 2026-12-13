package main

import (
	"bufio"
	"encoding/json"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// On Hyprland, closing a shared window leaves xdg-desktop-portal-hyprland's
// session and PipeWire stream open with no more frames, which looks like a
// window whose content doesn't change, so the cast would freeze on its last
// frame. Hyprland's event socket reports closed windows by address, but the
// portal doesn't say which window was picked. Hyprland does announce a window
// share by title (screencastv2>>1,window,TITLE) once its first frame is
// copied, so the window list matched against that title and the stream's size
// gives the address. Off Hyprland, or when nothing matches, the watch does
// nothing.

type hyprWindow struct {
	Address string `json:"address"`
	Title   string `json:"title"`
	Size    [2]int `json:"size"` // logical pixels
	Monitor int    `json:"monitor"`
}

// windowTracker finds the shared window from Hyprland's events and reports
// when it closes.
type windowTracker struct {
	w, h int // stream size in pixels, 0 when the portal omitted it
	list func() ([]hyprWindow, map[int]float64, error)
	// Addresses without "0x" of the windows that may be the shared one. More
	// than one when windows share title and size. The cast then ends when the
	// last of them closes, so it never ends while the shared window is open.
	candidates map[string]bool
	title      string // last announced title, once candidates are known
}

// hyprShareWindow is how screencastv2 names a window share.
const hyprShareWindow = "window"

// event handles one line from the event socket and reports whether the shared
// window has closed.
func (t *windowTracker) event(line string) bool {
	name, data, _ := strings.Cut(line, ">>")
	switch name {
	case "screencastv2":
		f := strings.SplitN(data, ",", 3)
		// Hyprland repeats the announcement about twice a second.
		if len(f) == 3 && f[0] == "1" && f[1] == hyprShareWindow && (t.candidates == nil || f[2] != t.title) {
			t.announced(f[2])
		}
	case "closewindow":
		if t.candidates[data] {
			debugf("a shared window candidate closed: %s", data)
			delete(t.candidates, data)
			return len(t.candidates) == 0
		}
	}
	return false
}

// announced narrows the candidates to the windows titled title. The first
// announcement also checks the size, which tells this cast from a share by
// another app. Hyprland takes the title when it first shares a window and only
// refreshes it on a resize, so a window shared before may be announced under
// an old title: the first announcement then takes every window of the
// stream's size. Later announcements come after resizes, when the size isn't
// known here.
func (t *windowTracker) announced(title string) {
	windows, scales, err := t.list()
	if err != nil {
		debugf("listing Hyprland windows: %v", err)
		return
	}
	titled, sized := map[string]bool{}, map[string]bool{}
	for _, w := range windows {
		addr := strings.TrimPrefix(w.Address, "0x")
		if t.candidates != nil {
			if t.candidates[addr] && s2Title(w.Title) == title {
				titled[addr] = true
			}
			continue
		}
		scale, known := scales[w.Monitor]
		fits := known && t.w > 0 && scaledSizeMatches(w.Size[0], scale, t.w) && scaledSizeMatches(w.Size[1], scale, t.h)
		if fits {
			sized[addr] = true
		}
		if s2Title(w.Title) == title && (fits || !known || t.w == 0) {
			titled[addr] = true
		}
	}
	found := titled
	if len(found) == 0 && t.candidates == nil {
		found = sized
	}
	if len(found) == 0 {
		debugf("no Hyprland window matches the shared one at %dx%d (scales %v) among %d windows", t.w, t.h, scales, len(windows))
		return
	}
	t.candidates, t.title = found, title
	debugf("shared Hyprland window %q: %v", title, found)
}

// s2Title is a title the way the event socket sends it: newlines as spaces,
// cut where the event data reaches 1024 bytes after the "1,window," prefix.
func s2Title(title string) string {
	title = strings.ReplaceAll(title, "\n", " ")
	if n := 1024 - len("1,"+hyprShareWindow+","); len(title) > n {
		title = title[:n]
	}
	return title
}

// scaledSizeMatches compares a logical size from the window list with the
// stream size, which Hyprland rounds from the unrounded logical size.
func scaledSizeMatches(logical int, scale float64, pixels int) bool {
	return math.Abs(float64(logical)*scale-float64(pixels)) <= math.Ceil(scale)+1
}

func hyprlandDir() string {
	sig, rt := os.Getenv("HYPRLAND_INSTANCE_SIGNATURE"), os.Getenv("XDG_RUNTIME_DIR")
	if sig == "" || rt == "" {
		return ""
	}
	return filepath.Join(rt, "hypr", sig)
}

// watchHyprlandWindow returns a channel that is closed when the shared window
// of a w x h stream closes, and a func that ends the watch. The channel is nil
// when not running on Hyprland.
func watchHyprlandWindow(w, h int) (<-chan struct{}, func()) {
	dir := hyprlandDir()
	if dir == "" {
		debugf("not on Hyprland, not watching the shared window")
		return nil, func() {}
	}
	conn, err := net.Dial("unix", filepath.Join(dir, ".socket2.sock"))
	if err != nil {
		debugf("Hyprland event socket: %v", err)
		return nil, func() {}
	}
	debugf("watching Hyprland for the shared %dx%d window to close", w, h)
	closed := make(chan struct{})
	t := &windowTracker{w: w, h: h, list: func() ([]hyprWindow, map[int]float64, error) { return hyprlandWindows(dir) }}
	go func() {
		sc := bufio.NewScanner(conn)
		for sc.Scan() { // ends when stop closes the connection
			if t.event(sc.Text()) {
				debugf("the shared window was closed")
				close(closed)
				return
			}
		}
		debugf("Hyprland event socket ended: %v", sc.Err())
	}()
	var once sync.Once
	return closed, func() { once.Do(func() { conn.Close() }) }
}

func hyprlandWindows(dir string) ([]hyprWindow, map[int]float64, error) {
	var windows []hyprWindow
	if err := hyprlandRequest(dir, "j/clients", &windows); err != nil {
		return nil, nil, err
	}
	var monitors []struct {
		ID    int     `json:"id"`
		Scale float64 `json:"scale"`
	}
	if err := hyprlandRequest(dir, "j/monitors", &monitors); err != nil {
		return nil, nil, err
	}
	scales := map[int]float64{}
	for _, m := range monitors {
		scales[m.ID] = m.Scale
	}
	return windows, scales, nil
}

// hyprlandRequest sends one hyprctl request and decodes the JSON reply.
func hyprlandRequest(dir, req string, v any) error {
	c, err := net.DialTimeout("unix", filepath.Join(dir, ".socket.sock"), 2*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, req); err != nil {
		return err
	}
	return json.NewDecoder(io.LimitReader(c, 16<<20)).Decode(v)
}
