package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// rendererCast is a queue playing on a fake.
type rendererCast struct {
	*mediaSession
	f      *fakeRenderer
	events *testEvents
	ended  chan struct{}
	code   string
	err    error
}

func castTo(t *testing.T, f *fakeRenderer, opts queueOptions, index int, items ...queueSource) *rendererCast {
	t.Helper()
	isolate(t)
	h := newHelper()
	c := &rendererCast{f: f, events: &testEvents{}, ended: make(chan struct{})}
	h.clients[newClient(c.events, nil)] = true
	c.mediaSession = newMediaSession(h, f.device(), items, index, opts)
	h.sess = c.mediaSession
	go func() {
		defer close(c.ended)
		c.code, c.err = c.run()
	}()
	t.Cleanup(func() {
		c.Stop()
		c.Wait(5 * time.Second)
	})
	return c
}

func (c *rendererCast) wait(t *testing.T, what string, ok func(st map[string]any) bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(c.status()); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %s: the device did %v, state %v, errors %v", what, c.f.did(), c.status(), c.events.errors())
		}
	}
}

func (c *rendererCast) playing(t *testing.T, index int) {
	t.Helper()
	c.wait(t, fmt.Sprintf("item %d playing", index), func(st map[string]any) bool {
		return st["index"] == index && st["playerState"] == "PLAYING" && st["phase"] == "casting"
	})
}

func (c *rendererCast) waitEnd(t *testing.T) (code string) {
	t.Helper()
	select {
	case <-c.ended:
		return c.code
	case <-time.After(30 * time.Second):
		t.Fatalf("the session didn't end: %v, device did %v", c.status(), c.f.did())
		return ""
	}
}

// at waits until the cast knows of a position of the song.
func (c *rendererCast) at(t *testing.T, want float64) {
	t.Helper()
	c.wait(t, fmt.Sprintf("position %.0f", want), func(map[string]any) bool {
		at := c.position()
		return math.Abs(at-want) < 1
	})
}

// finish plays the current song to its end.
func (c *rendererCast) finish(t *testing.T) {
	t.Helper()
	var end float64
	c.f.set(func() { c.f.pos = c.f.duration - 1; end = c.f.pos })
	c.at(t, end)
	c.f.goOn()
}

// polled waits until the device was asked so many more times.
func (c *rendererCast) polled(t *testing.T, times int) {
	t.Helper()
	asked := func() (n int) { c.f.set(func() { n = c.f.questions["GetTransportInfo"] }); return n }
	was := asked()
	c.wait(t, "polls", func(map[string]any) bool { return asked() >= was+times })
}

func count(calls []string, action string) (n int) {
	for _, c := range calls {
		if name, _, _ := strings.Cut(c, " "); name == action {
			n++
		}
	}
	return n
}

func song(t *testing.T, name string) queueSource {
	t.Helper()
	file := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(file, []byte("sound of "+name), 0o600); err != nil {
		t.Fatal(err)
	}
	return queueSource{Source: file, Title: "Song " + name, Artist: "A & B"}
}

func TestQueueOnARenderer(t *testing.T) {
	for name, c := range map[string]struct {
		sonos   bool
		refuses string
		noURI   bool
		gapless bool
	}{
		"which takes the next song ahead": {gapless: true},
		"a Sonos speaker":                 {sonos: true, gapless: true},
		"which can't take a next song":    {refuses: "SetNextAVTransportURI"},
		"which doesn't say what it plays": {noURI: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", c.sonos)
			f.refuses[c.refuses], f.hideURI = "401", c.noURI
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.flac"))
			cast.playing(t, 0)
			f.set(func() {
				if !strings.Contains(f.meta, "<dc:title>Song a.mp3</dc:title>") || !strings.Contains(f.meta, "<upnp:artist>A &amp; B</upnp:artist>") ||
					!strings.Contains(f.meta, "http-get:*:audio/mpeg:DLNA.ORG_OP=01") {
					t.Errorf("described as %s", f.meta)
				}
			})
			if c.gapless {
				cast.wait(t, "next song", func(map[string]any) bool { return count(f.did(), "SetNextAVTransportURI") > 0 })
			}
			cast.finish(t)
			cast.playing(t, 1)
			want := map[bool]int{true: 1, false: 2}[c.gapless]
			if got := count(f.did(), "SetAVTransportURI"); got != want {
				t.Errorf("loaded %d songs by hand, want %d: %v", got, want, f.did())
			}
			// The device has its own name for FLAC.
			cast.wait(t, "fetch", func(map[string]any) bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.fetched) == 2 })
			f.set(func() {
				if got := f.fetched[1]; got.contentType != "audio/x-flac" || got.body != "sound of b.flac" || got.features != dlnaFeatures {
					t.Errorf("fetched %+v", got)
				}
			})
			cast.finish(t)
			cast.wait(t, "end of the queue", func(st map[string]any) bool { return st["playerState"] == "IDLE" })
			cast.Stop()
			if code := cast.waitEnd(t); code != "" {
				t.Errorf("ended with %q", code)
			}
			if calls := f.did(); calls[len(calls)-1] != "Stop" {
				t.Errorf("not stopped at the end: %v", calls)
			}
			if errs := cast.events.errors(); len(errs) > 0 {
				t.Errorf("errors %v", errs)
			}
		})
	}
}

