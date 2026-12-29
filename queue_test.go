package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestLookAhead(t *testing.T) {
	m := newMediaSession(nil, device{}, []queueSource{{Source: "/a.jpg"}, {Source: "/b.jpg"}, {Source: "/c.mp4"}, {Source: "/d.jpg"}, {Source: "/e.mp4"}}, 0, queueOptions{})
	order := func() (got []int) {
		for it := m.nextToPrepare(); it != nil; it = m.nextToPrepare() {
			got = append(got, slices.Index(m.items, it))
			it.status = "ready"
		}
		return got
	}
	// The current photo, the next photo, and a video two ahead is skipped.
	if got := order(); len(got) != 2 || got[0] != 0 || got[1] != 1 {
		t.Errorf("from 0: %v", got)
	}
	m.index = 3
	m.items[0].files = []string{"/nonexistent"}
	if got := order(); len(got) != 2 || got[0] != 3 || got[1] != 4 {
		t.Errorf("from 3: %v", got)
	}
	// Items more than two behind give their prepared copies back.
	m.prune()
	if m.items[0].status != "waiting" || m.items[1].status != "ready" && m.items[1].files != nil {
		t.Errorf("prune: %s %s", m.items[0].status, m.items[1].status)
	}
	// Looping wraps the look-ahead around the end.
	m.opts.Repeat, m.index = "show", 4
	m.items[0].status = "waiting"
	if got := order(); len(got) != 1 || got[0] != 0 {
		t.Errorf("loop from 4: %v", got)
	}
}

// A conversion that has begun only gives way to something that is needed sooner.
func TestWhenPreparingAnItemIsGivenUp(t *testing.T) {
	for name, c := range map[string]struct {
		index, preparing int // -1: an item that was removed
		waiting          []int
		want             bool
	}{
		"the current item":                           {0, 0, []int{1, 2, 3}, false},
		"the next one, with the current one shown":   {0, 1, []int{3}, false},
		"the next one, but the current one waits":    {0, 1, []int{0}, true},
		"further away, and nothing waits":            {0, 3, nil, false},
		"further away, and only others there wait":   {0, 3, []int{2, 4}, false},
		"further away, and the next one waits":       {0, 3, []int{1}, true},
		"one behind, and the current one waits":      {4, 3, []int{4}, true},
		"one that was removed, and nothing waits":    {0, -1, nil, true},
		"one that was removed, and another one does": {0, -1, []int{1}, true},
	} {
		m := newMediaSession(nil, device{}, asSources("/a.mp4", "/b.mp4", "/c.mp4", "/d.mp4", "/e.mp4"), c.index, queueOptions{})
		for i, it := range m.items {
			if it.status = "ready"; slices.Contains(c.waiting, i) {
				it.status = "waiting"
			}
		}
		it := newQueueItem(queueSource{Source: "/a.mp4"})
		if c.preparing >= 0 {
			it = m.items[c.preparing]
		}
		it.status = "preparing"
		if got := m.holdsUp(it); got != c.want {
			t.Errorf("%s: given up %v", name, got)
		}
	}
}

func TestEdit(t *testing.T) {
	srcs := func(names ...string) (s []queueSource) {
		for _, n := range names {
			s = append(s, queueSource{Source: "/" + n})
		}
		return s
	}
	m := newMediaSession(nil, device{}, srcs("a.jpg", "b.jpg", "c.mp4"), 1, queueOptions{})
	a, b, c := m.items[0], m.items[1], m.items[2]
	b.status, c.status = "ready", "ready"
	c.files = []string{"/nonexistent"}

	// Moving the current item keeps it playing and its prepared state.
	if m.edit(srcs("b.jpg", "a.jpg", "c.mp4"), 0) {
		t.Error("reorder: wants another item shown")
	}
	if m.items[0] != b || m.items[1] != a || m.items[2] != c || m.index != 0 || b.status != "ready" {
		t.Errorf("reorder: %v index %d", m.sources(), m.index)
	}

	// A dropped item gives its prepared copy back; a new one starts waiting.
	if m.edit(srcs("b.jpg", "d.jpg"), 0) {
		t.Error("drop: wants another item shown")
	}
	m.prune()
	if c.files != nil || c.status != "waiting" || m.items[1].status != "waiting" || m.indexOf(c) != -1 {
		t.Errorf("drop: c %s %v, d %s", c.status, c.files, m.items[1].status)
	}

	// Dropping the current item shows the one at index.
	if !m.edit(srcs("a.jpg", "d.jpg"), 1) || m.items[m.index].source != "/d.jpg" {
		t.Errorf("drop current: %v index %d", m.sources(), m.index)
	}

	// The current item, listed twice, stays the one at index.
	d := m.items[1]
	if m.edit(srcs("d.jpg", "a.jpg", "d.jpg"), 2) || m.items[2] != d || m.items[0] == d {
		t.Errorf("duplicate: index %d", m.index)
	}
}

