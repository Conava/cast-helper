package main

import (
	"context"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Which cast may use the devices, tried with casts whose cleanup takes as long
// as the test says. Inside synctest the time stands still, and synctest.Wait
// returns once everything waits for something.

type fakeCast struct {
	w       *slotTest
	dev     string
	ctx     context.Context
	cancel  context.CancelFunc
	cleaned chan struct{} // closed by the test
	done    chan struct{}
}

func (f *fakeCast) deviceID() string                  { return f.dev }
func (f *fakeCast) status() map[string]any            { return map[string]any{"device": f.dev} }
func (f *fakeCast) SetVolume(float64)                 {}
func (f *fakeCast) Stop()                             { f.cancel() }
func (f *fakeCast) ending() bool                      { return f.ctx.Err() != nil }
func (f *fakeCast) again() func(device) activeSession { return f.w.create }
func (f *fakeCast) run() (string, error) {
	defer close(f.done)
	<-f.ctx.Done()
	<-f.cleaned
	return "", nil
}
func (f *fakeCast) Wait(d time.Duration) {
	select {
	case <-f.done:
	case <-time.After(d):
	}
}
func (f *fakeCast) over() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

type slotTest struct {
	*testing.T
	h     *helper
	begun []*fakeCast
}

func newSlotTest(t *testing.T) *slotTest {
	h := newHelper()
	h.serving = true
	h.setFound(t.Context(), "mdns", []device{{ID: "a"}, {ID: "b"}}, nil)
	return &slotTest{T: t, h: h}
}

// create runs right before the cast begins.
func (w *slotTest) create(d device) activeSession {
	if n := len(w.begun); n > 0 && !w.begun[n-1].over() {
		w.Errorf("a cast to %s began before the one to %s was over", d.ID, w.begun[n-1].dev)
	}
	f := &fakeCast{w: w, dev: d.ID, cleaned: make(chan struct{}), done: make(chan struct{})}
	f.ctx, f.cancel = context.WithCancel(context.Background())
	w.begun = append(w.begun, f)
	return f
}

func (w *slotTest) start(id string, from *client) { w.h.start(id, from, w.create); synctest.Wait() }
func (w *slotTest) move(id string, from *client)  { w.h.move(id, from); synctest.Wait() }
func (w *slotTest) stop()                         { w.h.handle(command{Cmd: "stop"}, nil); synctest.Wait() }
func (w *slotTest) clean(i int)                   { close(w.begun[i].cleaned); synctest.Wait() }

// shows returns the device of the session clients see, and who started it.
func (w *slotTest) shows() string {
	s, _ := w.h.stateEvent()["session"].(map[string]any)
	if s == nil {
		return "nothing"
	}
	by, _ := s["owner"].(owner)
	return s["device"].(string) + " " + by.ID
}

func (w *slotTest) idle() bool {
	select {
	case <-w.h.idle:
		return true
	default:
		return false
	}
}

func slotClient(id string) (*client, *testEvents) {
	events := &testEvents{}
	c := newClient(events, nil)
	c.owner = owner{ID: id}
	return c, events
}

// Every sequence of a few commands and events ends with what was asked for
// last, and never with two casts at once.
func TestCommandsWhileACastEnds(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	ops := []string{"start a", "start b", "move a", "move b", "stop", "cleaned up", "ended by the device", "quit"}
	var try func(seq []string, more int)
	try = func(seq []string, more int) {
		synctest.Test(t, func(t *testing.T) {
			playSequence(newSlotTest(t), seq)
			if t.Failed() {
				t.Fatalf("after %s", strings.Join(seq, ", "))
			}
		})
		for _, op := range ops {
			if more > 0 {
				try(append(slices.Clip(seq), op), more-1)
			}
		}
	}
	for _, seq := range [][]string{{"start a"}, {"start a", "stop", "start b"}} {
		try(seq, 4)
	}
}

func playSequence(w *slotTest, seq []string) {
	c, events := slotClient("c")
	want, busy, quit := "", 0, make(chan struct{})
	quitting := false
	last := func() *fakeCast { // the cast that isn't over
		if n := len(w.begun); n > 0 && !w.begun[n-1].over() {
			return w.begun[n-1]
		}
		return nil
	}
	for _, op := range seq {
		name, dev, _ := strings.Cut(op, " ")
		switch name {
		case "start":
			if want != "" || quitting {
				busy++
			} else {
				want = dev
			}
			w.start(dev, c)
		case "move":
			if want != "" {
				want = dev
			}
			w.move(dev, c)
		case "stop":
			want = ""
			w.stop()
		case "cleaned":
			if f := last(); f != nil && f.ending() {
				close(f.cleaned)
			}
		case "ended":
			if f := last(); f != nil && !f.ending() {
				want = ""
				f.cancel()
			}
		case "quit":
			want = ""
			if !quitting {
				quitting = true
				go func() { w.h.shutdown(); close(quit) }()
			}
		}
		synctest.Wait()
		f := last()
		switch shown := w.h.current(); {
		case want == "" && shown != nil && !toldToStop(shown), want != "" && (shown == nil || shown.deviceID() != want):
			w.Errorf("%v is shown, want %q", shown, want)
		case want != "" && (f == nil || !f.ending() && f.dev != want):
			w.Errorf("%q isn't cast to", want)
		case quitting && f == nil:
			<-quit
		}
		if got := len(events.errors()); got != busy {
			w.Errorf("%d starts were refused, want %d", got, busy)
		}
		if quitting && f != nil {
			select {
			case <-quit:
				w.Error("quit before the cast was over")
			default:
			}
		}
	}
	w.h.handle(command{Cmd: "stop"}, nil)
	if f := last(); f != nil {
		close(f.cleaned)
	}
	synctest.Wait()
	if w.h.current() != nil || last() != nil {
		w.Error("still casting after the last stop")
	}
	time.Sleep(6 * time.Second)
	if !w.idle() {
		w.Error("the helper isn't idle")
	}
}

func TestACastThatTakesTooLongToEndKeepsTheSlot(t *testing.T) {
	for _, how := range []string{"start", "move"} {
		t.Run(how, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newSlotTest(t)
				first, firstEvents := slotClient("first")
				second, secondEvents := slotClient("second")
				w.start("a", first)
				if how == "start" {
					w.stop()
					w.start("b", second)
					if got := w.shows(); got != "b second" {
						t.Errorf("shows %s while the start waits", got)
					}
				} else {
					w.move("b", second)
					if got := w.shows(); got != "b first" {
						t.Errorf("shows %s while the move waits", got)
					}
				}
				time.Sleep(stopWait + time.Second)
				if got := w.shows(); got != "a first" {
					t.Errorf("shows %s, want the cast that still ends", got)
				}
				if got := secondEvents.errors(); !slices.Equal(got, []string{"busy"}) || len(firstEvents.errors()) > 0 {
					t.Errorf("the client got %v, the other one %v", got, firstEvents.errors())
				}
				// The next one waits again, and gets its turn.
				w.start("b", second)
				w.clean(0)
				if got := w.shows(); got != "b second" || len(w.begun) != 2 {
					t.Errorf("shows %s after %d casts", got, len(w.begun))
				}
				w.stop()
				w.clean(1)
			})
		})
	}
}

func TestAStopWhileAStartWaitsWorksAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSlotTest(t)
		c, events := slotClient("c")
		w.start("a", c)
		w.stop()
		w.start("b", c)
		w.stop()
		if got := w.shows(); got != "nothing" {
			t.Errorf("shows %s", got)
		}
		time.Sleep(2 * stopWait)
		if got := w.shows(); got != "nothing" || len(events.errors()) > 0 {
			t.Errorf("later shows %s, errors %v", got, events.errors())
		}
		if w.idle() {
			t.Error("idle while a cast was still ending")
		}
		w.clean(0)
		time.Sleep(6 * time.Second)
		if !w.idle() || len(w.begun) != 1 {
			t.Errorf("not idle, or not the only cast: %d", len(w.begun))
		}
	})
}

// A device that doesn't answer can't hold up quitting for good.
func TestQuittingGivesUpOnACastThatDoesntEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSlotTest(t)
		w.start("a", nil)
		w.stop()
		w.start("b", nil)
		sent := time.Now()
		w.h.shutdown()
		if d := time.Since(sent); d != stopWait {
			t.Errorf("quit after %v, want %v", d, stopWait)
		}
		w.clean(0)
		if len(w.begun) != 1 {
			t.Error("the waiting start began after all")
		}
	})
}

// swapping is a session that loses the slot while a command looks at it.
type swapping struct {
	*fakeCast
	swap func()
}

func (s swapping) again() func(device) activeSession { s.swap(); return s.fakeCast.again() }

func TestACommandForAWaitingCastReachesTheOneItBecame(t *testing.T) {
	waited := func(w *slotTest) *pendingSession {
		p := w.h.reserveLocked("a", w.create)
		go w.h.begin(p, nil)
		synctest.Wait()
		return p
	}
	t.Run("stop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newSlotTest(t)
			waited(w).Stop()
			if !w.begun[0].ending() {
				t.Error("the cast goes on")
			}
			w.clean(0)
		})
	})
	t.Run("move", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newSlotTest(t)
			w.h.sess = swapping{&fakeCast{w: w, dev: "a", ctx: t.Context()}, func() { waited(w) }}
			w.move("b", nil)
			if got := w.shows(); got != "b " || !w.begun[0].ending() {
				t.Errorf("shows %s, the first cast ends: %v", got, w.begun[0].ending())
			}
			w.stop()
			w.clean(0)
		})
	})
	t.Run("quit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newSlotTest(t)
			w.h.quitting = true
			waited(w)
			if len(w.begun) > 0 {
				t.Error("a cast began while the helper quits")
			}
		})
	})
}
