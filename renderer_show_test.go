package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// What goes on between the items of a queue on a device: ends, changes, photos,
// and commands that come in the middle of that.

func photo(t *testing.T, name string) queueSource { return queueSource{Source: mediaFile(t, name)} }

func newFakeTVRenderer(t *testing.T) *fakeRenderer {
	t.Helper()
	f := newFakeRenderer(t, "TV", false)
	f.sink = "http-get:*:audio/mpeg:*,http-get:*:image/jpeg:*,http-get:*:video/mp4:*"
	return f
}

// holdBack keeps an item from getting ready, as while it is converted, until the
// returned function runs.
func (c *rendererCast) holdBack(index int) (release func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it := c.items[index]
	it.status = "preparing"
	return func() {
		c.mu.Lock()
		it.status = "ready"
		c.mu.Unlock()
		c.ready <- it
	}
}

// shows waits until the loop got to an item. Clients are shown it before that, once
// a command for it waits.
func (c *rendererCast) shows(t *testing.T, index int) {
	t.Helper()
	c.wait(t, fmt.Sprintf("item %d", index), func(map[string]any) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.index == index
	})
}

func (c *rendererCast) converting(t *testing.T) {
	t.Helper()
	c.wait(t, "converting", func(map[string]any) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.phase == "converting"
	})
}

func (c *rendererCast) prepared(t *testing.T, index int) {
	t.Helper()
	c.wait(t, "prepared item", func(st map[string]any) bool {
		s := st["queue"].([]map[string]any)[index]["status"]
		return s == "ready" || s == "failed"
	})
}

func (c *rendererCast) state(t *testing.T, want string) {
	t.Helper()
	c.wait(t, want, func(st map[string]any) bool { return st["playerState"] == want })
}

func (c *rendererCast) nextKnown(t *testing.T) {
	t.Helper()
	c.wait(t, "next song on the device", func(map[string]any) bool { return c.f.has(func() bool { return c.f.next != "" }) })
}

func TestPhotosOnARenderer(t *testing.T) {
	f := newFakeTVRenderer(t)
	// Many TVs say they are stopped while they show a photo.
	f.after = func(action string) {
		if action == "Play" {
			f.state = "STOPPED"
		}
	}
	cast := castTo(t, f, queueOptions{Interval: 1, Repeat: "show"}, 0, photo(t, "a.jpg"), photo(t, "b.jpg"))
	cast.playing(t, 0)
	f.set(func() {
		if !strings.Contains(f.meta, "<upnp:class>object.item.imageItem.photo</upnp:class>") || !strings.Contains(f.meta, ":image/jpeg:DLNA.ORG_OP=01;DLNA.ORG_CI=0;DLNA.ORG_FLAGS=00F0") {
			t.Errorf("described as %s", f.meta)
		}
	})
	for _, i := range []int{1, 0, 1} {
		cast.playing(t, i)
	}
	cast.control(command{Cmd: "slideshow", Interval: 0})
	cast.wait(t, "slideshow off", func(st map[string]any) bool { return st["interval"] == 0 })
	loads := cast.loads()
	time.Sleep(1200 * time.Millisecond)
	if n := cast.loads(); n != loads {
		t.Errorf("the slideshow goes on: %v", f.did())
	}
	shown := cast.status()["index"].(int)
	cast.control(command{Cmd: "slideshow", Interval: 1})
	cast.playing(t, 1-shown)
	if n := count(f.did(), "Stop"); n > 0 {
		t.Errorf("the screen went dark %d times", n)
	}
	cast.noErrors(t)
}

func TestAHeldSlideshow(t *testing.T) {
	cast := castTo(t, newFakeTVRenderer(t), queueOptions{Interval: 1}, 0, photo(t, "a.jpg"), photo(t, "b.jpg"), photo(t, "c.jpg"))
	cast.playing(t, 0)
	cast.control(command{Cmd: "pause"})
	cast.state(t, "PAUSED")
	cast.control(command{Cmd: "next"})
	cast.wait(t, "photo b", func(st map[string]any) bool { return st["index"] == 1 && st["playerState"] == "PAUSED" })
	time.Sleep(1200 * time.Millisecond)
	if st := cast.status(); st["index"] != 1 || st["paused"] != true {
		t.Errorf("went on to %v", st["index"])
	}
	cast.control(command{Cmd: "resume"})
	cast.playing(t, 1)
	cast.playing(t, 2)
	if calls := cast.f.did(); count(calls, "Pause") > 0 || count(calls, "Stop") > 0 {
		t.Errorf("a photo was paused or the screen went dark: %v", calls)
	}
}

