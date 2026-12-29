package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// Orders that get lost, aren't answered or are refused for a moment.

// never is for an order that is followed but not answered.
func never(t *testing.T) chan struct{} {
	c := make(chan struct{})
	t.Cleanup(func() { close(c) })
	return c
}

func (c *rendererCast) seen() string {
	c.events.mu.Lock()
	defer c.events.mu.Unlock()
	return c.events.b.String()
}

func (c *rendererCast) lastEvent() string {
	lines := strings.Split(strings.TrimSpace(c.seen()), "\n")
	return lines[len(lines)-1]
}

func (c *rendererCast) did(t *testing.T, action string, times int) {
	t.Helper()
	c.wait(t, action, func(map[string]any) bool { return count(c.f.did(), action) >= times })
}

func (c *rendererCast) paused(t *testing.T) {
	t.Helper()
	c.wait(t, "pause", func(st map[string]any) bool { return st["paused"] == true })
}

func (c *rendererCast) missed(t *testing.T) {
	t.Helper()
	c.wait(t, "command the device missed", func(map[string]any) bool {
		c.orders.mu.Lock()
		defer c.orders.mu.Unlock()
		return len(c.orders.missed) == 1
	})
}

// startsOrFails waits for either, so a failure shows at once.
func (c *rendererCast) startsOrFails(t *testing.T, index int) {
	t.Helper()
	c.wait(t, "start or error", func(st map[string]any) bool {
		return len(c.events.errors()) > 0 || st["index"] == index && st["playerState"] == "PLAYING"
	})
	c.noErrors(t)
}

// Each would hold up the next one for half a minute, and a seek would jump back.
func TestAnUnansweredOrderIsNotRepeated(t *testing.T) {
	setFor(t, &orderTimeout, 100*time.Millisecond)
	for name, c := range map[string]struct {
		opts   queueOptions
		send   command
		action string
	}{
		"seek":          {send: command{Cmd: "seek", Position: 40}, action: "Seek"},
		"pause":         {send: command{Cmd: "pause"}, action: "Pause"},
		"the next song": {send: command{Cmd: "slideshow"}, action: "SetNextAVTransportURI"},
		"the start":     {opts: queueOptions{StartAt: 60}, send: command{Cmd: "slideshow"}, action: "Seek"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "TV", false)
			f.late[c.action] = never(t)
			cast := castTo(t, f, c.opts, 0, song(t, "a.mp3"), song(t, "b.mp3"))
			cast.playing(t, 0)
			cast.control(c.send)
			cast.did(t, c.action, 1)
			cast.polled(t, 5)
			if n := count(f.did(), c.action); n != 1 {
				t.Errorf("sent %d times: %v", n, f.did())
			}
			if name == "pause" {
				cast.state(t, "PAUSED")
			}
		})
	}
}

func TestALostStopIsRepeated(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), photo(t, "b.jpg"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	f.set(func() { f.hang["Stop"] = 1 })
	cast.control(command{Cmd: "next"})
	cast.waitError(t, "unsupportedFile")
	cast.state(t, "IDLE")
	cast.wait(t, "silence", func(map[string]any) bool { return f.has(func() bool { return f.state == "STOPPED" }) })
	cast.polled(t, 2)
	if n := count(f.did(), "Stop"); n != 1 {
		t.Errorf("stopped %d times: %v", n, f.did())
	}
}

func TestTheOldSongIsNotTakenForTheNewOne(t *testing.T) {
	for name, c := range map[string]struct {
		next   queueSource
		hidden bool
	}{
		"song":                             {next: song(t, "b.mp3")},
		"photo":                            {next: photo(t, "b.jpg")},
		"song on a device that names none": {next: song(t, "b.mp3"), hidden: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTVRenderer(t)
			f.goesOnWithOld, f.hideURI = true, c.hidden
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), c.next)
			cast.playing(t, 0)
			cast.prepared(t, 1)
			cast.control(command{Cmd: "pause"})
			cast.state(t, "PAUSED")
			f.set(func() { f.hang["Stop"] = 3 })
			cast.control(command{Cmd: "next"})
			cast.wait(t, "the new item on the device", func(map[string]any) bool { return cast.has(1) })
			cast.polled(t, 3)
			if n := count(f.did(), "Play"); n != 2 || !cast.has(1) {
				t.Errorf("the old song went on: %v", f.did())
			}
		})
	}
}