// Some devices go on to the next song but keep naming the first.
func TestADeviceThatNamesAnOldAddressIsFollowed(t *testing.T) {
	for name, everywhere := range map[string]bool{"in the position": false, "everywhere": true} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"))
			cast.playing(t, 0)
			cast.wait(t, "next song", func(map[string]any) bool { return f.has(func() bool { return f.next != "" }) })
			f.set(func() {
				f.staleURI = f.uri
				f.staleMedia = everywhere
			})
			next := func(length float64) { // songs of the same length can't be told apart
				cast.at(t, 0)
				f.set(func() { f.pos = f.duration - 1 })
				cast.at(t, f.duration-1)
				f.goOn(length)
			}
			next(200)
			cast.playing(t, 1)
			next(300)
			cast.playing(t, 2)
			if n := count(f.did(), "SetAVTransportURI"); n != 2 {
				t.Errorf("loaded %d songs by hand, want only the third: %v", n, f.did())
			}
			if errs := cast.events.errors(); len(errs) > 0 {
				t.Errorf("errors %v", errs)
			}
		})
	}
}

func TestControllingARenderer(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{StartAt: 30}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	at := func(want float64) func(map[string]any) bool {
		return func(st map[string]any) bool { p := st["position"].(float64); return p >= want-1 && p <= want+1 }
	}
	cast.wait(t, "start at 0:30", at(30))
	cast.did(t, "Seek", 1)
	cast.wait(t, "volume", func(st map[string]any) bool { return st["canVolume"] == true && st["volume"] == 0.4 }) // 20 of 50

	cast.control(command{Cmd: "pause"})
	cast.wait(t, "pause", func(st map[string]any) bool { return st["paused"] == true && st["playerState"] == "PAUSED" })
	cast.control(command{Cmd: "resume"})
	cast.wait(t, "resume", func(st map[string]any) bool { return st["paused"] == false && st["playerState"] == "PLAYING" })
	cast.control(command{Cmd: "seek", Position: 500})
	cast.wait(t, "seek to the end at most", at(100))
	cast.control(command{Cmd: "seek", Position: 61.7})
	cast.wait(t, "seek", at(61))
	cast.SetVolume(0.5)
	cast.wait(t, "volume", func(st map[string]any) bool { return st["volume"] == 0.5 })

	cast.control(command{Cmd: "next"})
	cast.playing(t, 1)
	cast.control(command{Cmd: "previous"})
	cast.wait(t, "first song again", func(map[string]any) bool { return count(f.did(), "SetAVTransportURI") == 3 })
	cast.playing(t, 0)
	calls := f.did()
	for _, want := range []string{"Seek 0:00:30", "Pause", "Seek 0:01:40", "Seek 0:01:01", "SetVolume 25"} {
		if !slices.Contains(calls, want) {
			t.Errorf("no %q in %v", want, calls)
		}
	}
	// Somebody pauses it with its own remote.
	f.set(func() { f.state = "PAUSED_PLAYBACK" })
	cast.wait(t, "pause on the device", func(st map[string]any) bool { return st["paused"] == true })
}

func TestSonosGroupVolumeKeepsTheBalance(t *testing.T) {
	f := newFakeRenderer(t, "Kitchen", true)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	for _, level := range []float64{0.3, 0, 2} {
		cast.SetVolume(level)
		cast.wait(t, "volume", func(st map[string]any) bool { return st["volume"] == min(level, 1) })
	}
	var volume []string
	for _, c := range f.did() {
		if strings.Contains(c, "Volume") {
			volume = append(volume, c)
		}
	}
	if want := []string{"SnapshotGroupVolume", "SetGroupVolume 30", "SetGroupVolume 0", "SetGroupVolume 100"}; !slices.Equal(volume, want) {
		t.Errorf("volume calls %v, want %v", volume, want)
	}
}