func TestAVideoOnARenderer(t *testing.T) {
	f := newFakeTVRenderer(t)
	cast := castTo(t, f, queueOptions{Interval: 1}, 0, queueSource{Source: mediaFile(t, "a.mp4")}, photo(t, "b.jpg"), queueSource{Source: mediaFile(t, "c.mp4")})
	cast.playing(t, 0)
	f.set(func() {
		if !strings.Contains(f.meta, "<upnp:class>object.item.videoItem</upnp:class>") || !strings.Contains(f.meta, ":video/mp4:"+dlnaFeatures) {
			t.Errorf("described as %s", f.meta)
		}
	})
	cast.control(command{Cmd: "seek", Position: 40})
	cast.wait(t, "seek", func(map[string]any) bool { return slices.Contains(f.did(), "Seek 0:00:40") })
	cast.finish(t)
	cast.playing(t, 1)
	cast.playing(t, 2)
	cast.noErrors(t)
}

func TestASlideshowGoesOnPastABadPhoto(t *testing.T) {
	cast := castTo(t, newFakeTVRenderer(t), queueOptions{Interval: 1, Repeat: "show"}, 0, photo(t, "a.jpg"), photo(t, "b.png"))
	for range 4 { // more often than there are items
		n := len(cast.events.errors())
		cast.wait(t, "failed photo", func(map[string]any) bool { return len(cast.events.errors()) > n })
		cast.playing(t, 0)
	}
}

func TestASlideshowSurvivesAGap(t *testing.T) {
	f := newFakeTVRenderer(t)
	cast := castTo(t, f, queueOptions{Interval: 60}, 0, photo(t, "a.jpg"), photo(t, "b.jpg"))
	cast.playing(t, 0)
	f.set(func() { f.hang["GetTransportInfo"] = 3 * startMisses })
	cast.wait(t, "end of the gap", func(map[string]any) bool { return f.has(func() bool { return f.hang["GetTransportInfo"] == 0 }) })
	cast.polled(t, 2)
	cast.playing(t, 0)
}

func TestEditingASlideshow(t *testing.T) {
	a, b, d := photo(t, "a.jpg"), photo(t, "b.jpg"), photo(t, "d.jpg")
	t.Run("down to the photo on screen", func(t *testing.T) {
		cast := castTo(t, newFakeTVRenderer(t), queueOptions{Interval: 1}, 0, a, b)
		cast.playing(t, 0)
		cast.control(command{Cmd: "edit", sources: []queueSource{a}})
		time.Sleep(1200 * time.Millisecond)
		select {
		case <-cast.ended:
			t.Fatalf("ended with %q", cast.code)
		default:
		}
		cast.control(command{Cmd: "edit", sources: []queueSource{a, d}})
		cast.playing(t, 1)
	})
	t.Run("more photos after the last", func(t *testing.T) {
		cast := castTo(t, newFakeTVRenderer(t), queueOptions{Interval: 1}, 1, a, b)
		cast.playing(t, 1)
		time.Sleep(1200 * time.Millisecond)
		cast.control(command{Cmd: "edit", Index: 1, sources: []queueSource{a, b, d}})
		cast.playing(t, 2)
	})
}

func TestThePhotoTimerWaitsForThePhoto(t *testing.T) {
	cast := castTo(t, newFakeTVRenderer(t), queueOptions{Interval: 1}, 0, photo(t, "a.jpg"), photo(t, "b.jpg"), photo(t, "c.jpg"), photo(t, "d.jpg"), photo(t, "e.jpg"))
	cast.playing(t, 0)
	release := cast.holdBack(3)
	cast.control(command{Cmd: "jump", Index: 3})
	cast.wait(t, "converting", func(st map[string]any) bool { return st["phase"] == "converting" })
	for _, c := range []string{"slideshow", "pause", "resume"} {
		cast.control(command{Cmd: c, Interval: 1})
	}
	time.Sleep(1200 * time.Millisecond)
	if i := cast.status()["index"]; i != 3 {
		t.Errorf("went on to %v before the photo was ready", i)
	}
	release()
	cast.playing(t, 3)
	cast.playing(t, 4)
}