// Some take a new address only while they are stopped.
func TestALostStopAfterARefusedAddress(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.goesOnWithOld = true
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	cast.control(command{Cmd: "pause"})
	cast.state(t, "PAUSED")
	f.set(func() {
		f.refuses["Stop"] = "701"
		f.loads = func(string) string {
			if _, first := f.refuses["Stop"]; first {
				delete(f.refuses, "Stop")
				f.hang["Stop"] = 1
				return "701"
			}
			return ""
		}
	})
	cast.control(command{Cmd: "next"})
	cast.playing(t, 1)
	if !cast.has(1) {
		t.Errorf("the old song goes on: %v", f.did())
	}
}

// Such a stop would otherwise be left out before the next item.
func TestAnItemThatStartsAfterALostOrderIsStopped(t *testing.T) {
	setFor(t, &orderTimeout, 100*time.Millisecond)
	f := newFakeRenderer(t, "Study", false)
	f.goesOnWithOld = true
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	answer := make(chan struct{})
	f.set(func() { f.late["Play"] = answer })
	cast.control(command{Cmd: "jump", Index: 1})
	cast.did(t, "Play", 2)
	cast.control(command{Cmd: "jump", Index: 2}) // before the device is asked what it does
	cast.did(t, "Stop", 2)
	f.set(func() { delete(f.late, "Play") })
	close(answer)
	cast.playing(t, 2)
	if !cast.has(2) {
		t.Errorf("did %v", f.did())
	}
}

func TestAHeldSongIsShownAsPaused(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.after = func(action string) {
		if action == "Play" {
			f.state = "TRANSITIONING"
		}
	}
	cast := castTo(t, f, queueOptions{StartAt: 60}, 0, song(t, "a.mp3"))
	cast.did(t, "Play", 1)
	cast.control(command{Cmd: "pause"})
	cast.paused(t)
	f.set(func() { f.after, f.state = nil, "PLAYING" })
	cast.state(t, "PAUSED")
	cast.polled(t, 2)
	if e := cast.lastEvent(); !strings.Contains(e, `"playerState":"PAUSED"`) {
		t.Errorf("clients were told %s", e)
	}
}

func TestAPauseThatIsRefusedRightAfterTheStart(t *testing.T) {
	for name, c := range map[string]struct{ refusals, pauses int }{"at first": {2, 3}, "always": {1 << 30, 5}} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "TV", false)
			f.refuses["Pause"] = "701"
			f.after = func(action string) {
				if action == "Play" {
					f.state = "TRANSITIONING"
				}
				if count(f.calls, "Pause") == c.refusals {
					delete(f.refuses, "Pause")
				}
			}
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
			cast.did(t, "Play", 1)
			cast.control(command{Cmd: "pause"})
			cast.paused(t)
			f.set(func() { f.state = "PLAYING" })
			cast.did(t, "Pause", c.pauses)
			cast.polled(t, 3)
			if n := count(f.did(), "Pause"); n != c.pauses || cast.status()["paused"] != (name == "at first") {
				t.Errorf("%d tries, state %v", n, cast.status()["playerState"])
			}
			if e, want := cast.lastEvent(), fmt.Sprintf(`"paused":%v`, name == "at first"); !strings.Contains(e, want) {
				t.Errorf("clients were told %s, want %s", e, want)
			}
		})
	}
}

// It was paused on the device before the pause of a client got through.
func TestAHeldSongThatIsPausedAlready(t *testing.T) {
	f := newFakeRenderer(t, "TV", false)
	f.after = func(action string) {
		if action == "Play" {
			f.state = "TRANSITIONING"
		}
	}
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.did(t, "Play", 1)
	cast.control(command{Cmd: "pause"})
	cast.paused(t)
	f.set(func() { f.state = "PAUSED_PLAYBACK" })
	cast.state(t, "PAUSED")
	cast.wait(t, "end of the pause that waited", func(map[string]any) bool { return !cast.hold.Load() })
	f.set(func() { f.state = "PLAYING" }) // by somebody there
	cast.state(t, "PLAYING")
	cast.polled(t, 3)
	if n := count(f.did(), "Pause"); n > 0 {
		t.Errorf("paused again: %v", f.did())
	}
}