func TestHowARendererEndsACast(t *testing.T) {
	for name, c := range map[string]struct {
		change func(f *fakeRenderer)
		code   string
		stops  bool // is told to stop
	}{
		"another app takes it over":   {func(f *fakeRenderer) { f.uri = "http://192.168.1.50/theirs.mp3" }, "receiverStopped", false},
		"it joins a Sonos group":      {func(f *fakeRenderer) { f.uri = "x-rincon:RINCON_1" }, "receiverStopped", false},
		"stopped with its remote":     {func(f *fakeRenderer) { f.state = "STOPPED" }, "receiverStopped", false},
		"the only song is played out": {func(f *fakeRenderer) { f.duration, f.pos, f.state = 11, 11, "STOPPED" }, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			if c.code == "" {
				f.duration = 2
			}
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
			cast.playing(t, 0)
			cast.polled(t, 2)
			f.set(func() { c.change(f) })
			if code := cast.waitEnd(t); code != c.code {
				t.Errorf("ended with %q (%v), want %q", code, cast.err, c.code)
			}
			if stopped := count(f.did(), "Stop") > 0; stopped != c.stops {
				t.Errorf("told to stop: %v, want %v", stopped, c.stops)
			}
		})
	}
}

func TestASlowRendererStaysInControl(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	answer := make(chan struct{})
	f.set(func() { f.late["Seek"] = answer })
	cast.control(command{Cmd: "seek", Position: 50})
	cast.wait(t, "first seek", func(map[string]any) bool { return count(f.did(), "Seek") == 1 })
	for i := range 40 { // a drag of the position
		cast.control(command{Cmd: "seek", Position: float64(i)})
	}
	close(answer)
	cast.wait(t, "last seek", func(map[string]any) bool { return slices.Contains(f.did(), "Seek 0:00:39") })
	if n := count(f.did(), "Seek"); n != 2 {
		t.Errorf("the device had to work through %d seeks: %v", n, f.did())
	}
}

// An order can take half a minute, but a stop comes through at once, and the
// last word to the device has a limit of its own.
func TestStopDoesntWaitForAnAnswer(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	f.late["Play"], f.late["Stop"] = never, never
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.wait(t, "order to play", func(map[string]any) bool { return count(f.did(), "Play") == 1 })
	sent := time.Now()
	cast.Stop()
	if code := cast.waitEnd(t); code != "" || count(f.did(), "Stop") != 1 {
		t.Errorf("ended with %q, device did %v", code, f.did())
	}
	if d := time.Since(sent); d > orderTimeout/2 {
		t.Errorf("stopping took %v", d)
	}
}

// A client's commands are read one after the other, so a slow device must not
// hold up the one that stops it.
func TestStopDoesntWaitBehindOtherCommands(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	songs := []queueSource{song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"), song(t, "d.mp3")}
	cast := castTo(t, f, queueOptions{}, 0, songs...)
	cast.playing(t, 0)
	f.set(func() { f.delay = time.Second })
	sent := time.Now()
	for range 30 {
		cast.h.handle(command{Cmd: "next"}, nil)
		cast.h.handle(command{Cmd: "pause"}, nil)
	}
	cast.h.handle(command{Cmd: "stop"}, nil)
	if d := time.Since(sent); d > 500*time.Millisecond {
		t.Errorf("the stop was read after %v", d)
	}
	cast.waitEnd(t)
}

func TestWaitingCommandsAreMerged(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"steps add up":                      {"next next previous next", "step+2"},
		"steps that cancel out":             {"next previous", ""},
		"only the last seek":                {"seek1 seek2 seek3", "seek3"},
		"only the last of pause and play":   {"pause resume pause", "pause"},
		"a pause before a step stays first": {"pause next next", "pause step+2"},
		"a jump replaces steps":             {"next next jump5 next", "jump5 step+1"},
		"an edit replaces what it names":    {"next jump5 edit1 next edit2", "edit2"},
		"others stay in order":              {"repeat1 seek4 slideshow2", "repeat1 seek4 slideshow2"},
	} {
		o := newOrders()
		for _, in := range strings.Fields(c.in) {
			name := strings.TrimRight(in, "0123456789")
			n, _ := strconv.Atoi(in[len(name):])
			o.add(command{Cmd: name, Index: n, Position: float64(n), sources: asSources("/a")}, 9)
		}
		var got []string
		for cmd, ok := o.take(); ok; cmd, ok = o.take() {
			switch {
			case cmd.Cmd == "step":
				got = append(got, fmt.Sprintf("step%+d", cmd.Index))
			case cmd.Index > 0:
				got = append(got, fmt.Sprint(cmd.Cmd, cmd.Index))
			default:
				got = append(got, cmd.Cmd)
			}
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s: %q became %q, want %q", name, c.in, s, c.want)
		}
	}
}