func TestRepeat(t *testing.T) {
	srcs := []queueSource{{Source: "/a.mp3"}, {Source: "/b.mp3"}, {Source: "/c.mp3"}}
	m := newMediaSession(nil, device{}, srcs, 2, queueOptions{})
	if m.afterEnd() != -1 || m.stepTo(-1) != 1 {
		t.Error("off: the show ends after the last item")
	}

	// The show once: one more round, then it ends.
	m = newMediaSession(nil, device{}, srcs, 2, queueOptions{Repeat: "show", Times: 1})
	if m.afterEnd() != 0 || m.wraps() {
		t.Errorf("show once: first wrap, then no more")
	}
	if m.afterEnd() != -1 {
		t.Error("show once: second wrap")
	}

	// Until stopped, it keeps going round, also backwards.
	m = newMediaSession(nil, device{}, srcs, 0, queueOptions{Loop: true})
	if m.stepTo(-1) != 2 {
		t.Error("loop: wraps backwards")
	}
	m.index = 2
	if m.afterEnd() != 0 {
		t.Error("loop: wraps forwards")
	}

	// The item once plays one more time, then the show moves on.
	m = newMediaSession(nil, device{}, srcs, 1, queueOptions{Repeat: "item", Times: 1})
	if m.afterEnd() != 1 || m.afterEnd() != 2 {
		t.Error("item once")
	}
	// Until stopped it stays, unless it failed.
	m = newMediaSession(nil, device{}, srcs, 1, queueOptions{Repeat: "item"})
	if m.afterEnd() != 1 || m.afterEnd() != 1 {
		t.Error("item until stopped")
	}
	m.items[1].status = "failed"
	if m.afterEnd() != 2 {
		t.Error("a failed item isn't repeated")
	}
}

func TestAnItemAnEditShowsHasAllItsRepeats(t *testing.T) {
	m := newMediaSession(nil, device{}, asSources("/a.mp3", "/b.mp3"), 0, queueOptions{Repeat: "item", Times: 2})
	m.afterEnd() // a has played twice
	if m.edit(asSources("/a.mp3", "/c.mp3"), 0); m.itemLeft != 1 {
		t.Errorf("the item that goes on has %d repeats left, want 1", m.itemLeft)
	}
	if m.edit(asSources("/c.mp3"), 0); m.itemLeft != 2 {
		t.Errorf("the new one has %d, want 2", m.itemLeft)
	}
}

// fakeTV is a receiver that launches any app, plays whatever is loaded and
// records both.
type fakeTV struct {
	port int

	mu       sync.Mutex
	delay    time.Duration // how long a LAUNCH takes
	launches []string
	stops    []string // session ids of the apps told to stop
	silenced int      // how often the media was stopped, not the app
	loads    []string // file names of what was loaded
	starts   []float64
	held     []bool // whether each was to wait for PLAY
	fails    string // the file name that doesn't load
	tracks   int    // how often the subtitles were switched
	silent   bool   // doesn't say what becomes of a load
	deaf     string // the type of request it doesn't answer
	refuses  string // the type of request it refuses
	send     func(status map[string]any)
	answer   func() // the last load, when that is silent
}

// finish ends what was loaded last.
func (f *fakeTV) finish() {
	f.mu.Lock()
	send := f.send
	f.mu.Unlock()
	send(map[string]any{"playerState": "IDLE", "idleReason": "FINISHED"})
}

func (f *fakeTV) edited() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tracks
}

func (f *fakeTV) log() (launches, loads []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.launches), slices.Clone(f.loads)
}

func castFrame(src, ns string, v any) []byte {
	p, _ := json.Marshal(v)
	b := appendString(nil, 2, src)
	b = appendString(b, 3, senderID)
	b = appendString(b, 4, ns)
	b = appendString(b, 6, string(p))
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)
}

