package main

import (
	"strings"
	"testing"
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
		})
	}
}

func TestAPauseWhileTheNextSongIsPrepared(t *testing.T) {
	for name, state := range map[string]string{"the old one ended": "STOPPED", "the old one plays on": "PLAYING"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"), song(t, "d.mp3"))
			cast.playing(t, 0)
			release := cast.holdBack(3)
			cast.control(command{Cmd: "jump", Index: 3})
			cast.wait(t, "converting", func(st map[string]any) bool { return st["phase"] == "converting" })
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
	cast.wait(t, "skip", func(st map[string]any) bool { return st["index"] == 1 })
	f.set(func() { f.hangup = false })
	cast.playing(t, 1)
	cast.polled(t, 3)
	if n := count(f.did(), "Pause"); n > 0 {
		t.Errorf("the next song was paused: %v", f.did())
	}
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
		o.again()
		if c, _ := o.take(); c.Cmd != "pause" {
			t.Errorf("%s dropped it", name)
		}
	}
}