func TestMergedStepsStopAtTheEnds(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"))
	cast.playing(t, 0)
	cast.control(command{Cmd: "step", Index: 14})
	cast.playing(t, 2)
	cast.control(command{Cmd: "step", Index: -14})
	cast.playing(t, 0)
	if n := count(f.did(), "SetAVTransportURI"); n != 3 {
		t.Errorf("loaded %d items, want each target once", n)
	}
}

func TestItemsARendererCantPlay(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.sink = "http-get:*:audio/mpeg:*"
	cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: mediaFile(t, "photo.jpg")}, queueSource{Source: youtube}, song(t, "a.mp3"))
	cast.playing(t, 2)
	if got, want := cast.events.errors(), []string{"unsupportedFile", "unsupportedLink"}; !slices.Equal(got, want) {
		t.Errorf("errors %v, want %v", got, want)
	}

	f.set(func() { f.refuses["SetAVTransportURI"] = "716" })
	refused := castTo(t, f, queueOptions{Loop: true}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	if code := refused.waitEnd(t); code != "loadFailed" {
		t.Errorf("a device that refuses everything: %q", code)
	}
}

func TestEditingTheQueueOnARenderer(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	a, b, c := song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3")
	cast := castTo(t, f, queueOptions{}, 0, a, b)
	next := func(what string, it func() *queueItem) {
		t.Helper()
		cast.wait(t, what, func(map[string]any) bool {
			cast.mu.Lock()
			want := it().media.url
			cast.mu.Unlock()
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.next == want
		})
	}
	item := func(i int) func() *queueItem { return func() *queueItem { return cast.items[i] } }
	cast.playing(t, 0)
	next("b next", item(1))
	cast.control(command{Cmd: "edit", sources: []queueSource{a, c}})
	cast.wait(t, "the new queue", func(map[string]any) bool {
		cast.mu.Lock()
		defer cast.mu.Unlock()
		return cast.items[1].source == c.Source
	})
	next("c next", item(1))
	if n := count(f.did(), "SetAVTransportURI"); n != 1 {
		t.Errorf("edits interrupted the song: %v", f.did())
	}
	cast.control(command{Cmd: "repeat", Repeat: "item"})
	cast.wait(t, "repeat", func(st map[string]any) bool { return st["repeat"] == "item" })
	cast.finish(t)
	cast.wait(t, "the song again", func(map[string]any) bool { return count(f.did(), "SetAVTransportURI") == 2 })
}

func TestRepeatingOnARenderer(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{Repeat: "show", Times: 1}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	for _, i := range []int{0, 1, 0, 1} {
		cast.playing(t, i)
		cast.polled(t, 2)
		cast.finish(t)
	}
	cast.wait(t, "end after the second round", func(st map[string]any) bool { return st["playerState"] == "IDLE" })
}