func TestNoSongIsGivenAheadOfItsPhoto(t *testing.T) {
	f := newFakeTVRenderer(t)
	cast := castTo(t, f, queueOptions{Interval: 60}, 0, photo(t, "a.jpg"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	cast.polled(t, 2) // the device has named the photo
	cast.control(command{Cmd: "repeat", Repeat: "show"})
	cast.wait(t, "repeat", func(st map[string]any) bool { return st["repeat"] == "show" })
	cast.polled(t, 2)
	if n := count(f.did(), "SetNextAVTransportURI"); n > 0 {
		t.Errorf("the device would go on by itself: %v", f.did())
	}
}

func TestJumpingOnARenderer(t *testing.T) {
	cast := castTo(t, newFakeRenderer(t, "Study", false), queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"))
	cast.playing(t, 0)
	cast.control(command{Cmd: "jump", Index: 9})
	cast.control(command{Cmd: "jump", Index: 2})
	cast.playing(t, 2)
	cast.control(command{Cmd: "jump", Index: 9})
	cast.control(command{Cmd: "jump", Index: -1})
	cast.control(command{Cmd: "seek", Position: 20})
	cast.wait(t, "seek", func(map[string]any) bool { return slices.Contains(cast.f.did(), "Seek 0:00:20") })
	if n := cast.loads(); n != 2 || cast.status()["index"] != 2 {
		t.Errorf("loaded %d times, shows %v", n, cast.status()["index"])
	}
}

func TestAYouTubeLinkAddedToARunningQueue(t *testing.T) {
	cast := castTo(t, newFakeRenderer(t, "Study", false), queueOptions{}, 0, song(t, "a.mp3"))
	a := cast.sources()[0]
	cast.playing(t, 0)
	cast.control(command{Cmd: "edit", sources: []queueSource{a, {Source: youtube}}})
	cast.wait(t, "failed link", func(st map[string]any) bool {
		q := st["queue"].([]map[string]any)
		return len(q) == 2 && q[1]["status"] == "failed" && q[1]["error"] == "unsupportedLink"
	})
	if cast.loads() != 1 || count(cast.f.did(), "Stop") > 0 {
		t.Errorf("the song was interrupted: %v", cast.f.did())
	}
}

func TestTheStartOffsetIsForOneItem(t *testing.T) {
	seeks := func(f *fakeRenderer) (s []string) {
		for _, c := range f.did() {
			if strings.HasPrefix(c, "Seek") {
				s = append(s, c)
			}
		}
		return s
	}
	t.Run("which failed", func(t *testing.T) {
		f := newFakeRenderer(t, "Study", false)
		cast := castTo(t, f, queueOptions{StartAt: 60, Repeat: "show"}, 0, photo(t, "a.jpg"), song(t, "b.mp3"))
		cast.playing(t, 1)
		cast.polled(t, 3)
		if s := seeks(f); len(s) > 0 {
			t.Errorf("another song was moved: %v", s)
		}
	})
	t.Run("which was skipped", func(t *testing.T) {
		f := newFakeRenderer(t, "Study", false)
		f.after = func(action string) {
			if action == "Play" && count(f.calls, "Play") == 1 {
				f.state = "TRANSITIONING"
			}
		}
		cast := castTo(t, f, queueOptions{StartAt: 60}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
		cast.wait(t, "first song", func(map[string]any) bool { return count(f.did(), "Play") == 1 })
		if at := cast.position(); cast.status()["index"] != 0 || at != 60 {
			t.Errorf("a cast moved now goes on with %v at %v", cast.status()["index"], at)
		}
		cast.control(command{Cmd: "next"})
		cast.playing(t, 1)
		cast.polled(t, 3)
		if s := seeks(f); len(s) > 0 {
			t.Errorf("another song was moved: %v", s)
		}
	})
	t.Run("which can't be moved yet", func(t *testing.T) {
		f := newFakeRenderer(t, "Study", false)
		f.refuses["Seek"] = "701"
		f.after = func(string) {
			if count(f.calls, "Seek") == 3 {
				delete(f.refuses, "Seek")
			}
		}
		cast := castTo(t, f, queueOptions{StartAt: 60}, 0, song(t, "a.mp3"))
		cast.wait(t, "start at 1:00", func(map[string]any) bool { return f.has(func() bool { return f.pos == 60 }) })
		cast.at(t, 60)
	})
	t.Run("which can't be moved at all", func(t *testing.T) {
		f := newFakeRenderer(t, "Study", false)
		f.refuses["Seek"] = "701"
		cast := castTo(t, f, queueOptions{StartAt: 60}, 0, song(t, "a.mp3"))
		cast.at(t, 0)
		cast.polled(t, 3)
		if s := seeks(f); len(s) != 5 {
			t.Errorf("tried %d times", len(s))
		}
	})
}

func TestMovingAQueueTwiceBeforeItPlays(t *testing.T) {
	for name, jump := range map[string]bool{"the same song": false, "after a jump": true} {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			from, over, to := newFakeRenderer(t, "Study", false), newFakeRenderer(t, "Hall", false), newFakeRenderer(t, "Kitchen", false)
			over.after = func(action string) {
				if action == "Play" {
					over.state = "TRANSITIONING"
				}
			}
			h, c, events := castClient(t, from.device())
			h.setFound(t.Context(), "upnp", []device{over.device(), to.device()}, nil)
			h.handle(command{Cmd: "queue", Device: "dlna:Study", Items: []commandItem{{Path: song(t, "a.mp3").Source}, {Path: song(t, "b.mp3").Source}}}, c)
			eventually(t, "the song plays", func() bool { return from.playsAt(0) })
			from.set(func() { from.pos = 50 })
			eventually(t, "its position", func() bool { return h.current().status()["position"] == 50.0 })
			h.handle(command{Cmd: "move", Device: "dlna:Hall"}, c)
			eventually(t, "the first move", func() bool { return count(over.did(), "Play") == 1 })
			if jump {
				h.handle(command{Cmd: "next"}, c)
				eventually(t, "the next song", func() bool { return count(over.did(), "Play") == 2 })
			}
			h.handle(command{Cmd: "move", Device: "dlna:Kitchen"}, c)
			eventually(t, "the second move", func() bool { return to.playsAt(map[bool]float64{false: 50, true: 0}[jump]) })
			if i := h.current().status()["index"]; i != map[bool]int{false: 0, true: 1}[jump] || jump && count(to.did(), "Seek") > 0 {
				t.Errorf("item %v, device did %v", i, to.did())
			}
			if n := count(over.did(), "Seek"); n > 0 || len(events.errors()) > 0 {
				t.Errorf("errors %v, did %v", events.errors(), over.did())
			}
		})
	}
}

func TestASeekBeforeTheSongPlaysIsWhereItStarts(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	f.set(func() {
		f.after = func(action string) {
			if action == "Play" {
				f.state = "TRANSITIONING"
			}
		}
	})
	cast.control(command{Cmd: "next"})
	cast.wait(t, "second song", func(map[string]any) bool { return count(f.did(), "Play") == 2 })
	cast.control(command{Cmd: "seek", Position: 30})
	cast.at(t, 30)
	if n := count(f.did(), "Seek"); n > 0 {
		t.Errorf("moved before it plays: %v", f.did())
	}
	f.set(func() { f.after = nil; f.state = "PLAYING" })
	cast.wait(t, "seek", func(map[string]any) bool { return slices.Contains(f.did(), "Seek 0:00:30") })
}

func TestAnUnplayableItemSilencesTheSongBefore(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), photo(t, "b.jpg"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	cast.control(command{Cmd: "next"})
	cast.waitError(t, "unsupportedFile")
	cast.state(t, "IDLE")
	if !f.has(func() bool { return f.state == "STOPPED" }) {
		t.Errorf("the old song goes on: %v", f.did())
	}
}

func TestCommandsWhileAFailedItemIsShown(t *testing.T) {
	for _, name := range []string{"pause", "resume", "slideshow"} {
		cast := castTo(t, newFakeTVRenderer(t), queueOptions{Interval: 60}, 0, photo(t, "b.png"), song(t, "a.mp3"))
		cast.waitError(t, "unsupportedFile")
		cast.control(command{Cmd: name})
		cast.wait(t, "the next item after "+name, func(st map[string]any) bool {
			return st["index"] == 1 && st["playerState"] == map[bool]string{true: "PAUSED", false: "PLAYING"}[name == "pause"]
		})
	}
}

func TestAPausedSongStoppedOnTheDeviceEndsTheCast(t *testing.T) {
	for name, c := range map[string]struct{ length, at float64 }{"a stream": {0, 0}, "near its end": {100, 98}} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			f.duration = c.length
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
			cast.playing(t, 0)
			f.set(func() { f.pos = c.at })
			cast.at(t, c.at)
			cast.control(command{Cmd: "pause"})
			cast.state(t, "PAUSED")
			f.set(func() { f.state = "STOPPED" })
			if code := cast.waitEnd(t); code != "receiverStopped" || cast.loads() != 1 {
				t.Errorf("ended with %q, device did %v", code, f.did())
			}
		})
	}
}

