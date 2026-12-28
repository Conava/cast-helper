package main

import (
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// How an item starts on a device, which can refuse, lose, forget or follow late
// what it is told.

// loads is how often the device was given an address.
func (c *rendererCast) loads() int { return count(c.f.did(), "SetAVTransportURI") }

// has says whether the device plays the item at index.
func (c *rendererCast) has(index int) bool {
	c.mu.Lock()
	uri := c.items[index].media.url
	c.mu.Unlock()
	return c.f.has(func() bool { return c.f.uri == uri && c.f.sounds == uri && c.f.state == "PLAYING" })
}

func (c *rendererCast) noErrors(t *testing.T) {
	t.Helper()
	if errs := c.events.errors(); len(errs) > 0 {
		t.Errorf("errors %v, the device did %v", errs, c.f.did())
	}
}

func (c *rendererCast) waitError(t *testing.T, want ...string) {
	t.Helper()
	c.wait(t, "error", func(map[string]any) bool { return len(c.events.errors()) >= len(want) })
	if got := c.events.errors(); !slices.Equal(got, want) {
		t.Errorf("errors %v, want %v", got, want)
	}
}

func TestAnOrderToPlayThatGotLostIsRepeated(t *testing.T) {
	for name, first := range map[string]bool{"of the first song": true, "of a later one": false} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			if first {
				f.hang["Play"] = 1
			}
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
			cast.playing(t, 0)
			if !first {
				f.set(func() { f.hang["Play"] = 1 })
				cast.control(command{Cmd: "next"})
				cast.playing(t, 1)
			}
			if n, want := cast.loads(), map[bool]int{true: 1, false: 2}[first]; n != want || !f.has(func() bool { return f.lost["Play"] == 1 }) {
				t.Errorf("loaded %d times, want %d: %v", n, want, f.did())
			}
			cast.noErrors(t)
		})
	}
}

func TestAnOrderToPlayThatNeverGetsThroughIsGivenUp(t *testing.T) {
	setFor(t, &loadTime, 200*time.Millisecond)
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	f.set(func() { f.hang["Play"] = 1 << 30 })
	cast.control(command{Cmd: "next"})
	cast.waitError(t, "loadFailed")
	cast.wait(t, "end of the queue", func(st map[string]any) bool { return st["playerState"] == "IDLE" })
	loads := cast.loads()
	cast.polled(t, 5)
	if n := cast.loads(); n != loads {
		t.Errorf("loaded again after it was given up: %v", f.did())
	}
}

// LG TVs answer once they have looked at the file, which can take longer than
// any limit.
func TestAnUnansweredOrderToPlayThatIsFollowedCounts(t *testing.T) {
	setFor(t, &orderTimeout, 200*time.Millisecond)
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	f := newFakeRenderer(t, "TV", false)
	f.late["Play"] = never
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	if calls := f.did(); !slices.Equal(calls, []string{"SetAVTransportURI", "Play"}) {
		t.Errorf("did %v", calls)
	}
}

func TestAnUnansweredAddressThatIsTakenIsNotSentAgain(t *testing.T) {
	setFor(t, &orderTimeout, 200*time.Millisecond)
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	f := newFakeRenderer(t, "TV", false)
	f.late["SetAVTransportURI"] = never
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	if calls := f.did(); !slices.Equal(calls, []string{"SetAVTransportURI", "Play"}) {
		t.Errorf("did %v", calls)
	}
}

// Samsung TVs do that right after the end of a song.
func TestAnOrderToPlayThatWasForgottenIsRepeated(t *testing.T) {
	setFor(t, &repeatTime, 100*time.Millisecond)
	f := newFakeRenderer(t, "TV", false)
	f.forgetsPlay = 2
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	if calls := f.did(); !slices.Equal(calls, []string{"SetAVTransportURI", "Play", "Play", "Play"}) {
		t.Errorf("did %v", calls)
	}
}

func TestADeviceThatNeverPlaysIsGivenUp(t *testing.T) {
	setFor(t, &repeatTime, 20*time.Millisecond)
	setFor(t, &loadTime, 300*time.Millisecond)
	f := newFakeRenderer(t, "TV", false)
	f.forgetsPlay = 1 << 30
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	if code := cast.waitEnd(t); code != "loadFailed" || count(f.did(), "Play") > 6 {
		t.Errorf("ended with %q, device did %v", code, f.did())
	}
}

func TestADeviceThatGoesOnWithTheOldSongIsStoppedFirst(t *testing.T) {
	for _, paused := range []bool{false, true} {
		f := newFakeRenderer(t, "Study", false)
		f.goesOnWithOld = true
		cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
		cast.playing(t, 0)
		if paused {
			cast.control(command{Cmd: "pause"})
			cast.wait(t, "pause", func(st map[string]any) bool { return st["playerState"] == "PAUSED" })
		}
		cast.control(command{Cmd: "jump", Index: 1})
		cast.playing(t, 1)
		if !cast.has(1) {
			t.Errorf("paused %v: the old song goes on: %v", paused, f.did())
		}
	}
}