// A renderer can't open https, and everybody on the network can read what it
// was given.
func TestLinksReachARendererThroughTheHelper(t *testing.T) {
	logs := &syncBuffer{}
	orig, was := log.Writer(), debug.Load()
	log.SetOutput(logs)
	debug.Store(true)
	t.Cleanup(func() { log.SetOutput(orig); debug.Store(was) })
	const secret = "s3cret-token"
	var broken bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") != secret || broken {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader("streamed sound"))
	}))
	t.Cleanup(srv.Close)
	old := relayClient
	transport := old.Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	relayClient = &http.Client{Transport: transport, CheckRedirect: old.CheckRedirect}
	t.Cleanup(func() { relayClient = old })

	f := newFakeRenderer(t, "Study", false)
	link := srv.URL + "/rest/stream/" + secret + "?id=1&t=" + secret
	cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: link, Art: srv.URL + "/cover?t=" + secret},
		queueSource{Source: "http://127.0.0.1:1/off/" + secret})
	cast.playing(t, 0)
	cast.wait(t, "fetch", func(map[string]any) bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.fetched) == 1 })
	f.set(func() {
		if got := f.fetched[0]; got.status != 200 || got.body != "streamed sound" || got.contentType != "audio/mpeg" {
			t.Errorf("fetched %+v", got)
		}
		if strings.Contains(f.uri+f.meta, secret) || strings.Contains(f.uri+f.meta, "https:") || !strings.Contains(f.meta, "<upnp:albumArtURI>http://127.0.0.1:") {
			t.Errorf("told %s %s", f.uri, f.meta)
		}
	})
	f.fetch(f.uri, "bytes=9-")
	f.set(func() {
		if got := f.fetched[1]; got.status != http.StatusPartialContent || got.body != "sound" {
			t.Errorf("a part: %+v", got)
		}
		broken = true
	})
	f.fetch(f.uri, "")
	f.set(func() {
		if got := f.fetched[2]; got.status != http.StatusBadGateway {
			t.Errorf("a refused link: %+v", got)
		}
	})
	cast.wait(t, "failed item", func(st map[string]any) bool { return st["queue"].([]map[string]any)[1]["status"] == "failed" })

	cast.h.serveClient(newClient(io.Discard, nil), strings.NewReader(`{"cmd":"play","device":"x","url":"`+link+`"}`+"\n"+`{"cmd":"play","url":"`+link+"\n"))
	if strings.Contains(logs.String(), secret) {
		t.Errorf("the log has the link: %s", logs)
	}
	for _, want := range []string{"Study plays audio/mpeg", `showing 1 of 2: "127.0.0.1"`, "renderer: SetAVTransportURI 0x", "renderer: Play", `is "PLAYING", plays our item`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log lacks %q: %s", want, logs)
		}
	}
}

func TestASongInAnotherFormatIsConverted(t *testing.T) {
	isolate(t)
	file := filepath.Join(t.TempDir(), "song.webm")
	if err := runGst(t.Context(), "audiotestsrc num-buffers=50 ! audioconvert ! audioresample ! opusenc ! webmmux ! filesink name=sink",
		map[string]map[string]string{"sink": {"location": file}}, nil); err != nil || !hasElement("flacenc") {
		t.Skip("needs GStreamer with webmmux, opusenc and flacenc: ", err)
	}
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: file, Title: "Opus", Artist: "Someone"})
	cast.playing(t, 0)
	cast.wait(t, "fetch", func(map[string]any) bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.fetched) == 1 })
	f.set(func() {
		if got := f.fetched[0]; got.contentType != "audio/x-flac" || !strings.HasPrefix(got.body, "fLaC") {
			t.Errorf("fetched %s, %.20q", got.contentType, got.body)
		}
		if !strings.Contains(f.meta, "<upnp:artist>Someone</upnp:artist>") || !strings.Contains(f.meta, "musicTrack") {
			t.Errorf("described as %s", f.meta)
		}
	})
	cast.Stop()
	cast.waitEnd(t)
	cast.Wait(30 * time.Second)
	if left, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_CACHE_HOME"), "dms", "cast", "*.flac")); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// Everything from the search to the end of a cast, through the protocol.
func TestCastingToAFoundRenderer(t *testing.T) {
	isolate(t)
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path=/nonexistent") // no Avahi: DLNA works without it
	f := newFakeRenderer(t, "Study", false)
	answerSearches(t, f)
	h := newHelper()
	waitForSearches(t, h)
	events := &testEvents{}
	in, out := io.Pipe()
	served := make(chan struct{})
	go func() { h.serveClient(newClient(events, nil), in); close(served) }()
	t.Cleanup(func() {
		out.Close()
		<-served
		h.shutdown()
	})
	events.has(t, `"event":"state"`)
	io.WriteString(out, `{"cmd":"discover","on":true}`+"\n")
	events.has(t, `"devices":[{"id":"dlna:Study","name":"Study","model":"Receiver 1","protocol":"dlna","protocols":["dlna"]}]`)
	h.alone("dlna:Study")
	io.WriteString(out, `{"cmd":"start","device":"dlna:Study"}`+"\n")
	events.has(t, `"code":"launchRefused"`)
	io.WriteString(out, `{"cmd":"discover","on":false}`+"\n")
	eventually(t, "the slot is free", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.sess == nil })
	io.WriteString(out, fmt.Sprintf(`{"cmd":"play","device":"dlna:Study","path":%q}`+"\n", song(t, "a.mp3").Source))
	events.has(t, `"playerState":"PLAYING"`)
	io.WriteString(out, `{"cmd":"stop"}`+"\n")
	eventually(t, "the device is stopped", func() bool { return count(f.did(), "Stop") == 1 })
}

func (e *testEvents) has(t *testing.T, want string) {
	t.Helper()
	eventually(t, want, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return strings.Contains(e.b.String(), want)
	})
}