func TestASongPausedBeforeItWasSeenPlaying(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.after = func(action string) {
		if action == "Play" {
			f.state = "PAUSED_PLAYBACK"
		}
	}
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.state(t, "PAUSED")
	f.set(func() { f.state = "STOPPED" })
	if code := cast.waitEnd(t); code != "receiverStopped" {
		t.Errorf("ended with %q, device did %v", code, f.did())
	}
}

func TestTheStateWhileTheNextItemIsPrepared(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"), song(t, "d.mp3"))
	cast.playing(t, 0)
	f.set(func() { f.pos = 70 })
	cast.at(t, 70)
	release := cast.holdBack(3)
	cast.control(command{Cmd: "jump", Index: 3})
	cast.wait(t, "converting", func(st map[string]any) bool { return st["phase"] == "converting" })
	cast.polled(t, 1)
	cast.events.mu.Lock()
	seen := cast.events.b.Len()
	cast.events.mu.Unlock()
	cast.polled(t, 5)
	st := cast.status()
	if at := cast.position(); st["index"] != 3 || at != 0 || st["playerState"] != "BUFFERING" || st["position"] != 0.0 || st["duration"] != 0.0 {
		t.Errorf("the state is that of the old song: %v at %v", st, at)
	}
	cast.events.mu.Lock()
	if n := cast.events.b.Len() - seen; n > 0 {
		t.Errorf("%d bytes of events without a change", n)
	}
	cast.events.mu.Unlock()
	if !cast.has(0) {
		t.Errorf("the old song was interrupted: %v", f.did())
	}
	// A pause is for both, a resume too.
	cast.control(command{Cmd: "pause"})
	cast.wait(t, "pause", func(st map[string]any) bool { return st["paused"] == true })
	cast.polled(t, 1)
	cast.events.mu.Lock()
	cast.events.b.Reset()
	cast.events.mu.Unlock()
	release()
	cast.state(t, "PAUSED")
	cast.events.mu.Lock()
	if strings.Contains(cast.events.b.String(), `"paused":false`) {
		t.Errorf("not shown as paused in between: %s", cast.events.b.String())
	}
	cast.events.mu.Unlock()
	if !f.has(func() bool { return f.state == "PAUSED_PLAYBACK" }) || cast.loads() != 2 {
		t.Errorf("did %v", f.did())
	}
	cast.control(command{Cmd: "resume"})
	cast.playing(t, 3)
}