func TestADeviceThatPlaysByItselfAndRefusesPlay(t *testing.T) {
	f := newFakeRenderer(t, "TV", false)
	f.playsByItself = true
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.control(command{Cmd: "next"})
	cast.playing(t, 1)
	cast.noErrors(t)
}

func TestARendererThatRefusesPlayAtFirst(t *testing.T) {
	f := newFakeRenderer(t, "TV", false)
	f.refuses["Play"] = "701"
	f.after = func(string) {
		if count(f.calls, "Play") == 6 {
			delete(f.refuses, "Play")
		}
	}
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	if n := count(f.did(), "Play"); n != 7 || cast.loads() != 1 {
		t.Errorf("did %v", f.did())
	}
}

func TestARendererThatAlwaysRefusesPlay(t *testing.T) {
	setFor(t, &refuseTime, 200*time.Millisecond)
	f := newFakeRenderer(t, "TV", false)
	f.refuses["Play"] = "701"
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	if code := cast.waitEnd(t); code != "loadFailed" {
		t.Errorf("ended with %q", code)
	}
}

func TestARendererThatOnlyLoadsWhileStopped(t *testing.T) {
	f := newFakeRenderer(t, "TV", false)
	f.sink = "http-get:*:audio/mpeg:*,http-get:*:image/jpeg:*"
	f.loads = func(string) string {
		if f.state == "PLAYING" || f.state == "PAUSED_PLAYBACK" {
			return "705"
		}
		return ""
	}
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), queueSource{Source: mediaFile(t, "b.jpg")}, queueSource{Source: mediaFile(t, "c.jpg")})
	for i := range 3 {
		cast.playing(t, i)
		cast.wait(t, "item on the device", func(map[string]any) bool { return cast.has(i) })
		cast.control(command{Cmd: "next"})
	}
	cast.noErrors(t)
}

// The song plays without its title then.
func TestADescriptionTheDeviceCantRead(t *testing.T) {
	f := newFakeRenderer(t, "TV", false)
	f.refusesMeta = true
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	cast.noErrors(t)
}

// A sound can be over before the device is asked about it.
func TestASoundThatEndsBetweenTwoPolls(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.duration = 1
	f.after = func(action string) {
		if action == "Play" {
			f.state = "STOPPED"
		}
	}
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	if code := cast.waitEnd(t); code != "" || count(f.did(), "Play") != 1 {
		t.Errorf("ended with %q, device did %v", code, f.did())
	}
}

// The time a device takes to answer doesn't count as time it had to play.
func TestADeviceThatIsSlowToAnswerAndToLoad(t *testing.T) {
	setFor(t, &loadTime, time.Second)
	f := newFakeRenderer(t, "TV", false)
	answer := make(chan struct{})
	f.late["Play"] = answer
	loading := 0
	f.after = func(action string) {
		switch {
		case action == "Play":
			f.state = "STOPPED" // until it has its data
		case action == "GetTransportInfo" && count(f.calls, "Play") == 1:
			if loading++; loading == 4 {
				f.state = "PLAYING"
			}
		}
	}
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.wait(t, "order to play", func(map[string]any) bool { return count(f.did(), "Play") == 1 })
	time.Sleep(loadTime + 100*time.Millisecond)
	close(answer)
	cast.playing(t, 0)
	cast.noErrors(t)
}

func TestTheErrorOfTheSongBeforeDoesntCount(t *testing.T) {
	setFor(t, &settleTime, time.Second)
	f := newFakeRenderer(t, "Study", false)
	f.refuses["SetNextAVTransportURI"] = "401"
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	old := 0
	f.set(func() {
		f.state, f.status = "STOPPED", "ERROR_OCCURRED"
		f.after = func(action string) {
			switch {
			case action == "Play":
				f.state = "STOPPED"
			case action == "GetTransportInfo" && count(f.calls, "Play") == 2:
				if old++; old == 3 {
					f.state, f.status = "PLAYING", ""
				}
			}
		}
	})
	cast.playing(t, 1)
	cast.waitError(t, "loadFailed")
}

func TestADeviceThatGetsStuckIsPassedOver(t *testing.T) {
	setFor(t, &stuckTime, 200*time.Millisecond)
	for name, while := range map[string]string{"while it loads": "", "in the middle of a song": "PLAYING"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "TV", false)
			f.after = func(action string) {
				if action == "Play" && count(f.calls, "Play") == 1 {
					f.state = "TRANSITIONING"
				}
			}
			if while != "" {
				f.after = nil
			}
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
			if while != "" {
				cast.playing(t, 0)
				f.set(func() { f.state = "TRANSITIONING" })
			}
			cast.playing(t, 1)
			cast.waitError(t, "loadFailed")
		})
	}
}

func TestADeviceThatIsGoneWhenTheFirstSongIsLoaded(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.after = func(action string) {
		if action == "GetTransportInfo" { // the last question before the first song
			f.hangup = true
		}
	}
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	if code := cast.waitEnd(t); code != "deviceLost" {
		t.Errorf("ended with %q", code)
	}
}