func TestARendererInAChromecastIsNotListedTwice(t *testing.T) {
	h := newHelper()
	tv := device{ID: "chromecast:tv", Protocol: "chromecast", Protocols: []string{"chromecast"}, Host: "10.0.0.5"}
	same := device{ID: "dlna:tv", Protocol: "dlna", Protocols: []string{"dlna"}, Host: "10.0.0.5"}
	other := device{ID: "dlna:other", Protocol: "dlna", Protocols: []string{"dlna"}, Host: "10.0.0.6"}
	h.setFound(t.Context(), "upnp", []device{same, other}, nil)
	h.setFound(t.Context(), "mdns", []device{tv}, []string{"Old TV"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h.setFound(ctx, "mdns", nil, nil) // a late answer of a search that ended
	if len(h.devices) != 2 || h.devices[tv.ID].ID == "" || h.devices[other.ID].ID == "" || len(h.noCast) != 1 {
		t.Errorf("devices %v, without Cast %v", h.devices, h.noCast)
	}
}

// The device may only be known by its id, when no list is open.
func TestMovingAMirrorToARendererKeepsIt(t *testing.T) {
	media := func(h *helper) func(device) activeSession {
		return func(d device) activeSession { return newMediaSession(h, d, asSources(linkA), 0, queueOptions{}) }
	}
	mirror := func(h *helper) func(device) activeSession {
		return func(d device) activeSession { return h.mirror(d, castOptions{}) }
	}
	tv := device{ID: "tv", Protocols: []string{"chromecast"}}
	pending := func(create func(h *helper) func(device) activeSession) func(h *helper) activeSession {
		return func(h *helper) activeSession { return h.reserveLocked("tv", create(h)) }
	}
	for name, c := range map[string]struct {
		cast func(h *helper) activeSession
		kept bool
	}{
		"Chromecast mirror":       {func(h *helper) activeSession { return newSession(h, tv, castOptions{}) }, true},
		"AirPlay mirror":          {func(h *helper) activeSession { return newAirplaySession(h, tv, castOptions{}) }, true},
		"mirror that is starting": {pending(mirror), true},
		"queue that is starting":  {pending(media), false},
	} {
		for _, id := range []string{"dlna:Study", "sonos:Study"} {
			for _, listed := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s to %s, listed: %v", name, id, listed), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						var devs []device
						if listed {
							devs = []device{{ID: id, Protocols: []string{"dlna"}, upnp: &upnpDevice{}}}
						}
						h := helperWithAStuckCast(t, c.cast, devs...)
						events := &testEvents{}
						h.clients[newClient(events, nil)] = true
						s := h.current()
						if listed {
							h.alone(id)
						}
						h.move(id, nil)
						if !c.kept {
							if h.current() == s || len(events.errors()) > 0 {
								t.Errorf("not moved, errors %v", events.errors())
							}
							return
						}
						if !listed && id == "dlna:Study" { // it could have AirPlay
							if len(events.errors()) > 0 {
								t.Error("refused before the search for it")
							}
							time.Sleep(10 * time.Second)
						}
						if h.current() != s || toldToStop(s) || !slices.Equal(events.errors(), []string{"launchRefused"}) {
							t.Errorf("errors %v, stopped: %v", events.errors(), toldToStop(s))
						}
					})
				})
			}
		}
	}
}

func TestMovingAQueueBetweenRenderers(t *testing.T) {
	isolate(t)
	from, to := newFakeRenderer(t, "Study", false), newFakeRenderer(t, "Kitchen", true)
	h, c, events := castClient(t, from.device())
	h.setFound(t.Context(), "upnp", []device{to.device()}, nil)
	h.handle(command{Cmd: "queue", Device: "dlna:Study", Index: 1, Items: []commandItem{{Path: song(t, "a.mp3").Source}, {Path: song(t, "b.mp3").Source}}}, c)
	eventually(t, "the second song plays", func() bool { return from.playsAt(0) })
	from.set(func() { from.pos = 50 })
	eventually(t, "its position", func() bool { return h.current().status()["position"] == 50.0 })
	h.handle(command{Cmd: "move", Device: "sonos:Kitchen"}, c)
	eventually(t, "the song goes on", func() bool { return to.playsAt(50) })
	st := h.current().status()
	if st["device"] != "sonos:Kitchen" || st["index"] != 1 || len(st["queue"].([]map[string]any)) != 2 {
		t.Errorf("state %v", st)
	}
	if n := count(from.did(), "Stop"); n != 1 || len(events.errors()) > 0 {
		t.Errorf("%d stops on the first device, errors %v", n, events.errors())
	}
}

