package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// The device takes seconds to answer the order before.
func TestClientsHearOfASkipWhileTheDeviceIsBusy(t *testing.T) {
	isolate(t)
	f := newFakeRenderer(t, "TV", false)
	h, c, events := castClient(t)
	h.setFound(t.Context(), "upnp", []device{f.device()}, nil)
	answer := make(chan struct{})
	f.late["Play"] = answer
	var items []commandItem
	for i := range 4 {
		items = append(items, commandItem{Path: song(t, fmt.Sprintf("%d.mp3", i)).Source})
	}
	h.handle(command{Cmd: "queue", Device: "dlna:TV", Items: items}, c)
	eventually(t, "order", func() bool { return count(f.did(), "Play") == 1 })
	for i, cmd := range []command{{Cmd: "next"}, {Cmd: "next"}, {Cmd: "previous"}, {Cmd: "jump", Index: 3}, {Cmd: "next"}} {
		h.handle(cmd, c)
		told := events.told()
		if at, want := told[len(told)-1]["index"], []float64{1, 2, 1, 3, 3}[i]; at != want {
			t.Errorf("after %d commands, clients are at %v, want %v", i+1, at, want)
		}
	}
	f.set(func() { delete(f.late, "Play") })
	close(answer)
	eventually(t, "last song", func() bool { st := h.current().status(); return st["index"] == 3 && st["playerState"] == "PLAYING" })
}

func TestWhereTheWaitingCommandsLead(t *testing.T) {
	step := func(n int) command { return command{Cmd: "step", Index: n} }
	for name, c := range map[string]struct {
		opts    queueOptions
		doing   *command
		waiting []command
		want    int
	}{
		"nowhere":                    {waiting: []command{{Cmd: "pause"}}, want: 1},
		"past the end":               {waiting: []command{step(9)}, want: 2},
		"around":                     {opts: queueOptions{Repeat: "show"}, waiting: []command{step(2)}, want: 0},
		"around once":                {opts: queueOptions{Repeat: "show", Times: 1}, waiting: []command{step(6)}, want: 2},
		"around as asked before":     {waiting: []command{{Cmd: "repeat", Repeat: "show"}, step(2)}, want: 0},
		"to a place that isn't":      {waiting: []command{{Cmd: "jump", Index: 3}}, want: 1},
		"the one being carried out":  {doing: &command{Cmd: "jump", Index: 0}, waiting: []command{step(1)}, want: 1},
		"not into a queue to come":   {waiting: []command{step(1), {Cmd: "edit", sources: asSources(linkA)}, {Cmd: "jump"}}, want: 2},
		"on in a queue just changed": {doing: &command{Cmd: "edit", sources: asSources(linkA)}, waiting: []command{step(1)}, want: 2},
	} {
		m := newMediaSession(nil, device{upnp: &upnpDevice{}}, asSources("/a.mp3", "/b.mp3", "/c.mp3"), 1, c.opts)
		m.doing, m.orders.waiting = c.doing, c.waiting
		if st := m.status(); st["index"] != c.want {
			t.Errorf("%s: %v, want %d", name, st["index"], c.want)
		}
		if m.index != 1 || m.opts != c.opts || m.showLeft != c.opts.Times {
			t.Errorf("%s: carried out by looking", name)
		}
	}
}