func newFakeTV(t *testing.T) *fakeTV {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &fakeTV{port: ln.Addr().(*net.TCPAddr).Port}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeTV) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	app, media, photo, state, at := "web-0", 0, false, "", 0.0
	for {
		var n uint32
		if binary.Read(r, binary.BigEndian, &n) != nil {
			return
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		m, _ := parseCastMessage(body)
		var req struct {
			Type      string
			RequestID int64   `json:"requestId"`
			AppID     string  `json:"appId"`
			SessionID string  `json:"sessionId"`
			Start     float64 `json:"currentTime"`
			Autoplay  bool
			Media     struct {
				ContentID string `json:"contentId"`
			}
		}
		json.Unmarshal(m.payload, &req)
		f.mu.Lock()
		deaf, refuses := f.deaf == req.Type && req.Type != "", f.refuses == req.Type && req.Type != ""
		f.mu.Unlock()
		if deaf {
			continue
		}
		if refuses {
			c.Write(castFrame(app, nsMedia, map[string]any{"type": "INVALID_PLAYER_STATE", "requestId": req.RequestID}))
			continue
		}
		switch req.Type {
		case "STOP":
			if m.ns == nsMedia {
				f.mu.Lock()
				f.silenced++
				f.mu.Unlock()
				c.Write(castFrame(app, nsMedia, map[string]any{"type": "MEDIA_STATUS", "requestId": req.RequestID, "status": []any{map[string]any{
					"mediaSessionId": media, "playerState": "IDLE", "idleReason": "CANCELLED"}}}))
				continue
			}
			f.mu.Lock()
			f.stops = append(f.stops, req.SessionID)
			f.mu.Unlock()
		case "LAUNCH":
			f.mu.Lock()
			delay := f.delay
			f.launches = append(f.launches, req.AppID)
			id := strconv.Itoa(len(f.launches))
			f.mu.Unlock()
			app = "web-" + id
			time.Sleep(delay)
			c.Write(castFrame(platformID, nsReceiver, map[string]any{"type": "RECEIVER_STATUS", "status": map[string]any{
				"applications": []any{map[string]any{"appId": req.AppID, "transportId": app, "sessionId": "s" + id}}}}))
		case "EDIT_TRACKS_INFO":
			f.mu.Lock()
			f.tracks++
			f.mu.Unlock()
		case "getMdxSessionStatus":
			c.Write(castFrame(app, nsYouTube, map[string]any{"type": "mdxSessionStatus", "data": map[string]any{"screenId": "screen"}}))
		case "LOAD", "PAUSE", "PLAY", "SEEK":
			if photo && (req.Type == "PAUSE" || req.Type == "PLAY") {
				continue
			}
			if req.Type != "SEEK" {
				state = "PLAYING"
			}
			if req.Type == "LOAD" {
				media++
				photo = strings.HasSuffix(req.Media.ContentID, ".jpg")
				name, media := req.Media.ContentID[strings.LastIndex(req.Media.ContentID, "/")+1:], media
				at = req.Start
				if !req.Autoplay {
					state = "PAUSED"
				}
				f.mu.Lock()
				f.held = append(f.held, !req.Autoplay)
				f.loads, f.starts = append(f.loads, name), append(f.starts, req.Start)
				f.send = func(status map[string]any) {
					status["mediaSessionId"] = media
					c.Write(castFrame(app, nsMedia, map[string]any{"type": "MEDIA_STATUS", "requestId": 0, "status": []any{status}}))
				}
				f.answer = func() {
					c.Write(castFrame(app, nsMedia, map[string]any{"type": "MEDIA_STATUS", "requestId": req.RequestID, "status": []any{map[string]any{
						"mediaSessionId": media, "playerState": "PLAYING"}}}))
				}
				fails, silent := f.fails == name, f.silent
				f.mu.Unlock()
				if silent {
					continue
				}
				if fails {
					c.Write(castFrame(app, nsMedia, map[string]any{"type": "LOAD_FAILED", "requestId": req.RequestID}))
					continue
				}
			}
			if req.Type == "PAUSE" {
				state = "PAUSED"
			}
			var seek struct{ CurrentTime float64 }
			if req.Type == "SEEK" && json.Unmarshal(m.payload, &seek) == nil {
				at = seek.CurrentTime
			}
			c.Write(castFrame(app, nsMedia, map[string]any{"type": "MEDIA_STATUS", "requestId": req.RequestID, "status": []any{map[string]any{
				"mediaSessionId": media, "playerState": state, "currentTime": at, "media": map[string]any{"duration": 100}}}}))
		}
	}
}

// testCast is a media session playing on a fakeTV.
type testCast struct {
	*mediaSession
	tv     *fakeTV
	events *testEvents
	ended  chan struct{}
	code   string // why run ended, once ended is closed
}

type testEvents struct {
	mu sync.Mutex
	b  strings.Builder
}

func (e *testEvents) Write(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.b.Write(p)
}

func (e *testEvents) errors() (codes []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, line := range strings.Split(e.b.String(), "\n") {
		var ev struct{ Event, Code string }
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Event == "error" {
			codes = append(codes, ev.Code)
		}
	}
	return codes
}

