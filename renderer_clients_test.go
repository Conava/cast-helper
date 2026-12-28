package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// What clients are shown of a device that is slow, silent or ahead of them.

// told are the sessions in the state events so far, and nil for each error.
func (e *testEvents) told() (sessions []map[string]any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for line := range strings.Lines(e.b.String()) {
		var ev struct{ Session map[string]any }
		json.Unmarshal([]byte(line), &ev)
		sessions = append(sessions, ev.Session)
	}
	return sessions
}

func TestAnItemTheDeviceDoesntPlayIsShownAsOver(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.mu.Lock()
	a := cast.items[0].media.url
	cast.mu.Unlock()
	cast.server().note(strings.TrimPrefix(a, cast.server().url("")), true)
	f.set(func() { f.state = "STOPPED" })
	cast.waitError(t, "loadFailed")
	cast.shows(t, 1)
	failed := false
	for _, s := range cast.events.told() {
		switch {
		case s == nil:
			failed = true
		case failed && s["index"] == 0.0:
			if s["playerState"] != "IDLE" {
				t.Errorf("after the error it is %v", s["playerState"])
			}
			return
		}
	}
	t.Error("only the error was sent")
}

func TestAnItemThatLoadsIsntBeingConverted(t *testing.T) {
	f := newFakeRenderer(t, "TV", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	release := cast.holdBack(1)
	cast.control(command{Cmd: "next"})
	cast.converting(t)
	f.set(func() { f.late["Play"] = never(t) })
	release()
	cast.did(t, "Play", 2)
	if st := cast.status(); st["phase"] != "casting" || st["playerState"] != "BUFFERING" {
		t.Errorf("the device has it, phase %v, %v", st["phase"], st["playerState"])
	}
}