// Some name the state of the song before for a moment.
func TestAHeldSongAfterAPausedOne(t *testing.T) {
	setFor(t, &settleTime, 300*time.Millisecond)
	f := newFakeRenderer(t, "TV", false)
	f.hideURI = true
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	release := cast.holdBack(1)
	cast.control(command{Cmd: "next"})
	cast.converting(t)
	cast.control(command{Cmd: "pause"})
	cast.paused(t)
	pauses, asked := count(f.did(), "Pause"), 0
	f.set(func() {
		f.after = func(action string) {
			switch {
			case action == "Play":
				f.state = "PAUSED_PLAYBACK"
			case action == "GetTransportInfo" && count(f.calls, "Play") == 2:
				if asked++; asked == 2 {
					f.state = "PLAYING"
				}
			}
		}
	})
	release()
	cast.did(t, "Pause", pauses+1)
	cast.state(t, "PAUSED")
}

func TestAPauseWhileTheNextSongIsPrepared(t *testing.T) {
	for name, state := range map[string]string{"the old one ended": "STOPPED", "the old one plays on": "PLAYING"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"), song(t, "d.mp3"))
			cast.playing(t, 0)
			release := cast.holdBack(3)
			cast.control(command{Cmd: "jump", Index: 3})
			cast.converting(t)
			f.set(func() { f.state, f.next, f.refuses["Pause"] = state, "", "701" })
			cast.polled(t, 2)
			if state == "STOPPED" {
				cast.control(command{Cmd: "pause"})
				cast.paused(t)
				cast.control(command{Cmd: "resume"})
				cast.wait(t, "resume", func(st map[string]any) bool { return st["paused"] == false })
				if n := count(f.did(), "Play"); n != 1 {
					t.Errorf("the old song plays again: %v", f.did())
				}
			}
			cast.control(command{Cmd: "pause"})
			cast.paused(t)
			f.set(func() { delete(f.refuses, "Pause") })
			release()
			cast.state(t, "PAUSED")
			if st := cast.status(); st["index"] != 3 || !f.has(func() bool { return f.state == "PAUSED_PLAYBACK" }) {
				t.Errorf("state %v, device did %v", st, f.did())
			}
		})
	}
}

func TestAMissedPauseIsForItsSong(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	f.set(func() { f.hangup = true })
	cast.control(command{Cmd: "pause"})
	cast.missed(t)
	cast.control(command{Cmd: "next"})
	cast.shows(t, 1)
	f.set(func() { f.hangup = false })
	cast.playing(t, 1)
	cast.polled(t, 3)
	if n := count(f.did(), "Pause"); n > 0 {
		t.Errorf("the next song was paused: %v", f.did())
	}
}

// The device has got nothing of such a pause yet.
func TestAMoveTakesAPauseForASongThatIsPrepared(t *testing.T) {
	isolate(t)
	from, to := newFakeRenderer(t, "Study", false), newFakeRenderer(t, "Kitchen", false)
	h, c, _ := castClient(t, from.device())
	h.setFound(t.Context(), "upnp", []device{from.device(), to.device()}, nil)
	h.handle(command{Cmd: "queue", Device: "dlna:Study", Items: []commandItem{{Path: song(t, "a.mp3").Source}, {Path: song(t, "b.mp3").Source}}}, c)
	eventually(t, "plays", func() bool { return from.playsAt(0) })
	cast := &rendererCast{mediaSession: h.current().(*mediaSession)}
	queue := func(i int) any { return cast.status()["queue"].([]map[string]any)[i]["status"] }
	eventually(t, "second song", func() bool { return queue(1) == "ready" })
	cast.holdBack(1)
	h.handle(command{Cmd: "next"}, c)
	eventually(t, "skip", func() bool { return cast.status()["index"] == 1 })
	h.handle(command{Cmd: "pause"}, c)
	eventually(t, "pause", func() bool { return cast.status()["paused"] == true })
	h.handle(command{Cmd: "move", Device: "dlna:Kitchen"}, c)
	eventually(t, "pause on the other device", func() bool {
		st := h.current().status()
		return st["device"] == "dlna:Kitchen" && st["index"] == 1 && st["playerState"] == "PAUSED" && to.has(func() bool { return to.state == "PAUSED_PLAYBACK" })
	})
}

func TestAMissedSeekIsForItsSong(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.nextKnown(t)
	f.set(func() { f.hangup = true })
	cast.control(command{Cmd: "seek", Position: 40})
	cast.missed(t)
	f.goOn()
	f.set(func() { f.hangup = false })
	cast.playing(t, 1)
	cast.polled(t, 3)
	if n := count(f.did(), "Seek"); n > 0 {
		t.Errorf("the next song was moved: %v", f.did())
	}
}