// isolate keeps a test away from the user's cache and session bus.
func isolate(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent")
}

func startCast(t *testing.T, opts queueOptions, index int, sources ...string) *testCast {
	t.Helper()
	return startCastOn(t, newFakeTV(t), opts, index, sources...)
}

func startCastOn(t *testing.T, tv *fakeTV, opts queueOptions, index int, sources ...string) *testCast {
	t.Helper()
	h := newHelper()
	events := &testEvents{}
	h.clients[newClient(events, nil)] = true
	m := newMediaSession(h, device{ID: "tv", Host: "127.0.0.1", Port: tv.port, Protocols: []string{"chromecast"}}, asSources(sources...), index, opts)
	h.sess = m
	c := &testCast{mediaSession: m, tv: tv, events: events, ended: make(chan struct{})}
	go func() {
		defer close(c.ended)
		c.code, _ = m.run()
	}()
	t.Cleanup(func() {
		m.Stop()
		m.Wait(5 * time.Second)
	})
	return c
}

func asSources(sources ...string) (s []queueSource) {
	for _, src := range sources {
		s = append(s, queueSource{Source: src})
	}
	return s
}

func (c *testCast) edit(index int, sources ...string) {
	c.control(command{Cmd: "edit", sources: asSources(sources...), Index: index})
}

// wait polls until ok, or fails the test with what the TV got.
func (c *testCast) wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			launches, loads := c.tv.log()
			t.Fatalf("no %s: launched %v, loaded %v, state %v", what, launches, loads, c.status())
		}
	}
}

func (c *testCast) waitLoads(t *testing.T, n int) []string {
	t.Helper()
	c.wait(t, strconv.Itoa(n)+" loads", func() bool { _, l := c.tv.log(); return len(l) >= n })
	_, loads := c.tv.log()
	return loads
}

func (c *testCast) playing(t *testing.T) {
	t.Helper()
	c.wait(t, "playback", func() bool { return c.status()["playerState"] == "PLAYING" })
}