func (f *fakeRenderer) playsAt(pos float64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state == "PLAYING" && f.pos >= pos && f.pos < pos+2
}

func TestPlayableTypes(t *testing.T) {
	got := playableTypes("http-get:*:audio/mpeg:*, http-get:*:AUDIO/X-FLAC;rate=1:*,rtsp:*:audio/ogg:*,http-get:*:audio/mpeg:DLNA,junk,http-get:*:\"><x>:*,http-get:*:video/*:*,http-get:*:a\n12:00:00 forged/*:*,http-get:*:a\nforged/*:*,http-get:*:*:*")
	if want := []string{"audio/mpeg", "audio/x-flac", "video/*", "*"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	for sink, mp3 := range map[string]bool{
		"http-get:*:application/octet-stream:*": true, "http-get:*:application/json:*": true, "http-get:*:audio/:*": true, "": true, // as good as no list
		"http-get:*:audio/*:*": true, "*:*:*:*": true, "http-get:*:audio/flac:*": false, "http-get:*:video/*:*": false,
	} {
		r := &renderer{sink: playableTypes(sink)}
		if _, ok := r.accepts("audio/mpeg"); ok != mp3 {
			t.Errorf("a device that lists %q (%q) takes MP3: %v", sink, r.sink, ok)
		}
	}
}

func TestParseClock(t *testing.T) {
	for in, want := range map[string]float64{"0:03:20": 200, "1:00:00.500": 3600.5, "NOT_IMPLEMENTED": -1, "": -1, "0:99:00": -1, "0:00:NaN": -1, "-1:00:00": -1} {
		if s, ok := parseClock(in); ok != (want >= 0) || ok && s != want {
			t.Errorf("%q: %v %v", in, s, ok)
		}
	}
}

// The first answers of a new search don't have every device yet.
func TestTheDeviceOfACastStaysInTheList(t *testing.T) {
	h := newHelper()
	speaker := device{ID: "dlna:a", Protocol: "dlna", Protocols: []string{"dlna"}, Host: "10.0.0.6"}
	tv := device{ID: "chromecast:tv", Protocol: "chromecast", Protocols: []string{"chromecast"}, Host: "10.0.0.5"}
	listed := func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.devices[speaker.ID].ID != "" }
	h.setFound(t.Context(), "upnp", []device{speaker}, nil)
	s := newMediaSession(h, speaker, asSources("/a.mp3"), 0, queueOptions{})
	h.sess = s
	h.setFound(t.Context(), "upnp", nil, nil)
	h.setFound(t.Context(), "mdns", []device{tv}, nil)
	if !listed() || len(h.devices) != 2 {
		t.Errorf("devices %v", h.devices)
	}
	h.endSession(s, "", nil)
	if listed() {
		t.Error("still listed after the cast, though no search finds it")
	}
}

func TestAShortNetworkGapDoesntEndTheCast(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.wait(t, "next song", func(map[string]any) bool { f.mu.Lock(); defer f.mu.Unlock(); return f.next != "" })
	f.set(func() { f.hang["GetTransportInfo"] = 20 })
	cast.wait(t, "end of the gap", func(map[string]any) bool { return f.has(func() bool { return f.lost["GetTransportInfo"] == 20 }) })
	cast.finish(t)
	cast.playing(t, 1)
}

func TestALongNetworkGapEndsTheCast(t *testing.T) {
	setFor(t, &lostAfter, 200*time.Millisecond)
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	f.set(func() { f.onlyStop = true })
	// The device is told when it still hears.
	if code := cast.waitEnd(t); code != "deviceLost" || count(f.did(), "Stop") != 1 {
		t.Errorf("ended with %q, device did %v", code, f.did())
	}
}

// A song that has to be loaded during a gap is tried again after it.
func TestASongIsLoadedAfterANetworkGap(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	f.set(func() { f.hang["Stop"], f.hang["SetAVTransportURI"], f.hang["GetTransportInfo"] = 1, 2, 20 })
	cast.control(command{Cmd: "next"})
	cast.playing(t, 1)
	if errs := cast.events.errors(); len(errs) > 0 {
		t.Errorf("errors %v", errs)
	}
}

