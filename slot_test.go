package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	told    atomic.Bool
	begun   chan struct{}
	lost    bool          // it ended by itself
	cleaned chan struct{} // closed by the test
	done    chan struct{}
}

func (f *fakeCast) deviceID() string                  { return f.dev }
func (f *fakeCast) status() map[string]any            { return map[string]any{"device": f.dev} }
func (f *fakeCast) SetVolume(float64)                 {}
func (f *fakeCast) Stop()                             { f.told.Store(true); f.cancel() }
func (f *fakeCast) toldToStop() bool                  { return f.told.Load() }
func (f *fakeCast) ending() bool                      { return f.ctx.Err() != nil }
func (f *fakeCast) again() func(device) activeSession { return f.w.create }
func (f *fakeCast) run() (string, error) {
	defer close(f.done)
	w := f.w
	if n := len(w.begun); n > 0 && !w.begun[n-1].over() {
		w.Errorf("a cast to %s began before the one to %s was over", f.dev, w.begun[n-1].dev)
	}
	w.begun = append(w.begun, f)
	close(f.begun)
	<-f.ctx.Done()
	<-f.cleaned
	if f.lost {
		return "deviceLost", errors.New("gone")
	}
	return "", nil
}
func (f *fakeCast) Wait(d time.Duration) {
	select {
	case <-f.done:
	case <-time.After(d):
	}
}

// end is what a device does that closes the cast.
func (f *fakeCast) end() { f.lost = true; f.cancel() }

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

func (w *slotTest) create(d device) activeSession {
	f := &fakeCast{w: w, dev: d.ID, begun: make(chan struct{}), cleaned: make(chan struct{}), done: make(chan struct{})}
	f.ctx, f.cancel = context.WithCancel(context.Background())
	return f
}

func (w *slotTest) start(id string, from *client) { w.h.start(id, from, w.create); synctest.Wait() }
func (w *slotTest) move(id string, from *client)  { w.h.move(id, from); synctest.Wait() }
func (w *slotTest) stop()                         { w.h.stop(); synctest.Wait() }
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

// sawLast checks that a client's last state is the one now.
func (w *slotTest) sawLast(events *testEvents) {
	want, _ := json.Marshal(w.h.stateEvent())
	events.mu.Lock()
	defer events.mu.Unlock()
	all := events.b.String()
	if i := strings.LastIndex(all, `{"devices"`); i >= 0 {
		all = all[i:]
	}
	if got, _, _ := strings.Cut(all, "\n"); got != string(want) {
		w.Errorf("the client last saw %s, now it is %s", got, want)
	}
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
		try(seq, 3)
	}
}

func playSequence(w *slotTest, seq []string) {
	c, events := slotClient("c")
	w.h.clients[c] = true
	want, quit := "", make(chan struct{})
	quitting := false
	leaving := false           // the cast ended by itself, and nothing has replaced it yet
	wantErrors := []string{}   // what the client is told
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
				wantErrors = append(wantErrors, "busy")
			} else {
				want, leaving = dev, false
			}
			w.start(dev, c)
		case "move":
			if want != "" || leaving && last().dev != dev {
				want, leaving = dev, false
			}
			w.move(dev, c)
		case "stop":
			want, leaving = "", false
			w.stop()
		case "cleaned":
			if f := last(); f != nil && f.ending() {
				close(f.cleaned)
				if leaving {
					wantErrors, leaving = append(wantErrors, "deviceLost"), false
				}
			}
		case "ended":
			if f := last(); f != nil && !f.ending() {
				want, leaving = "", true
				f.end()
			}
		case "quit":
			want, leaving = "", false
			if !quitting {
				quitting = true
				go func() { w.h.shutdown(); close(quit) }()
			}
		}
		synctest.Wait()
		f := last()
		switch shown := w.h.current(); {
		case want == "" && shown != nil && !ending(shown), want != "" && (shown == nil || shown.deviceID() != want):
			w.Errorf("%v is shown, want %q", shown, want)
		case want != "" && (f == nil || !f.ending() && f.dev != want):
			w.Errorf("%q isn't cast to", want)
		case quitting && f == nil:
			<-quit
		}
		if got := events.errors(); !slices.Equal(got, wantErrors) {
			w.Errorf("errors %v, want %v", got, wantErrors)
		}
		w.sawLast(events)
		if quitting && f != nil {
			select {
			case <-quit:
				w.Error("quit before the cast was over")
			default:
			}
		}
	}
	w.stop()
	if f := last(); f != nil {
		close(f.cleaned)
	}
	synctest.Wait()
	delete(w.h.clients, c)
	w.h.checkIdle()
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
				w.h.clients[second] = true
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
				w.sawLast(secondEvents)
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
		w.start("a", &client{w: io.Discard})
		w.stop()
		w.start("b", &client{w: io.Discard})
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

// A stop and a move by two clients at once: whichever comes second must see
// what the first one did.
func TestAStopIsntLostToAMove(t *testing.T) {
	w := newSlotTest(t)
	moved := make(chan struct{})
	begun := make(chan *fakeCast, 1)
	w.h.start("a", &client{w: io.Discard}, func(d device) activeSession {
		f := w.create(d).(*fakeCast)
		begun <- f
		return &moveInStop{f, sync.OnceFunc(func() {
			go func() { w.h.move("b", nil); close(moved) }()
			select {
			case <-moved:
			case <-time.After(50 * time.Millisecond): // it waits, as it should
			}
		})}
	})
	f := <-begun
	<-f.begun
	w.h.stop()
	<-moved
	if s := w.h.current(); s == nil || s.deviceID() != "a" || !toldToStop(s) {
		t.Errorf("still casting to %v", s)
	}
	close(f.cleaned)
	f.Wait(30 * time.Second)
}

type moveInStop struct {
	*fakeCast
	move func()
}

func (s *moveInStop) Stop() { s.move(); s.fakeCast.Stop() }

func TestAMoveWhileQuittingDoesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSlotTest(t)
		w.start("a", &client{w: io.Discard})
		w.h.quitting = true
		w.move("b", nil)
		if got := w.shows(); got != "a " {
			t.Errorf("shows %s", got)
		}
		w.stop()
		w.clean(0)
	})
}

// The search for the device and the wait for the last cast run together.
func TestAStartWaitsNoLongerWhenItsDeviceIsFoundLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newSlotTest(t)
		w.h.listShown, w.h.stopDiscover = true, func() {} // a search runs already
		c, events := slotClient("c")
		w.start("a", c)
		w.stop()
		w.start("late", c)
		time.Sleep(3 * time.Second)
		w.h.setFound(t.Context(), "mdns", []device{{ID: "late"}}, nil)
		time.Sleep(stopWait - 3*time.Second - time.Millisecond)
		if codes := events.errors(); len(codes) > 0 {
			t.Errorf("%v came early", codes)
		}
		time.Sleep(2 * time.Millisecond)
		if codes := events.errors(); !slices.Equal(codes, []string{"busy"}) {
			t.Errorf("errors %v, want busy after %v", codes, stopWait)
		}
		w.clean(0)
	})
}