func TestWhatIsShownOfAnItemToCome(t *testing.T) {
	for name, c := range map[string]struct {
		item         string
		status       string
		starting     bool
		phase, state string
		still        bool
	}{
		"a song":                     {item: "/b.mp3", status: "ready", phase: "casting", state: "BUFFERING"},
		"a photo of a held show":     {item: "/b.jpg", status: "ready", phase: "casting", state: "BUFFERING", still: true},
		"one that isn't prepared":    {item: "/b.mp3", status: "waiting", phase: "converting", state: "BUFFERING"},
		"one that can't be played":   {item: "/b.mp3", status: "failed", phase: "casting", state: "IDLE"},
		"one before the cast begins": {item: "/b.mp3", status: "waiting", starting: true, phase: "starting"},
	} {
		m := newMediaSession(nil, device{upnp: &upnpDevice{}}, asSources("/a.mp3", c.item), 0, queueOptions{})
		m.items[1].status, m.paused, m.loaded = c.status, true, m.items[0]
		if !c.starting {
			m.phase, m.st = "casting", playerStatus{PlayerState: "PAUSED", CurrentTime: 40, Duration: 100, at: time.Now()}
		}
		m.control(command{Cmd: "next"})
		st := m.status()
		if st["phase"] != c.phase || st["playerState"] != c.state || st["paused"] != c.still || st["position"] != 0.0 || st["duration"] != 0.0 {
			t.Errorf("%s: %v", name, st)
		}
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

		// Before anything played, it is shorter.
		l.over, l.touched, l.played = false, true, false
		l.answered(nil)
		for range 2 * startMisses {
			if l.answered(lost); l.over {
				t.Fatal("given up at once, though it may only wake up")
			}
		}
		time.Sleep(wakeTime)
		if l.answered(lost); !l.over {
			t.Error("a start waits too long")
		}
		l.played = true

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

// Clients can show at once what they ask for.
func TestWhatTheDeviceDoesntDoIsTold(t *testing.T) {
	for name, c := range map[string]struct {
		cmd    command
		action string
		lost   bool
	}{
		"a refused pause":  {cmd: command{Cmd: "pause"}, action: "Pause"},
		"a refused resume": {cmd: command{Cmd: "resume"}, action: "Play"},
		"a refused seek":   {cmd: command{Cmd: "seek", Position: 40}, action: "Seek"},
		"a lost pause":     {cmd: command{Cmd: "pause"}, action: "Pause", lost: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			began, at := time.Now(), 0.0
			f.old = func() (float64, float64) { // it goes on, or its position would be news
				if f.state == "PLAYING" {
					at = time.Since(began).Seconds()
				}
				return 100, at
			}
			cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
			cast.playing(t, 0)
			if c.cmd.Cmd == "resume" {
				cast.control(command{Cmd: "pause"})
				cast.state(t, "PAUSED")
			}
			cast.wait(t, "volume", func(st map[string]any) bool { return st["canVolume"] == true })
			cast.polled(t, 5) // until nothing changes any more
			f.set(func() {
				if c.lost {
					f.hang[c.action] = 1 << 30
				} else {
					f.refuses[c.action] = "701"
				}
			})
			before := cast.events.told()
			cast.h.handle(c.cmd, nil)
			cast.wait(t, "answer to clients", func(map[string]any) bool { return len(cast.events.told()) > len(before) })
			was, is := before[len(before)-1], cast.events.told()[len(before)]
			if is["playerState"] != was["playerState"] || is["paused"] != was["paused"] || is["position"] != was["position"] {
				t.Errorf("clients were told of %v at %v, before of %v at %v", is["playerState"], is["position"], was["playerState"], was["position"])
			}
		})
	}
}

func TestWhatAChromecastRefusesIsTold(t *testing.T) {
	isolate(t)
	for name, c := range map[string]struct {
		cmd     command
		refuses string
		want    string
	}{
		"a pause":  {command{Cmd: "pause"}, "PAUSE", "PLAYING"},
		"a resume": {command{Cmd: "resume"}, "PLAY", "PAUSED"},
		"a seek":   {command{Cmd: "seek", Position: 40}, "SEEK", "PLAYING"},
	} {
		t.Run(name, func(t *testing.T) {
			cast := startCast(t, queueOptions{}, 0, linkA)
			cast.playing(t)
			if c.want == "PAUSED" {
				cast.control(command{Cmd: "pause"})
				cast.wait(t, "pause", func() bool { return cast.status()["playerState"] == "PAUSED" })
			}
			time.Sleep(100 * time.Millisecond) // until nothing changes any more
			cast.tv.mu.Lock()
			cast.tv.refuses = c.refuses
			cast.tv.mu.Unlock()
			before := len(cast.events.told())
			cast.h.handle(c.cmd, nil)
			cast.wait(t, "answer to clients", func() bool {
				told := cast.events.told()
				last := told[len(told)-1]
				return len(told) > before && last["playerState"] == c.want && last["paused"] == (c.want == "PAUSED")
			})
		})
	}
}

func TestADeviceThatWakesUp(t *testing.T) {
	setFor(t, &wakeTime, time.Minute)
	f := newFakeRenderer(t, "TV", false)
	f.hangup = true // its address answers, and its server isn't there yet
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"))
	time.Sleep(20 * rendererPoll)
	select {
	case <-cast.ended:
		t.Fatalf("given up at once with %q", cast.code)
	default:
	}
	f.set(func() { f.hangup = false })
	cast.playing(t, 0)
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