func mediaFile(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("not really media"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeLounge answers the youtube.com calls that start a video.
type fakeLounge struct{ videos chan string }

func (f fakeLounge) RoundTrip(r *http.Request) (*http.Response, error) {
	if id := r.FormValue("req0_videoId"); id != "" {
		f.videos <- id
	}
	body := `[[0,["c","SID","",8]],[1,["S","GSESSION"]]]`
	if strings.HasSuffix(r.URL.Path, "get_lounge_token_batch") {
		body = `{"screens":[{"loungeToken":"token"}]}`
	}
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

// stubYouTube returns the videos handed to the YouTube app.
func stubYouTube(t *testing.T) <-chan string {
	old, videos := http.DefaultClient.Transport, make(chan string, 8)
	http.DefaultClient.Transport = fakeLounge{videos}
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	return videos
}

const (
	linkA   = "http://127.0.0.1:1/a.mp4"
	linkB   = "http://127.0.0.1:1/b.mp4"
	youtube = "https://youtu.be/dQw4w9WgXcQ"
)

func TestEditAddsFilesToALinkQueue(t *testing.T) {
	isolate(t)
	file := mediaFile(t, "x.mp4")
	for _, edit := range [][]string{{file}, {linkA, file}} {
		c := startCast(t, queueOptions{}, 0, linkA)
		c.playing(t)
		c.edit(len(edit)-1, edit...)
		c.waitLoads(t, 2)
		if st := c.status()["queue"].([]map[string]any)[len(edit)-1]["status"]; st != "ready" {
			t.Errorf("%v: added file is %v", edit, st)
		}
	}
}

func TestEditMovesBetweenYouTubeAndTheMediaApp(t *testing.T) {
	isolate(t)
	videos := stubYouTube(t)
	played := func(want string) {
		t.Helper()
		select {
		case id := <-videos:
			if id != want {
				t.Errorf("YouTube got %s, want %s", id, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("YouTube got no video")
		}
	}
	file := mediaFile(t, "x.mp4")

	c := startCast(t, queueOptions{}, 0, youtube)
	played("dQw4w9WgXcQ")
	c.edit(1, youtube, file)
	c.waitLoads(t, 1)
	c.playing(t)
	if l, _ := c.tv.log(); !slices.Equal(l, []string{youtubeAppID, defaultMediaAppID}) {
		t.Errorf("launched %v", l)
	}
	if q := c.status()["queue"].([]map[string]any); q[0]["error"] != "youtubeInQueue" || q[1]["status"] != "ready" {
		t.Errorf("queue %v", q)
	}

	// Alone again, the link goes back to the YouTube app.
	c.edit(0, youtube)
	c.wait(t, "YouTube app again", func() bool { l, _ := c.tv.log(); return len(l) == 3 })
	played("dQw4w9WgXcQ")
	// Another link replaces it in the same app.
	c.edit(0, "https://youtu.be/aaaaaaaaaaa")
	played("aaaaaaaaaaa")
	if l, loads := c.tv.log(); len(l) != 3 || len(loads) != 1 {
		t.Errorf("launched %v, loaded %v", l, loads)
	}
	select {
	case <-c.ended:
		t.Fatal("the cast ended:", c.code)
	default:
	}
}

func TestEditKeepsTheQueueWhenThePortIsTaken(t *testing.T) {
	isolate(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c := startCast(t, queueOptions{Port: ln.Addr().(*net.TCPAddr).Port}, 0, linkA)
	c.playing(t)
	c.edit(0, mediaFile(t, "x.mp4"))
	c.wait(t, "portInUse", func() bool { return slices.Equal(c.events.errors(), []string{"portInUse"}) })
	if q := c.status()["queue"].([]map[string]any); len(q) != 1 || q[0]["source"] != linkA {
		t.Errorf("queue %v", q)
	}
}

func TestEditKeepsThePlayingYouTubeVideo(t *testing.T) {
	isolate(t)
	videos := stubYouTube(t)
	file := mediaFile(t, "x.mp4")
	const other = "https://youtu.be/aaaaaaaaaaa"
	next, jump := command{Cmd: "next"}, command{Cmd: "jump", Index: 1}
	for name, q := range map[string]struct {
		edit    []string
		then    command
		toMedia bool // the command leaves the video for the file
	}{
		"file added, next":        {[]string{youtube, file}, next, true},
		"file added, jump":        {[]string{youtube, file}, jump, true},
		"link added, next":        {[]string{youtube, other}, next, false},
		"link added, jump":        {[]string{youtube, other}, jump, false},
		"next passes over a link": {[]string{youtube, other, file}, next, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCast(t, queueOptions{}, 0, youtube)
			<-videos
			c.edit(0, q.edit...)
			c.wait(t, "new queue", func() bool {
				st := c.status()["queue"].([]map[string]any)
				return len(st) == len(q.edit) && (!q.toMedia || len(st) > 2 || st[1]["status"] == "ready")
			})
			time.Sleep(100 * time.Millisecond)
			l, loads := c.tv.log()
			if len(l) != 1 || len(loads) != 0 || len(videos) != 0 || c.events.errors() != nil {
				t.Fatalf("the video was disturbed: launched %v, loaded %v, errors %v", l, loads, c.events.errors())
			}
			if v := c.status()["queue"].([]map[string]any)[0]; v["status"] != "ready" {
				t.Errorf("playing video: %v", v)
			}

			c.control(q.then)
			if !q.toMedia {
				c.wait(t, "youtubeInQueue", func() bool { return slices.Equal(c.events.errors(), []string{"youtubeInQueue"}) })
				if l, loads := c.tv.log(); len(l) != 1 || len(loads) != 0 || c.status()["index"] != 0 {
					t.Errorf("left the video: launched %v, loaded %v", l, loads)
				}
				return
			}
			c.waitLoads(t, 1)
			if l, _ := c.tv.log(); !slices.Equal(l, []string{youtubeAppID, defaultMediaAppID}) {
				t.Errorf("launched %v", l)
			}
			st := c.status()
			if st["index"] != len(q.edit)-1 || st["queue"].([]map[string]any)[0]["error"] != "youtubeInQueue" {
				t.Errorf("index %v, queue %v", st["index"], st["queue"])
			}
		})
	}
}

func TestStopWhileAnAppStarts(t *testing.T) {
	isolate(t)
	stubYouTube(t)
	slow := func(tv *fakeTV) {
		tv.mu.Lock()
		tv.delay = 300 * time.Millisecond
		tv.mu.Unlock()
	}
	// stop ends the cast while the TV is still starting its nth app.
	stop := func(t *testing.T, c *testCast, n int) {
		c.wait(t, "launch", func() bool { l, _ := c.tv.log(); return len(l) == n })
		c.Stop()
		want := []string{"s" + strconv.Itoa(n)}
		c.wait(t, "STOP of "+want[0], func() bool {
			c.tv.mu.Lock()
			defer c.tv.mu.Unlock()
			return slices.Equal(c.tv.stops, want)
		})
	}
	t.Run("cast start", func(t *testing.T) {
		tv := newFakeTV(t)
		slow(tv)
		stop(t, startCastOn(t, tv, queueOptions{}, 0, linkA), 1)
	})
	t.Run("app switch", func(t *testing.T) {
		c := startCast(t, queueOptions{}, 0, linkA)
		c.playing(t)
		slow(c.tv)
		c.edit(0, youtube)
		stop(t, c, 2)
	})
}

func TestPhotoShowOfLinksAdvances(t *testing.T) {
	isolate(t)
	// The server is never asked: the extension names the type.
	c := startCast(t, queueOptions{Interval: 1}, 0, "http://127.0.0.1:1/a.jpg", "http://127.0.0.1:1/b.jpg")
	if loads := c.waitLoads(t, 2); !slices.Equal(loads[:2], []string{"a.jpg", "b.jpg"}) {
		t.Errorf("loaded %v", loads)
	}
}

func TestNextAfterAPauseReportsPlaying(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 0, linkA, linkB)
	c.playing(t)
	c.control(command{Cmd: "pause"})
	c.control(command{Cmd: "next"})
	c.waitLoads(t, 2)
	c.playing(t)
	if c.status()["paused"] != false {
		t.Error("the next video plays, but the cast says paused")
	}
}

func TestPausedPhotoShowStaysPausedOnNext(t *testing.T) {
	isolate(t)
	for _, ext := range []string{".jpg", ".png"} {
		c := startCast(t, queueOptions{Interval: 30}, 0, "http://127.0.0.1:1/a"+ext, "http://127.0.0.1:1/b"+ext)
		c.playing(t)
		c.control(command{Cmd: "pause"})
		c.control(command{Cmd: "next"})
		c.waitLoads(t, 2)
		if c.status()["paused"] != true {
			t.Error(ext, "next resumed the show")
		}
	}
}

func TestYouTubeAfterAPauseReportsPlaying(t *testing.T) {
	isolate(t)
	videos := stubYouTube(t)
	c := startCast(t, queueOptions{}, 0, linkA)
	c.playing(t)
	c.control(command{Cmd: "pause"})
	c.edit(0, youtube)
	<-videos
	if c.status()["paused"] != false {
		t.Error("the video plays, but the cast says paused")
	}
}

func TestQueueWithNothingPlayableEnds(t *testing.T) {
	isolate(t)
	missing := []string{"/nonexistent/a.mp4", "/nonexistent/b.mp4", "/nonexistent/c.mp4"}
	for name, q := range map[string]struct {
		opts  queueOptions
		index int
	}{
		"from the first": {},
		"from the last":  {index: 2},
		"looping":        {opts: queueOptions{Loop: true}, index: 1},
	} {
		t.Run(name, func(t *testing.T) {
			c := startCast(t, q.opts, q.index, missing...)
			select {
			case <-c.ended:
			case <-time.After(15 * time.Second):
				t.Fatal("still casting:", c.status()["phase"])
			}
			if c.code != "unsupportedFile" {
				t.Errorf("ended with %q", c.code)
			}
		})
	}
}

func TestQueueGoesOnPastAFailedItem(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 0, "/nonexistent/a.mp4", linkA)
	if loads := c.waitLoads(t, 1); loads[0] != "a.mp4" {
		t.Errorf("loaded %v", loads)
	}
}

func TestStartingOnAFailedLastItemTriesTheOthers(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 1, linkA, "/nonexistent/b.mp4")
	if loads := c.waitLoads(t, 1); loads[0] != "a.mp4" {
		t.Errorf("loaded %v", loads)
	}
}

func TestFailedLastItemIsNotConvertingForever(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 0, linkA)
	c.playing(t)
	c.edit(1, linkA, "/nonexistent/b.mp4")
	c.wait(t, "the error", func() bool { return len(c.events.errors()) > 0 })
	c.wait(t, "phase casting", func() bool { return c.status()["phase"] == "casting" })
}

// Needs -race: a song's tags arrive while clients are being told the state.
func TestStateWhileASongIsPrepared(t *testing.T) {
	isolate(t)
	c := startCast(t, queueOptions{}, 0, mediaFile(t, "a.mp3"), linkA)
	c.wait(t, "playback", func() bool { c.sources(); return c.status()["playerState"] == "PLAYING" })
}

func TestEditStartsTheSlideshowTimer(t *testing.T) {
	isolate(t)
	const a, b, d = "http://127.0.0.1:1/a.jpg", "http://127.0.0.1:1/b.jpg", "http://127.0.0.1:1/d.jpg"
	t.Run("one photo becomes two", func(t *testing.T) {
		c := startCast(t, queueOptions{Interval: 1}, 0, a)
		c.playing(t)
		c.edit(0, a, b)
		c.waitLoads(t, 2)
	})
	t.Run("photos added after the show ran out", func(t *testing.T) {
		c := startCast(t, queueOptions{Interval: 1}, 0, a, b)
		c.waitLoads(t, 2)
		time.Sleep(1500 * time.Millisecond)
		c.edit(1, a, b, d)
		if loads := c.waitLoads(t, 3); loads[2] != "d.jpg" {
			t.Errorf("loaded %v", loads)
		}
	})
	t.Run("a repeating show shrinks to one photo and grows again", func(t *testing.T) {
		c := startCast(t, queueOptions{Interval: 1, Repeat: "show"}, 0, a, b)
		c.waitLoads(t, 1)
		c.edit(0, a)
		time.Sleep(1500 * time.Millisecond) // the timer runs out with nothing to go on to
		_, before := c.tv.log()
		c.edit(0, a, b)
		if loads := c.waitLoads(t, len(before)+1); loads[len(before)] != "b.jpg" {
			t.Errorf("loaded %v", loads)
		}
	})
	t.Run("a running timer is left alone", func(t *testing.T) {
		c := startCast(t, queueOptions{Interval: 2}, 0, a, b)
		c.waitLoads(t, 1)
		time.Sleep(1200 * time.Millisecond)
		c.edit(0, a, b, d)
		edited := time.Now()
		c.waitLoads(t, 2)
		if waited := time.Since(edited); waited > 1500*time.Millisecond {
			t.Errorf("next photo %v after the edit: the timer started over", waited)
		}
	})
}

// The title is shown, logged and sent to the device, so it must not hold a
// login, a token or a signature.
func TestTitlesOfLinks(t *testing.T) {
	for link, want := range map[string]string{
		"https://h.example/music/Song%20One.mp3?token=SECRET":         "Song One.mp3",
		"https://h.example:4533/film.MKV#SECRET":                      "film.MKV",
		"https://user:SECRET@h.example:4533/":                         "h.example",
		"https://h.example/rest/stream/eyJhbGciSECRET":                "h.example",
		"https://h.example/a;token=SECRET.mp3":                        "h.example",
		"https://h.example/song.mp3%3Ftoken=SECRET.mp3":               "h.example",
		"https://h.example/a%26k=SECRET.mp3":                          "h.example",
		"https://h.example/a%0A%1b%5B2Jb%E2%80%AE.mp3":                "a [2Jb.mp3",
		"https://h.example/Simon%20%26%20Garfunkel%20-%20Cecilia.mp3": "Simon & Garfunkel - Cecilia.mp3",
		"https://h.example/What%3F.mp3":                               "What?.mp3",
		"https://h.example/E=mc2;%20live.mp3":                         "E=mc2; live.mp3",
		"https://h.example/..mp3":                                     "..mp3",
		"https://h.example/v1.SECRET":                                 "h.example",
		"https://h.example/Song 100%.mp3?token=SECRET":                "Link",
		"https:///stream?token=SECRET":                                "Link",
		"http://user:SECRET#1@h.example/x.mp3":                        "Link",
		"http://user:1234#SECRET@h.example/x.mp3":                     "user",
	} {
		if got := newQueueItem(queueSource{Source: link}).title; got != want {
			t.Errorf("%s is called %q, want %q", link, got, want)
		}
	}
	for source, want := range map[string]string{"/music/100%.mp3": "100%.mp3", "/a/http:/b?c.mp3": "b?c.mp3"} {
		if got := newQueueItem(queueSource{Source: source}).title; got != want {
			t.Errorf("%s is called %q, want %q", source, got, want)
		}
	}
}

func TestStopWhileConnecting(t *testing.T) {
	isolate(t)
	tv := newFakeTV(t)
	// The way to the TV that passes nothing on yet.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	connecting, goOn := make(chan struct{}), make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		close(connecting)
		<-goOn
		on, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(tv.port))
		if err != nil {
			return
		}
		defer on.Close()
		go io.Copy(on, c)
		io.Copy(c, on)
	}()
	c := startCastOn(t, &fakeTV{port: ln.Addr().(*net.TCPAddr).Port}, queueOptions{}, 0, linkA)
	<-connecting
	c.Stop()
	close(goOn)
	<-c.ended
	if launches, _ := tv.log(); len(launches) > 0 {
		t.Errorf("launched %v after the stop", launches)
	}
}

