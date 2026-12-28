package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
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

// Nothing is asked between two polls, so the cast doesn't know of the change.
func TestACommandRightAfterTheDeviceWentOn(t *testing.T) {
	setFor(t, &rendererPoll, time.Hour)
	for name, c := range map[string]struct {
		cmd    command
		index  int
		orders int // to load
	}{
		"next":             {command{Cmd: "next"}, 2, 2},
		"previous":         {command{Cmd: "previous"}, 0, 2},
		"jump":             {command{Cmd: "jump", Index: 2}, 2, 2},
		"repeat this song": {command{Cmd: "repeat", Repeat: "item"}, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"), song(t, "c.mp3"))
			cast.playing(t, 0)
			cast.nextKnown(t)
			f.goOn()
			cast.control(c.cmd)
			cast.did(t, "SetAVTransportURI", c.orders)
			cast.playing(t, c.index)
			if !cast.has(c.index) || cast.loads() != c.orders {
				t.Errorf("did %v", f.did())
			}
		})
	}
}

func TestACommandDoesntWaitLongForTheDeviceToSayWhatItPlays(t *testing.T) {
	setFor(t, &rendererPoll, time.Hour)
	setFor(t, &catchUpTime, 50*time.Millisecond)
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.nextKnown(t)
	f.set(func() { f.late["GetTransportInfo"] = never(t) })
	sent := time.Now()
	cast.control(command{Cmd: "next"})
	cast.did(t, "SetAVTransportURI", 2)
	if d := time.Since(sent); d > upnpTimeout {
		t.Errorf("waited %v", d)
	}
}

func TestHowLongADeviceMayBeSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &rendererLoop{m: newMediaSession(newHelper(), device{}, asSources(linkA), 0, queueOptions{}), played: true}
		lost := errors.New("no answer")
		l.answered(nil)
		time.Sleep(lostAfter - time.Second)
		if l.answered(lost); l.over {
			t.Error("given up too early")
		}
		time.Sleep(time.Second)
		if l.answered(lost); !l.over || l.code != "deviceLost" {
			t.Error("it isn't given up, though it was silent for as long as it may be")
		}

		// An order it takes its time for isn't silence.
		l.over = false
		l.answered(nil)
		time.Sleep(lostAfter)
		l.busy()
		if l.answered(lost); l.over {
			t.Error("given up right after a slow order")
		}
		time.Sleep(lostAfter)
		l.busy() // but doesn't start the wait over once a question got no answer
		if l.answered(lost); !l.over {
			t.Error("a slow order hides that it is gone")
		}
	})
}

func TestADeviceThatNeverSaysWhereItIsStays(t *testing.T) {
	setFor(t, &upnpTimeout, 100*time.Millisecond)
	setFor(t, &lostAfter, time.Second)
	f := newFakeRenderer(t, "Study", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	cast.playing(t, 0)
	f.set(func() { f.late["GetPositionInfo"] = never(t) })
	time.Sleep(lostAfter * 3 / 2)
	select {
	case <-cast.ended:
		t.Errorf("ended with %q, though it answers other questions", cast.code)
	default:
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAStartOnADeviceThatIsGone(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		most int32 // requests, which each take seconds
	}{
		"switched off":      {&net.OpError{Op: "dial", Err: syscall.EHOSTUNREACH}, 4},
		"there and silent":  {context.DeadlineExceeded, 1 << 30},
		"about to be ready": {&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, 1 << 30},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			dev := f.device()
			var asked atomic.Int32
			setFor(t, &upnpClient, &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
				asked.Add(1)
				return nil, c.err
			})})
			isolate(t)
			m := newMediaSession(newHelper(), dev, []queueSource{song(t, "a.mp3")}, 0, queueOptions{})
			code, _ := m.run()
			if n := asked.Load(); code != "deviceLost" || n > c.most || c.most > 4 && n <= 4 {
				t.Errorf("ended with %q after %d requests", code, n)
			}
		})
	}
}