func TestAMissedPauseSurvivesWhatChangesNothing(t *testing.T) {
	for name, waits := range map[string][]command{
		"a jump past the end":   {{Cmd: "jump", Index: 99}},
		"steps that cancel out": {{Cmd: "next"}, {Cmd: "previous"}},
	} {
		o := newOrders()
		o.miss(command{Cmd: "pause"})
		for _, c := range waits {
			o.add(c, 3)
		}
		for _, ok := o.take(); ok; _, ok = o.take() {
		}
		o.again(func(command, refusal) bool { return true })
		if c, _ := o.take(); c.Cmd != "pause" {
			t.Errorf("%s dropped it", name)
		}
	}
}

// loadsAfter makes the device load after an action, for so many questions, and
// refuse others meanwhile.
func (f *fakeRenderer) loadsAfter(action string, questions int, refuses ...string) {
	f.set(func() {
		left := 0
		f.after = func(did string) {
			switch {
			case did == action && f.refuses[did] == "":
				left, f.state = questions, "TRANSITIONING"
				for _, r := range refuses {
					f.refuses[r] = "701"
				}
			case did == "GetTransportInfo" && left > 0:
				if left--; left == 0 {
					f.state = "PLAYING"
					for _, r := range refuses {
						delete(f.refuses, r)
					}
				}
			}
		}
	})
}

// The device takes longer to load than a command is tried.
func TestWhatADeviceRefusesWhileItLoadsIsDoneLater(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	cast.control(command{Cmd: "pause"})
	cast.state(t, "PAUSED")
	f.loadsAfter("Play", 3*maxRefusals, "Pause", "Seek")
	cast.control(command{Cmd: "resume"})
	cast.did(t, "Play", 2)
	cast.control(command{Cmd: "pause"})
	cast.control(command{Cmd: "seek", Position: 19})
	cast.wait(t, "pause and seek on the device", func(st map[string]any) bool {
		return st["playerState"] == "PAUSED" && st["paused"] == true && f.has(func() bool { return f.state == "PAUSED_PLAYBACK" && f.pos == 19 })
	})
	cast.polled(t, 5)
	if did := f.did(); count(did, "Pause") != 3 || count(did, "Seek") != 2 {
		t.Errorf("asked while it was loading, or again after it followed: %v", did)
	}
}

func TestAResumeThatIsRefusedWhileTheDeviceLoads(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	cast.control(command{Cmd: "pause"})
	cast.state(t, "PAUSED")
	f.set(func() { f.state, f.refuses["Play"] = "TRANSITIONING", "701" })
	cast.control(command{Cmd: "resume"})
	cast.did(t, "Play", 2)
	cast.polled(t, 2*maxRefusals)
	f.set(func() { f.state = "PAUSED_PLAYBACK"; delete(f.refuses, "Play") })
	cast.wait(t, "resume", func(st map[string]any) bool { return st["playerState"] == "PLAYING" && st["paused"] == false })
	if n := count(f.did(), "Play"); n != 3 {
		t.Errorf("sent %d times: %v", n, f.did())
	}
}

func TestADeviceThatRefusesForGoodIsNotAskedForever(t *testing.T) {
	for name, c := range map[string]struct {
		cmd          command
		action, code string
		times        int
	}{
		"a pause it may take later": {command{Cmd: "pause"}, "Pause", "701", maxRefusals},
		"a seek it may take later":  {command{Cmd: "seek", Position: 40}, "Seek", "705", maxRefusals},
		"a pause it can't follow":   {command{Cmd: "pause"}, "Pause", "401", 1},
		"a seek it can't follow":    {command{Cmd: "seek", Position: 40}, "Seek", "710", 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
			cast.playing(t, 0)
			f.set(func() { f.refuses[c.action] = c.code })
			cast.control(c.cmd)
			cast.did(t, c.action, c.times)
			cast.polled(t, 5)
			if n := count(f.did(), c.action); n != c.times {
				t.Errorf("asked %d times, want %d", n, c.times)
			}
			if st := cast.status(); st["playerState"] != "PLAYING" || st["paused"] != false {
				t.Errorf("shown as %v, paused %v", st["playerState"], st["paused"])
			}
		})
	}
}