// The server of a stream can break it off in the middle of a song.
func TestASongThatBreaksOffIsPassedOver(t *testing.T) {
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Content-Length", "1000")
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Content-Length", "1")
			w.Write([]byte("x"))
			return
		}
		w.Write(make([]byte, 100))
	}))
	defer broken.Close()
	for name, stop := range map[string]func(f *fakeRenderer){
		"the stream broke off":                     func(f *fakeRenderer) { f.state = "STOPPED" },
		"the device reports an error":              func(f *fakeRenderer) { f.state, f.status = "STOPPED", "ERROR_OCCURRED" },
		"the stream, of unknown length, broke off": func(f *fakeRenderer) { f.state = "STOPPED" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			f.refuses["SetNextAVTransportURI"] = "401"
			first := song(t, "a.mp3")
			if strings.Contains(name, "stream") {
				first = queueSource{Source: broken.URL + "/a.mp3"}
			}
			if strings.Contains(name, "unknown") {
				f.duration = 0
			}
			cast := castTo(t, f, queueOptions{}, 0, first, song(t, "b.mp3"))
			cast.playing(t, 0)
			cast.wait(t, "fetch", func(map[string]any) bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				return len(f.fetched) == 1 || cast.server().brokeOff(f.uri)
			})
			f.set(func() { stop(f) })
			cast.wait(t, "second song", func(map[string]any) bool { return count(f.did(), "SetAVTransportURI") == 2 })
			cast.playing(t, 1)
			if got := cast.events.errors(); !slices.Equal(got, []string{"loadFailed"}) {
				t.Errorf("errors %v", got)
			}
		})
	}
}

// A paused song that is then stopped on the device was stopped by someone, also
// when its stream has broken off meanwhile.
func TestAPausedSongThatBrokeOffIsntPassedOver(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.control(command{Cmd: "pause"})
	cast.wait(t, "pause", func(st map[string]any) bool { return st["playerState"] == "PAUSED" })
	f.mu.Lock()
	uri := f.uri
	f.mu.Unlock()
	cast.server().note(path.Base(uri), true)
	f.set(func() { f.state = "STOPPED" })
	if code := cast.waitEnd(t); code != "receiverStopped" || count(f.did(), "SetAVTransportURI") != 1 {
		t.Errorf("ended with %q, device did %v", code, f.did())
	}
}

// holdStop makes a device wait with its answer to Stop until release.
func holdStop(t *testing.T, f *fakeRenderer) (asked <-chan struct{}, release func()) {
	t.Helper()
	stop, answer := make(chan struct{}, 10), make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("Soapaction"), `#Stop"`) {
			stop <- struct{}{}
			<-answer
		}
		f.ServeHTTP(w, r)
	}))
	f.URL = slow.URL
	release = sync.OnceFunc(func() { close(answer) })
	t.Cleanup(func() { release(); slow.Close() })
	return stop, release
}

func TestACastRightAfterAStopWaitsForIt(t *testing.T) {
	isolate(t)
	f := newFakeRenderer(t, "Study", false)
	stopping, release := holdStop(t, f)
	h, c, events := castClient(t, f.device())
	loads := func() int { return count(f.did(), "SetAVTransportURI") }
	play := command{Cmd: "play", Device: "dlna:Study", Path: song(t, "a.mp3").Source}
	h.handle(play, c)
	events.has(t, `"playerState":"PLAYING"`)
	h.handle(command{Cmd: "stop"}, c)
	<-stopping
	h.handle(play, c)
	if early(func() bool { return loads() > 1 }) {
		t.Error("the second cast began before the device had stopped")
	}
	release()
	eventually(t, "the second cast", func() bool { return loads() == 2 })
	if errs := events.errors(); len(errs) > 0 {
		t.Errorf("errors %v", errs)
	}
}

func TestMovingAQueueThatLostItsDevice(t *testing.T) {
	isolate(t)
	set(t, &lostAfter, 0)
	from, to := newFakeRenderer(t, "Study", false), newFakeRenderer(t, "Kitchen", true)
	stopping, release := holdStop(t, from)
	h, c, events := castClient(t, from.device())
	h.setFound(t.Context(), "upnp", []device{to.device()}, nil)
	h.handle(command{Cmd: "play", Device: "dlna:Study", Path: song(t, "a.mp3").Source}, c)
	events.has(t, `"playerState":"PLAYING"`)
	from.set(func() { from.onlyStop = true })
	<-stopping // it noticed, and cleans up
	h.handle(command{Cmd: "move", Device: "sonos:Kitchen"}, c)
	release()
	eventually(t, "the song goes on", func() bool { return to.playsAt(0) })
	if codes := events.errors(); len(codes) > 0 {
		t.Errorf("errors %v, though it goes on", codes)
	}
}