// Clients would take the index of an item that isn't ready for one that plays.
func TestAnItemIsShownTogetherWithWhatGoesOn(t *testing.T) {
	m := newMediaSession(nil, device{}, asSources("/a.mp3", "/b.mp3"), 0, queueOptions{})
	m.items[0].status, m.phase = "ready", "casting"
	if m.showing(1); m.phase != "converting" {
		t.Errorf("phase %q", m.phase)
	}
	cast := castTo(t, newFakeRenderer(t, "Study", false), queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"))
	cast.playing(t, 0)
	cast.control(command{Cmd: "jump", Index: 2})
	cast.playing(t, 2)
	if !cast.has(2) {
		t.Errorf("shown as playing before the device had it: %v", cast.f.did())
	}
	started := false
	cast.events.mu.Lock()
	defer cast.events.mu.Unlock()
	for line := range strings.Lines(cast.events.b.String()) {
		var e struct {
			Session struct {
				Index              int
				Phase, PlayerState string
			}
		}
		if json.Unmarshal([]byte(line), &e) != nil || e.Session.Index != 2 {
			continue
		}
		playing := e.Session.Phase == "casting" && e.Session.PlayerState == "PLAYING"
		if started = started || playing; !playing && started {
			t.Errorf("playing before it was loaded: %s", cast.events.b.String())
		}
	}
}

func TestAPositionFromBeforeTheChange(t *testing.T) {
	setFor(t, &settleTime, time.Second)
	for name, byHand := range map[string]bool{"by itself": false, "by hand": true} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			cast := castTo(t, f, queueOptions{Repeat: "show"}, 0, song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"))
			cast.playing(t, 0)
			cast.nextKnown(t)
			old := 0
			f.set(func() {
				f.old = func() (float64, float64) {
					if old < 4 {
						old++
						return 90, 89
					}
					return f.duration, f.pos
				}
			})
			if byHand {
				cast.control(command{Cmd: "next"})
			} else {
				f.goOn()
			}
			cast.playing(t, 1)
			cast.wait(t, "new position", func(map[string]any) bool { return f.has(func() bool { return old == 4 }) })
			cast.polled(t, 3)
			if !cast.has(1) || cast.status()["index"] != 1 {
				t.Errorf("shows %v, device did %v", cast.status()["index"], f.did())
			}
			if at := cast.position(); at > 80 {
				t.Errorf("position %v", at)
			}
		})
	}
}