func TestAResumeWinsOverARefusedPause(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	f.set(func() { f.state, f.refuses["Pause"] = "TRANSITIONING", "701" })
	cast.state(t, "BUFFERING")
	cast.control(command{Cmd: "pause"})
	cast.missed(t)
	cast.control(command{Cmd: "resume"})
	cast.did(t, "Play", 2)
	f.set(func() { delete(f.refuses, "Pause") })
	cast.state(t, "PLAYING")
	cast.polled(t, 5)
	if n := count(f.did(), "Pause"); n != 1 {
		t.Errorf("paused after the resume: %v", f.did())
	}
}

// Somebody pauses and resumes on the device after it refused the pause.
func TestAResumeOnTheDeviceWinsOverARefusedPause(t *testing.T) {
	for name, state := range map[string]string{"while it loads": "TRANSITIONING", "while it is paused": "PAUSED_PLAYBACK"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
			cast.playing(t, 0)
			f.set(func() { f.state, f.refuses["Pause"] = state, "701" })
			cast.state(t, playerStates[state])
			cast.control(command{Cmd: "pause"})
			cast.did(t, "Pause", 1)
			if state == "TRANSITIONING" {
				cast.missed(t)
				f.set(func() { f.state = "PAUSED_PLAYBACK" })
				cast.state(t, "PAUSED")
				cast.wait(t, "end of the pause that waited", func(map[string]any) bool {
					cast.orders.mu.Lock()
					defer cast.orders.mu.Unlock()
					return len(cast.orders.missed) == 0
				})
			}
			f.set(func() { f.state = "PLAYING"; delete(f.refuses, "Pause") })
			cast.state(t, "PLAYING")
			cast.polled(t, 5)
			if n := count(f.did(), "Pause"); n != 1 {
				t.Errorf("paused again: %v", f.did())
			}
		})
	}
}

// Some go on naming the old state for a moment.
func TestARefusedCommandWhileTheDeviceNamesTheOldState(t *testing.T) {
	setFor(t, &settleTime, time.Minute)
	for name, c := range map[string]struct {
		before        []string
		cmd           string
		action, other string
		old, now      string
		want          string
	}{
		"a pause after a resume": {[]string{"pause", "resume"}, "pause", "Pause", "Play", "PAUSED_PLAYBACK", "PLAYING", "PAUSED"},
		"a resume after a pause": {[]string{"pause"}, "resume", "Play", "Pause", "PLAYING", "PAUSED_PLAYBACK", "PLAYING"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
			cast.playing(t, 0)
			for i, cmd := range c.before {
				if i == len(c.before)-1 {
					f.set(func() {
						f.refuses[c.action] = "701"
						f.after = func(action string) {
							if action == c.other {
								f.state = c.old
							}
						}
					})
				}
				cast.control(command{Cmd: cmd})
				cast.did(t, map[string]string{"pause": "Pause", "resume": "Play"}[cmd], 1+i)
			}
			cast.polled(t, 3)
			cast.state(t, playerStates[c.old])
			tries := count(f.did(), c.action)
			cast.control(command{Cmd: c.cmd})
			cast.did(t, c.action, tries+1)
			cast.polled(t, 2*maxRefusals)
			f.set(func() { f.after, f.state = nil, c.now; delete(f.refuses, c.action) })
			cast.did(t, c.action, tries+2)
			cast.state(t, c.want)
			cast.polled(t, 5)
			if n := count(f.did(), c.action); n != tries+2 || !f.has(func() bool { return playerStates[f.state] == c.want }) {
				t.Errorf("did %v", f.did())
			}
		})
	}
}

// Somebody pauses on the device right after it followed a resume, and resumes.
func TestAPauseOfADeviceThatWasPausedAfterItFollowed(t *testing.T) {
	setFor(t, &settleTime, time.Minute)
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	cast.control(command{Cmd: "pause"})
	cast.state(t, "PAUSED")
	cast.control(command{Cmd: "resume"})
	cast.did(t, "Play", 2)
	cast.polled(t, 3)
	f.set(func() { f.state, f.refuses["Pause"] = "PAUSED_PLAYBACK", "701" })
	cast.state(t, "PAUSED")
	cast.control(command{Cmd: "pause"})
	cast.did(t, "Pause", 2)
	f.set(func() { f.state = "PLAYING"; delete(f.refuses, "Pause") })
	cast.state(t, "PLAYING")
	cast.polled(t, 5)
	if n := count(f.did(), "Pause"); n != 2 {
		t.Errorf("paused again: %v", f.did())
	}
}