func TestARendererThatCantReachThisComputer(t *testing.T) {
	setFor(t, &unreachableAfter, 100*time.Millisecond)
	f := newFakeRenderer(t, "Study", false)
	f.deaf = true
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	if code := cast.waitEnd(t); code != "serverUnreachable" {
		t.Errorf("ended with %q", code)
	}
}

// wavFile is a silent song that GStreamer can read.
func wavFile(t *testing.T, name string, seconds int) string {
	t.Helper()
	const rate = 8000
	b := []byte("RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00")
	b = binary.LittleEndian.AppendUint32(b, rate)
	b = binary.LittleEndian.AppendUint32(b, rate)
	b = append(b, "\x01\x00\x08\x00data"...)
	b = binary.LittleEndian.AppendUint32(b, uint32(seconds*rate))
	for range seconds * rate {
		b = append(b, 0x80)
	}
	binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
	file := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if probeSound(file).seconds == 0 {
		t.Skip("needs GStreamer")
	}
	return file
}

// The formats a device lists aren't always those it plays.
func TestASongTheDeviceDoesntPlayIsConvertedOnce(t *testing.T) {
	isolate(t)
	file := wavFile(t, "a.wav", 2)
	if !hasElement("flacenc") {
		t.Skip("needs flacenc")
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(filepath.Dir(file))))
	defer srv.Close()
	for name, c := range map[string]struct {
		source  string
		refuses func(f *fakeRenderer)
		plays   bool
	}{
		"a file it refuses":     {file, func(f *fakeRenderer) { f.loads = onlyFLAC }, true},
		"a link it refuses":     {srv.URL + "/a.wav", func(f *fakeRenderer) { f.loads = onlyFLAC }, true},
		"a file it can't play":  {file, func(f *fakeRenderer) { f.after = brokenUnlessFLAC(f) }, true},
		"a file, in any format": {file, func(f *fakeRenderer) { f.refuses["SetAVTransportURI"] = "714" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			f.sink += ",http-get:*:audio/wav:*,http-get:*:audio/x-wav:*"
			c.refuses(f)
			cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: c.source})
			if !c.plays {
				if code := cast.waitEnd(t); code != "loadFailed" {
					t.Errorf("ended with %q", code)
				}
				return
			}
			cast.playing(t, 0)
			cast.wait(t, "FLAC", func(map[string]any) bool {
				return f.has(func() bool {
					return slices.ContainsFunc(f.fetched, func(got fetch) bool { return strings.HasPrefix(got.body, "fLaC") })
				})
			})
			cast.noErrors(t)
		})
	}
}

func onlyFLAC(uri string) string {
	if path.Ext(uri) != ".flac" {
		return "714"
	}
	return ""
}

func brokenUnlessFLAC(f *fakeRenderer) func(string) {
	return func(action string) {
		if action == "Play" {
			f.status = ""
			if onlyFLAC(f.uri) != "" {
				f.state, f.status = "STOPPED", "ERROR_OCCURRED"
			}
		}
	}
}

// Without a converter, the song fails with why the device didn't play it, and
// can be tried again.
func TestASongThatCantBeConvertedEither(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.refuses["SetAVTransportURI"] = "714"
	cast := castTo(t, f, queueOptions{Repeat: "show"}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.waitError(t, "loadFailed")
	f.set(func() { delete(f.refuses, "SetAVTransportURI") })
	cast.playing(t, 1)
	cast.control(command{Cmd: "previous"})
	cast.playing(t, 0)
}

func TestLostRequestsAtTheStart(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.hang["GetProtocolInfo"] = 2
	cast := castTo(t, f, queueOptions{}, 0, song(t, "b.flac"))
	cast.playing(t, 0)
	f.set(func() {
		if !strings.Contains(f.meta, "audio/x-flac") {
			t.Errorf("the formats weren't read: %s", f.meta)
		}
	})
	// One that never says plays what it gets.
	f = newFakeRenderer(t, "Study", false)
	f.hang["GetProtocolInfo"] = 1 << 30
	castTo(t, f, queueOptions{}, 0, song(t, "b.flac")).playing(t, 0)
}

func TestAGapWhileTheFirstSongIsPrepared(t *testing.T) {
	answer := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-answer
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write([]byte("x"))
	}))
	defer srv.Close()
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: srv.URL + "/a"})
	cast.wait(t, "converting", func(st map[string]any) bool { return st["phase"] == "converting" })
	f.set(func() { f.hang["GetTransportInfo"] = 2 * startMisses })
	cast.wait(t, "end of the gap", func(map[string]any) bool { return f.has(func() bool { return f.hang["GetTransportInfo"] == 0 }) })
	close(answer)
	cast.playing(t, 0)
}

func TestTheVolumeIsReadLater(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.hang["GetVolume"] = 1
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	cast.wait(t, "volume", func(st map[string]any) bool { return st["canVolume"] == true && st["volume"] == 0.4 })
	// Somebody turns it down on the device.
	f.set(func() { f.volume = 10 })
	cast.wait(t, "new volume", func(st map[string]any) bool { return st["volume"] == 0.2 })
}