// stuckFile makes a file that can't be opened until release, as on a disk that
// doesn't answer.
func stuckFile(t *testing.T, name string) (file string, release func()) {
	t.Helper()
	file = filepath.Join(t.TempDir(), name)
	if err := syscall.Mkfifo(file, 0o600); err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() {
		waiting, err := os.OpenFile(file, os.O_RDWR, 0)
		if err != nil {
			t.Error(err)
			return
		}
		os.Remove(file)
		os.WriteFile(file, []byte("not really media"), 0o600)
		waiting.Close()
	})
	t.Cleanup(release)
	return file, release
}

func TestStopDoesntWaitForTheDiskOfTheNextItem(t *testing.T) {
	stop := func(t *testing.T, m *mediaSession, release func(), stopped func() bool) {
		t.Helper()
		done, err := newCacheFile("song.mp3")
		if err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		m.items[1].files = append(m.items[1].files, done)
		m.mu.Unlock()
		port := m.server().ln.Addr().String()
		m.Stop()
		eventually(t, "the device is stopped", stopped)
		eventually(t, "its port is free", func() bool {
			ln, err := net.Listen("tcp", port)
			if err == nil {
				ln.Close()
			}
			return err == nil
		})
		select {
		case <-m.done:
			t.Error("it is over while a file is still being prepared")
		default:
		}
		if _, err := os.Stat(done); err != nil {
			t.Errorf("removed while it can still be written: %v", err)
		}
		release()
		m.Wait(30 * time.Second)
		if _, err := os.Stat(done); err == nil {
			t.Error("a temporary file is left")
		}
	}
	t.Run("Chromecast", func(t *testing.T) {
		isolate(t)
		next, release := stuckFile(t, "b.mp3")
		c := startCast(t, queueOptions{}, 0, mediaFile(t, "a.mp3"), next)
		c.playing(t)
		c.wait(t, "next item", func() bool { return c.status()["queue"].([]map[string]any)[1]["status"] == "preparing" })
		stop(t, c.mediaSession, release, func() bool { c.tv.mu.Lock(); defer c.tv.mu.Unlock(); return len(c.tv.stops) == 1 })
	})
	t.Run("DLNA", func(t *testing.T) {
		next, release := stuckFile(t, "b.mp3")
		f := newFakeRenderer(t, "Study", false)
		c := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), queueSource{Source: next})
		c.playing(t, 0)
		c.wait(t, "next item", func(st map[string]any) bool { return st["queue"].([]map[string]any)[1]["status"] == "preparing" })
		before := count(f.did(), "Stop")
		stop(t, c.mediaSession, release, func() bool { return count(f.did(), "Stop") > before })
	})
}