// Somebody resumes on the device after a client paused it twice.
func TestASecondPauseThatIsRefusedIsNotKept(t *testing.T) {
	setFor(t, &settleTime, time.Minute)
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	cast.control(command{Cmd: "pause"})
	cast.state(t, "PAUSED")
	f.set(func() { f.refuses["Pause"] = "701" })
	cast.control(command{Cmd: "pause"})
	cast.did(t, "Pause", 2)
	f.set(func() { f.state = "PLAYING"; delete(f.refuses, "Pause") })
	cast.state(t, "PLAYING")
	cast.polled(t, 5)
	if n := count(f.did(), "Pause"); n != 2 {
		t.Errorf("paused again: %v", f.did())
	}
}

// It says that it plays, and refuses for longer than quick repeats would last.
func TestADeviceThatRefusesForAWhile(t *testing.T) {
	setFor(t, &rendererPoll, 600*time.Millisecond)
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	until := time.Now().Add(1500 * time.Millisecond)
	f.set(func() {
		f.refuses["Pause"], f.refuses["Seek"] = "701", "701"
		f.after = func(string) {
			if time.Now().After(until) {
				delete(f.refuses, "Pause")
				delete(f.refuses, "Seek")
			}
		}
	})
	cast.control(command{Cmd: "pause"})
	cast.control(command{Cmd: "seek", Position: 19})
	cast.wait(t, "pause and seek on the device", func(map[string]any) bool {
		return f.has(func() bool { return f.state == "PAUSED_PLAYBACK" && f.pos == 19 })
	})
}

// Most take it a moment later. No question follows the first one here.
func TestARefusedPauseIsRepeatedSoon(t *testing.T) {
	setFor(t, &rendererPoll, time.Hour)
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	f.set(func() {
		f.refuses["Pause"] = "701"
		f.after = func(action string) {
			if action == "Pause" {
				delete(f.refuses, "Pause")
			}
		}
	})
	cast.control(command{Cmd: "pause"})
	cast.state(t, "PAUSED")
}