// Samsung TVs do that, and answer nothing for a while when they are asked for
// the position there.
func TestADeviceThatStopsForAMomentBetweenSongs(t *testing.T) {
	setFor(t, &gapTime, time.Second)
	f := newFakeRenderer(t, "TV", false)
	f.diesNearEnd = true
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.nextKnown(t)
	f.set(func() { f.pos = 96 })
	cast.at(t, 96)
	cast.wait(t, "end of the song", func(map[string]any) bool { at := cast.position(); return at > 97 })
	f.set(func() { f.pos = 98 })
	cast.polled(t, 2)
	f.set(func() { f.state = "STOPPED" })
	cast.polled(t, 3)
	f.goOn()
	cast.playing(t, 1)
	if n := cast.loads(); n != 1 {
		t.Errorf("the next song was loaded on top: %v", f.did())
	}
	if f.has(func() bool { return f.lost["GetPositionInfo"] > 0 }) {
		t.Error("asked for the position near the end")
	}
}

func TestADeviceThatForgetsTheNextSong(t *testing.T) {
	setFor(t, &gapTime, 50*time.Millisecond)
	f := newFakeRenderer(t, "TV", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.nextKnown(t)
	f.set(func() { f.next = "" })
	cast.finish(t)
	cast.playing(t, 1)
	if n := cast.loads(); n != 2 {
		t.Errorf("did %v", f.did())
	}
}

// An empty next address stops some devices, so they keep the song that was
// removed and are stopped when they get to it.
func TestTheNextSongIsRemovedFromTheQueue(t *testing.T) {
	f := newFakeRenderer(t, "Receiver", false)
	f.emptyNextStops = true
	a, b := song(t, "a.mp3"), song(t, "b.mp3")
	cast := castTo(t, f, queueOptions{}, 0, a, b)
	cast.playing(t, 0)
	cast.nextKnown(t)
	cast.control(command{Cmd: "edit", sources: []queueSource{a}})
	cast.wait(t, "new queue", func(st map[string]any) bool { return len(st["queue"].([]map[string]any)) == 1 })
	cast.polled(t, 2)
	if !cast.has(0) || count(f.did(), "SetNextAVTransportURI") != 1 {
		t.Errorf("the song was interrupted: %v", f.did())
	}
	// The same with another song before it, so that the cast goes on after it.
	cast.control(command{Cmd: "edit", Index: 1, sources: []queueSource{song(t, "c.mp3"), a}})
	cast.wait(t, "new queue", func(st map[string]any) bool { return st["index"] == 1 })
	cast.finish(t)
	cast.state(t, "IDLE")
	if !f.has(func() bool { return f.state == "STOPPED" }) || cast.loads() != 1 {
		t.Errorf("the removed song plays: %v", f.did())
	}
}

func TestAnotherSongFollowsThanTheDeviceWasTold(t *testing.T) {
	f := newFakeRenderer(t, "Receiver", false)
	a, b, c := song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3")
	cast := castTo(t, f, queueOptions{}, 0, a, b)
	cast.playing(t, 0)
	cast.nextKnown(t)
	f.set(func() { f.hang["SetNextAVTransportURI"] = 1 << 30 })
	cast.control(command{Cmd: "edit", sources: []queueSource{a, c}})
	cast.wait(t, "new queue", func(st map[string]any) bool { return st["queue"].([]map[string]any)[1]["source"] == c.Source })
	cast.prepared(t, 1)
	cast.finish(t)
	cast.playing(t, 1)
	if !cast.has(1) {
		t.Errorf("the removed song plays: %v", f.did())
	}
}

// What the device got to play after a song stays with it when that is skipped.
func TestASongFromBeforeAJumpIsStopped(t *testing.T) {
	f := newFakeRenderer(t, "Receiver", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"))
	cast.playing(t, 0)
	cast.nextKnown(t)
	f.mu.Lock()
	b := f.next
	f.mu.Unlock()
	cast.control(command{Cmd: "jump", Index: 2})
	cast.playing(t, 2)
	cast.polled(t, 2)
	f.set(func() { f.next = b })
	cast.finish(t)
	cast.state(t, "IDLE")
	if !f.has(func() bool { return f.state == "STOPPED" }) {
		t.Errorf("a song from before goes on: %v", f.did())
	}
}

func TestAChangeOfSongsThatIsSeenLate(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.nextKnown(t)
	f.set(func() { f.staleURI, f.staleMedia, f.pos = f.uri, true, 99 })
	cast.at(t, 99)
	f.set(func() { f.uri, f.next, f.pos, f.duration = f.next, "", 5, 200 })
	cast.playing(t, 1)
	cast.at(t, 5)
}

func TestASongMovedBackToItsStartOnTheDevice(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.nextKnown(t)
	f.set(func() { f.pos = 98 })
	cast.at(t, 98)
	f.set(func() { f.pos = 0 })
	cast.at(t, 0)
	cast.polled(t, 2)
	if i := cast.status()["index"]; i != 0 {
		t.Errorf("shows item %v", i)
	}
}

// Devices guess the length of songs with a varying bit rate, often too long.
func TestASongThatIsShorterThanTheDeviceThinks(t *testing.T) {
	file := wavFile(t, "a.wav", 90)
	f := newFakeRenderer(t, "Study", false)
	f.sink += ",http-get:*:audio/wav:*"
	f.refuses["SetNextAVTransportURI"] = "401"
	cast := castTo(t, f, queueOptions{}, 0, queueSource{Source: file}, song(t, "b.mp3"))
	cast.playing(t, 0)
	f.set(func() { f.pos = 89 })
	cast.at(t, 89)
	f.set(func() { f.state = "STOPPED" })
	cast.playing(t, 1)
}

func TestRepeatingAnItemTheDeviceRefuses(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	first := ""
	f.loads = func(uri string) string {
		if first == "" {
			first = uri
		}
		if uri == first {
			return "716"
		}
		return ""
	}
	castTo(t, f, queueOptions{Repeat: "item"}, 0, song(t, "a.mp3"), song(t, "b.mp3")).playing(t, 1)
}

// LinkPlay devices do that, once.
func TestASongThatStartsWhereTheLastSeekWent(t *testing.T) {
	f := newFakeRenderer(t, "WiiM", false)
	f.seekSticks = true
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.control(command{Cmd: "seek", Position: 60})
	cast.at(t, 60)
	cast.control(command{Cmd: "next"})
	cast.playing(t, 1)
	cast.wait(t, "start of the song", func(map[string]any) bool { return f.has(func() bool { return f.pos == 0 }) })
	cast.at(t, 0)
}

func TestThePositionAfterASeek(t *testing.T) {
	setFor(t, &settleTime, time.Second)
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	old := 0
	f.set(func() {
		f.old = func() (float64, float64) {
			if old < 4 {
				old++
				return 100, 0
			}
			return 100, f.pos
		}
	})
	cast.control(command{Cmd: "seek", Position: 50})
	cast.at(t, 50)
	cast.wait(t, "answers", func(map[string]any) bool {
		if at := cast.position(); at < 49 {
			t.Fatalf("back at %v", at)
		}
		return f.has(func() bool { return old == 4 })
	})
}

func TestCommandsInANetworkGapAreNotLost(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	f.set(func() { f.hang["Seek"], f.hang["Pause"] = 1, 1 })
	cast.control(command{Cmd: "seek", Position: 40})
	cast.control(command{Cmd: "pause"})
	cast.state(t, "PAUSED")
	cast.at(t, 40)
	// A pause for a song that isn't there yet comes after it.
	f.set(func() { f.hang["SetAVTransportURI"] = 2 })
	cast.control(command{Cmd: "next"})
	cast.wait(t, "lost address", func(map[string]any) bool { return f.has(func() bool { return f.lost["SetAVTransportURI"] > 0 }) })
	cast.control(command{Cmd: "pause"})
	cast.wait(t, "the second song paused", func(st map[string]any) bool { return st["index"] == 1 && st["playerState"] == "PAUSED" })
	if !f.has(func() bool { return f.state == "PAUSED_PLAYBACK" }) {
		t.Errorf("it plays: %v", f.did())
	}
	cast.noErrors(t)
}

// The files of a song have to stay while the device can still ask for them.
func TestTheFilesOfWhatPlaysStay(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	var q []queueSource
	for _, n := range []string{"a.mp3", "b.mp3", "c.mp3", "d.mp3", "e.mp3", "f.mp3"} {
		q = append(q, song(t, n))
	}
	cast := castTo(t, f, queueOptions{}, 0, q...)
	cast.playing(t, 0)
	cast.nextKnown(t)
	converted := []string{filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")}
	cast.mu.Lock()
	for i, file := range converted {
		os.WriteFile(file, nil, 0o600)
		cast.items[i].files = []string{file}
	}
	cast.mu.Unlock()
	there := func(want ...bool) {
		t.Helper()
		for i, file := range converted {
			if _, err := os.Stat(file); (err == nil) != want[i] {
				t.Errorf("file %d: %v", i, err)
			}
		}
	}
	// An edit drops the next song, which the device still has.
	cast.control(command{Cmd: "edit", sources: append(q[:1:1], q[2:]...)})
	cast.wait(t, "edit", func(st map[string]any) bool { return len(st["queue"].([]map[string]any)) == 5 })
	there(true, true)
	release := cast.holdBack(4)
	cast.control(command{Cmd: "jump", Index: 4})
	cast.wait(t, "converting", func(st map[string]any) bool { return st["phase"] == "converting" })
	cast.polled(t, 1)
	there(true, true)
	release()
	cast.playing(t, 4)
	cast.wait(t, "cleanup", func(map[string]any) bool { _, err := os.Stat(converted[0]); return err != nil })
	there(false, false)
}

// Needs -race: an item is prepared again while the device still plays it.
func TestAnItemIsPreparedAgainWhileItPlays(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	it := cast.items[0]
	cast.prepared(t, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			cast.prepare(t.Context(), it)
		}
	}()
	cast.polled(t, 10)
	<-done
	cast.server().note(path.Base(it.media.url), true)
	f.set(func() { f.state = "STOPPED" })
	cast.playing(t, 1)
}

func TestHowOftenTheDeviceIsAsked(t *testing.T) {
	l := &rendererLoop{m: newMediaSession(nil, device{}, asSources("/a.mp3"), 0, queueOptions{})}
	check := func(what string, want time.Duration) {
		t.Helper()
		if got := l.every(); got != want {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	check("nothing plays", 3*rendererPoll)
	l.playing = &given{}
	check("a song starts", rendererPoll/3)
	l.started = true
	check("it plays", rendererPoll)
	l.m.st.PlayerState = "PAUSED"
	check("it is paused", 3*rendererPoll)
	l.misses = 1
	check("the device didn't answer", rendererPoll)
}

// Converting a film takes minutes, for nothing on a speaker.
func TestAFilmIsntConvertedForASpeaker(t *testing.T) {
	isolate(t)
	file := filepath.Join(t.TempDir(), "a.mkv")
	if err := runGst(t.Context(), "videotestsrc num-buffers=5 ! jpegenc ! matroskamux ! filesink name=sink",
		map[string]map[string]string{"sink": {"location": file}}, nil); err != nil {
		t.Skip("needs GStreamer with jpegenc and matroskamux: ", err)
	}
	m := newMediaSession(newHelper(), device{Name: "Study"}, asSources(file), 0, queueOptions{ConvertVideos: true})
	m.renderer = &renderer{sink: []string{"audio/mpeg"}}
	if _, _, err := m.prepareVideo(t.Context(), m.items[0]); err == nil || len(m.items[0].files) > 0 {
		t.Errorf("prepared %v, %v", m.items[0].files, err)
	}
}

func TestADeviceThatNamesAnOldAddressAfterAJump(t *testing.T) {
	setFor(t, &repeatTime, 50*time.Millisecond)
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	f.set(func() { f.staleURI = f.uri })
	cast.control(command{Cmd: "next"})
	cast.playing(t, 1)
	cast.noErrors(t)
}