func TestWhatComesAfterACastWithAStuckDisk(t *testing.T) {
	play := func(t *testing.T) (h *helper, c *client, events *testEvents, tv, tv2 *fakeTV, release func()) {
		isolate(t)
		tv, tv2 = newFakeTV(t), newFakeTV(t)
		dev := func(id string, tv *fakeTV) device {
			return device{ID: id, Host: "127.0.0.1", Port: tv.port, Protocols: []string{"chromecast"}}
		}
		next, release := stuckFile(t, "b.mp3")
		h, c, events = castClient(t, dev("tv", tv), dev("tv2", tv2))
		h.handle(command{Cmd: "queue", Device: "tv", Items: []commandItem{{URL: linkA}, {Path: next}}, Port: 47833}, c)
		events.has(t, `"status":"preparing"`)
		events.has(t, `"playerState":"PLAYING"`)
		return h, c, events, tv, tv2, release
	}
	// It would lose the queue, if it gave up on the cast before.
	t.Run("a move works", func(t *testing.T) {
		h, c, events, _, tv2, release := play(t)
		h.handle(command{Cmd: "move", Device: "tv2"}, c)
		eventually(t, "it goes on", func() bool { _, loads := tv2.log(); return slices.Equal(loads, []string{"a.mp4"}) })
		if codes := events.errors(); len(codes) > 0 {
			t.Errorf("errors %v", codes)
		}
		release()
	})
	t.Run("quitting removes the files", func(t *testing.T) {
		h, c, _, tv, _, release := play(t)
		first := h.current().(*mediaSession)
		h.handle(command{Cmd: "stop"}, c)
		eventually(t, "the TV is free", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.running == nil })
		if tv.mu.Lock(); len(tv.stops) != 1 {
			t.Errorf("closed the apps %v", tv.stops)
		}
		tv.mu.Unlock()
		quit := make(chan struct{})
		go func() { h.shutdown(); close(quit) }()
		if early(func() bool {
			select {
			case <-quit:
				return true
			default:
				return false
			}
		}) {
			t.Error("quit before the files could be removed")
		}
		release()
		<-quit
		select {
		case <-first.done:
		default:
			t.Error("quit without removing them")
		}
	})
}