func TestAStoppedDeviceIsAskedAgain(t *testing.T) {
	f := newFakeRenderer(t, "TV", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	asked := 0
	f.set(func() {
		f.after = func(action string) {
			switch {
			case action == "Seek":
				f.state = "STOPPED"
			case action == "GetTransportInfo" && f.state == "STOPPED":
				if asked++; asked == 1 {
					f.state = "PLAYING"
				}
			}
		}
	})
	cast.control(command{Cmd: "seek", Position: 40})
	cast.at(t, 40)
	cast.wait(t, "stop", func(map[string]any) bool { return f.has(func() bool { return asked == 1 }) })
	cast.polled(t, 3)
	select {
	case <-cast.ended:
		t.Errorf("ended with %q", cast.code)
	default:
	}
}

func TestADeviceThatIsLockedForAMoment(t *testing.T) {
	f := newFakeRenderer(t, "TV", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	tries := 0
	f.set(func() {
		f.loads = func(string) string {
			if tries++; tries < 12 {
				return "705"
			}
			return ""
		}
	})
	cast.control(command{Cmd: "next"})
	cast.startsOrFails(t, 1)
	cast.mu.Lock()
	defer cast.mu.Unlock()
	if err := cast.items[1].refused; err != nil {
		t.Errorf("given up after a moment: %v", err)
	}
}

// A song can have broken off the last time it was played.
func TestALinkThatBrokeOffBefore(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	cast.mu.Lock()
	b := cast.items[1].media.url
	cast.mu.Unlock()
	cast.server().note(strings.TrimPrefix(b, cast.server().url("")), true)
	asked := 0
	f.set(func() {
		f.deaf = true // it takes a while until it fetches the song again
		f.after = func(action string) {
			switch {
			case action == "Play":
				f.state = "STOPPED"
			case action == "GetTransportInfo" && count(f.calls, "Play") == 2:
				if asked++; asked == 15 { // longer than settleTime
					f.state = "PLAYING"
				}
			}
		}
	})
	cast.control(command{Cmd: "next"})
	cast.startsOrFails(t, 1)
}

func TestAStreamAfterASongHasNoLength(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	setLate := 0
	f.set(func() {
		f.duration = 0
		f.old = func() (float64, float64) {
			if count(f.calls, "Play") == 2 {
				setLate++
			}
			if setLate < 3 {
				return 90, 50
			}
			return 0, f.pos
		}
	})
	cast.control(command{Cmd: "next"})
	cast.playing(t, 1)
	cast.wait(t, "no length", func(st map[string]any) bool {
		return st["duration"] == 0.0 && f.has(func() bool { return setLate > 5 })
	})
	if e := cast.lastEvent(); !strings.Contains(e, `"duration":0,`) {
		t.Errorf("clients were told %s", e)
	}
}

func TestAnotherAppAfterTheLastItemFailed(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	f.set(func() { f.refuses["SetAVTransportURI"] = "714" })
	cast.control(command{Cmd: "next"})
	cast.waitError(t, "loadFailed")
	cast.state(t, "IDLE")
	stops := count(f.did(), "Stop")
	f.set(func() { f.uri, f.state = "http://192.168.1.50/theirs.mp3", "PLAYING" })
	if code := cast.waitEnd(t); code != "receiverStopped" || count(f.did(), "Stop") != stops {
		t.Errorf("ended with %q, device did %v", code, f.did())
	}
}

func TestAnotherAppAfterALostStop(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	f.set(func() { f.hang["Stop"] = 1 << 30 })
	cast.control(command{Cmd: "next"})
	cast.wait(t, "lost stop", func(map[string]any) bool { return f.has(func() bool { return f.lost["Stop"] > 1 }) })
	f.set(func() { f.uri, f.state = "http://192.168.1.50/theirs.mp3", "PLAYING" })
	if code := cast.waitEnd(t); code != "receiverStopped" {
		t.Errorf("ended with %q, device did %v", code, f.did())
	}
}

func TestTheScreenStaysOnPastABadPhoto(t *testing.T) {
	f := newFakeTVRenderer(t)
	cast := castTo(t, f, queueOptions{Interval: 1}, 0, photo(t, "a.jpg"), photo(t, "b.png"), photo(t, "c.jpg"))
	cast.playing(t, 0)
	cast.playing(t, 2)
	if n := count(f.did(), "Stop"); n > 0 {
		t.Errorf("the screen went dark: %v", f.did())
	}
}

func TestAPhotoWhoseOrderIsntAnsweredIsShown(t *testing.T) {
	setFor(t, &orderTimeout, 100*time.Millisecond)
	for name, silent := range map[string][]string{"to play": {"Play"}, "both": {"SetAVTransportURI", "Play"}} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTVRenderer(t)
			for _, action := range silent {
				f.late[action] = never(t)
			}
			f.after = func(action string) {
				if action == "Play" {
					f.state = "STOPPED"
				}
			}
			cast := castTo(t, f, queueOptions{}, 0, photo(t, "a.jpg"), photo(t, "b.jpg"))
			cast.playing(t, 0)
			if n := count(f.did(), "Play"); n != 1 {
				t.Errorf("did %v", f.did())
			}
		})
	}
}

func TestClientsHearOfASkipBeforeTheDeviceFollows(t *testing.T) {
	f := newFakeRenderer(t, "TV", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	cast.nextKnown(t)
	answer := make(chan struct{})
	f.set(func() { f.late["Play"] = answer })
	cast.control(command{Cmd: "next"})
	cast.did(t, "Play", 2)
	if e := cast.lastEvent(); !strings.Contains(e, `"index":1`) || !strings.Contains(e, `"playerState":"BUFFERING"`) {
		t.Errorf("clients were told %s", e)
	}
	close(answer)
}

func TestTheDeviceNeedsntFetchWhileTheNextItemIsPrepared(t *testing.T) {
	setFor(t, &unreachableAfter, 200*time.Millisecond)
	f := newFakeRenderer(t, "Study", false)
	f.deaf = true
	setFor(t, &loadTime, 50*time.Millisecond)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	release := cast.holdBack(1)
	cast.control(command{Cmd: "next"})
	cast.converting(t)
	time.Sleep(2 * unreachableAfter)
	select {
	case <-cast.ended:
		t.Fatalf("ended with %q", cast.code)
	default:
	}
	release()
	if code := cast.waitEnd(t); code != "serverUnreachable" {
		t.Errorf("ended with %q", code)
	}
}

func TestASkipGivesTheDeviceTimeToFetch(t *testing.T) {
	setFor(t, &unreachableAfter, time.Second)
	f := newFakeRenderer(t, "TV", false)
	f.deaf = true
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	time.Sleep(unreachableAfter / 2)
	skipped := time.Now()
	cast.control(command{Cmd: "next"})
	if code, d := cast.waitEnd(t), time.Since(skipped); code != "serverUnreachable" || d < unreachableAfter {
		t.Errorf("ended with %q %v after the skip", code, d)
	}
}

// Skipping from photo to photo doesn't start the wait over.
func TestASlideshowOnADeviceThatCantReachThisComputer(t *testing.T) {
	setFor(t, &unreachableAfter, 1500*time.Millisecond)
	f := newFakeTVRenderer(t)
	f.deaf = true
	cast := castTo(t, f, queueOptions{Interval: 1, Repeat: "show"}, 0, photo(t, "a.jpg"), photo(t, "b.jpg"))
	if code := cast.waitEnd(t); code != "serverUnreachable" {
		t.Errorf("ended with %q", code)
	}
}

// Its file has to stay for another try as it is.
func TestTheFileOfASongThatCantBeConverted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		http.NewResponseController(w).Flush() // without a length, so it is downloaded
		io.WriteString(w, "sound without a length")
	}))
	defer srv.Close()
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "b.mp3"), queueSource{Source: srv.URL + "/a.mp3"})
	cast.playing(t, 0)
	cast.prepared(t, 1)
	f.set(func() { f.refuses["SetAVTransportURI"] = "714" })
	cast.control(command{Cmd: "next"})
	cast.waitError(t, "loadFailed")
	cast.mu.Lock()
	files := len(cast.items[1].files)
	cast.mu.Unlock()
	if files != 1 {
		t.Errorf("%d files are kept, want the one it plays from", files)
	}
	f.set(func() { delete(f.refuses, "SetAVTransportURI"); f.fetched = nil })
	cast.control(command{Cmd: "jump", Index: 0})
	cast.playing(t, 0)
	cast.control(command{Cmd: "jump", Index: 1})
	cast.wait(t, "fetches", func(map[string]any) bool { return f.has(func() bool { return len(f.fetched) == 2 }) })
	f.set(func() {
		if got := f.fetched[1]; got.status != http.StatusOK || got.body != "sound without a length" {
			t.Errorf("fetched %+v", got)
		}
	})
}

// Once its files are gone, a song gets both tries again.
func TestASongIsPreparedAnewAfterItsFilesAreGone(t *testing.T) {
	for _, c := range []struct {
		status    string
		converted bool
		want      string
		refused   bool
	}{
		{"ready", false, "waiting", false},
		{"failed", false, "waiting", false},
		{"ready", true, "waiting", true}, // it only plays converted
		{"failed", true, "failed", true},
	} {
		m := newMediaSession(nil, device{}, asSources(linkA, linkB, linkA, linkB, linkA), 4, queueOptions{})
		it := m.items[0]
		it.status, it.converted, it.files, it.refused = c.status, c.converted, []string{"/nonexistent"}, io.EOF
		if m.prune(); len(it.files) != 0 || it.status != c.want || (it.refused != nil) != c.refused {
			t.Errorf("%+v: %s, files %v, %v", c, it.status, it.files, it.refused)
		}
	}
}

func TestTheLogOfOrders(t *testing.T) {
	f := newFakeRenderer(t, "TV", false)
	f.refuses["Stop"] = "701"
	dev := f.device()
	m := newMediaSession(nil, dev, asSources(linkA), 0, queueOptions{})
	l := &rendererLoop{m: m, r: newRenderer(dev.upnp)}
	logged := captureLog(t)
	debug.Store(true)
	defer debug.Store(false)
	l.do("Seek", "Unit", "REL_TIME", "Target", "0:00:40")
	l.do("Stop")
	for _, want := range []string{"renderer: Seek 0:00:40\n", "renderer: Stop: "} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("no %q in %q", want, logged)
		}
	}
}

// A gone device is found out by its first song, not by every question before it.
func TestADeviceThatIsGoneAtTheStart(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	dev := f.device()
	f.hangup = true
	r := newRenderer(dev.upnp)
	if r.learn(t.Context()) || r.ranged {
		t.Error("asked on, though the device doesn't answer")
	}
	// Later the volume is read with its range.
	f = newFakeRenderer(t, "Study", false)
	f.hang["GetProtocolInfo"] = 3
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.wait(t, "volume", func(st map[string]any) bool { return st["canVolume"] == true })
	if v := cast.status()["volume"]; v != 0.4 {
		t.Errorf("volume %v", v)
	}
	cast.SetVolume(1)
	cast.wait(t, "volume", func(map[string]any) bool { return slices.Contains(f.did(), "SetVolume 50") })
}
