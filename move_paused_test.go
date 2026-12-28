package main

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// A paused cast stays so when it is moved, and any other plays on.

func TestWhichCastsAreStillPausedAfterAMove(t *testing.T) {
	pause := func(m *mediaSession) { m.paused = true; m.send("PAUSE", nil) }
	loaded := func(state string, paused bool) func(*mediaSession) {
		return func(m *mediaSession) {
			m.loaded, m.paused, m.st = m.items[0], paused, playerStatus{SessionID: 1, PlayerState: state}
		}
	}
	renderer := device{upnp: &upnpDevice{}}
	for name, c := range map[string]struct {
		dev  device
		do   func(m *mediaSession)
		want bool
	}{
		"paused":                                  {do: loaded("PAUSED", true), want: true},
		"paused while it buffers":                 {do: loaded("BUFFERING", true), want: true},
		"a pause the device hasn't answered":      {do: loaded("PLAYING", true), want: true},
		"a pause before it loads":                 {do: pause, want: true},
		"playing":                                 {do: loaded("PLAYING", false)},
		"buffering":                               {do: loaded("BUFFERING", false)},
		"a resume the device hasn't answered":     {do: loaded("PAUSED", false)},
		"skipped to a song while paused":          {do: func(m *mediaSession) { loaded("PAUSED", true)(m); m.showing(1) }},
		"the same with a pause since":             {do: func(m *mediaSession) { loaded("PLAYING", false)(m); m.showing(1); pause(m) }, want: true},
		"skipped to a song on a renderer":         {dev: renderer, do: func(m *mediaSession) { loaded("PAUSED", true)(m); m.showing(1) }},
		"the same with a pause since on that":     {dev: renderer, do: func(m *mediaSession) { m.showing(1); m.paused = true; m.hold.Store(true) }, want: true},
		"skipped to a photo of a show that waits": {do: func(m *mediaSession) { loaded("PAUSED", true)(m); m.showing(2) }, want: true},
	} {
		m := newMediaSession(newHelper(), c.dev, asSources("/a.mp3", "/b.mp3", "/c.jpg"), 0, queueOptions{Interval: 5})
		c.do(m)
		for _, to := range []device{{ID: "tv2"}, {ID: "dlna:x", upnp: &upnpDevice{}}} {
			next := m.again()(to).(*mediaSession)
			if st := next.status(); st["paused"] != c.want || (st["interval"] == 0) != c.want {
				t.Errorf("%s: paused %v on %s, interval %v", name, st["paused"], to.ID, st["interval"])
			}
			if again := next.again()(device{ID: "tv3"}).(*mediaSession); again.paused != c.want {
				t.Errorf("%s: paused %v after another move at once", name, again.paused)
			}
		}
	}
}

// target is a device of any kind that a cast is moved from or to.
type target struct {
	device
	paused func() bool      // where the cast was, and never told to play
	starts func() []float64 // where it was told to play from
}

func onAChromecast(t *testing.T, id string) target {
	tv := newFakeTV(t)
	d := device{ID: id, Host: "localhost", Port: tv.port, Protocols: []string{"chromecast"}}
	return target{d, func() bool { tv.mu.Lock(); defer tv.mu.Unlock(); return slices.Equal(tv.held, []bool{true}) },
		func() []float64 { tv.mu.Lock(); defer tv.mu.Unlock(); return slices.Clone(tv.starts) }}
}

func onARenderer(f *fakeRenderer) target {
	return target{f.device(), func() bool { return f.has(func() bool { return f.state == "PAUSED_PLAYBACK" && f.pos == 40 }) },
		func() []float64 { f.mu.Lock(); defer f.mu.Unlock(); return []float64{f.pos} }}
}

func TestAPausedCastIsMovedPaused(t *testing.T) {
	isolate(t)
	setFor(t, &unreachableAfter, time.Hour) // the fake TV fetches nothing
	for from := range 3 {
		for to := range 3 {
			t.Run(fmt.Sprintf("%d to %d", from, to), func(t *testing.T) {
				newTarget := func(kind int, name string) target {
					switch kind {
					case 0:
						return onAChromecast(t, name)
					case 1:
						return onARenderer(newFakeRenderer(t, name, false))
					}
					return onARenderer(newFakeRenderer(t, name, true))
				}
				a, b := newTarget(from, "Study"), newTarget(to, "Kitchen")
				h, c, events := castClient(t)
				var casts, renderers []device
				for _, d := range []target{a, b} {
					if d.upnp == nil {
						casts = append(casts, d.device)
					} else {
						renderers = append(renderers, d.device)
					}
				}
				h.setFound(t.Context(), "mdns", casts, nil)
				h.setFound(t.Context(), "upnp", renderers, nil)
				now := func(state string, at float64) func() bool {
					return func() bool {
						st := h.current().status()
						return st["playerState"] == state && st["paused"] == (state == "PAUSED") && st["position"].(float64) >= at && st["position"].(float64) < at+2
					}
				}
				h.handle(command{Cmd: "queue", Device: a.ID, Items: []commandItem{{Path: song(t, "a.mp3").Source}, {Path: song(t, "b.mp3").Source}}}, c)
				eventually(t, "plays", now("PLAYING", 0))
				h.handle(command{Cmd: "seek", Position: 40}, c)
				eventually(t, "seek", now("PLAYING", 40))
				h.handle(command{Cmd: "pause"}, c)
				eventually(t, "pause", now("PAUSED", 40))
				before := len(events.told())
				h.handle(command{Cmd: "move", Device: b.ID}, c)
				eventually(t, "pause on the other device", func() bool { return h.current().status()["device"] == b.ID && now("PAUSED", 40)() && b.paused() })
				if early(func() bool { return !b.paused() || !now("PAUSED", 40)() }) {
					t.Errorf("it doesn't stay paused: %v", h.current().status())
				}
				for _, s := range events.told()[before:] {
					if s["paused"] != true {
						t.Errorf("clients were told in between that it isn't: %v, %v", s["phase"], s["playerState"])
					}
				}
				h.handle(command{Cmd: "resume"}, c)
				eventually(t, "plays on", now("PLAYING", 40))
				if at := b.starts(); len(at) != 1 || int(at[0]) != 40 {
					t.Errorf("started at %v", at)
				}
			})
		}
	}
}

func TestAResumeDuringAMoveCounts(t *testing.T) {
	isolate(t)
	setFor(t, &unreachableAfter, time.Hour)
	from, to := newFakeRenderer(t, "Study", false), newFakeRenderer(t, "Kitchen", false)
	tv := newFakeTV(t)
	h, c, _ := castClient(t, device{ID: "tv", Host: "localhost", Port: tv.port, Protocols: []string{"chromecast"}})
	h.setFound(t.Context(), "upnp", []device{from.device(), to.device()}, nil)
	h.handle(command{Cmd: "queue", Device: "dlna:Study", Items: []commandItem{{Path: song(t, "a.mp3").Source}}}, c)
	is := func(state string) func() bool {
		return func() bool { return h.current().status()["playerState"] == state }
	}
	for _, id := range []string{"tv", "dlna:Kitchen"} {
		eventually(t, "plays", is("PLAYING"))
		h.handle(command{Cmd: "pause"}, c)
		eventually(t, "pause", is("PAUSED"))
		h.handle(command{Cmd: "move", Device: id}, c)
		h.handle(command{Cmd: "resume"}, c)
		eventually(t, "plays on "+id, func() bool { return h.current().status()["device"] == id && is("PLAYING")() })
		if early(func() bool { return !is("PLAYING")() }) {
			t.Errorf("on %s: %v", id, h.current().status())
		}
	}
}

func TestAHeldSlideshowIsMovedHeld(t *testing.T) {
	isolate(t)
	screen, tv := newFakeTVRenderer(t), newFakeTV(t)
	h, c, _ := castClient(t, device{ID: "tv", Host: "localhost", Port: tv.port, Protocols: []string{"chromecast"}})
	h.setFound(t.Context(), "upnp", []device{screen.device()}, nil)
	h.handle(command{Cmd: "queue", Device: "tv", Interval: 1, Repeat: "show", Items: []commandItem{{Path: photo(t, "a.jpg").Source}, {Path: photo(t, "b.jpg").Source}}}, c)
	st := func() map[string]any { return h.current().status() }
	eventually(t, "photo", func() bool { return st()["playerState"] == "PLAYING" })
	h.handle(command{Cmd: "pause"}, c)
	eventually(t, "pause", func() bool { return st()["paused"] == true })
	shown := st()["index"]
	for _, id := range []string{"dlna:TV", "tv"} {
		h.handle(command{Cmd: "move", Device: id}, c)
		eventually(t, "photo on "+id, func() bool {
			return st()["device"] == id && st()["phase"] == "casting" && (st()["playerState"] == "PLAYING" || st()["playerState"] == "PAUSED")
		})
		time.Sleep(1500 * time.Millisecond) // longer than the interval
		if s := st(); s["index"] != shown || s["paused"] != true || s["interval"] != 0 {
			t.Errorf("it goes on: photo %v, paused %v", s["index"], s["paused"])
		}
	}
	h.handle(command{Cmd: "resume"}, c)
	eventually(t, "next photo", func() bool { return st()["index"] != shown })
}

func TestAPausedVideoOnYouTubeIsMovedPaused(t *testing.T) {
	isolate(t)
	videos := stubYouTube(t)
	c := startCast(t, queueOptions{StartAt: 50, Paused: true}, 0, youtube)
	<-videos
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.paused || !c.holds(c.items[0], "PAUSE") {
		t.Errorf("paused %v, waiting for the app %v", c.paused, c.early)
	}
}

func TestAPausedStartIsSilentWhereTheDeviceAllowsIt(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	asked := map[string]int{}
	f.after = func(action string) {
		if _, seen := asked[action]; !seen {
			asked[action] = f.questions["GetTransportInfo"]
		}
	}
	cast := castTo(t, f, queueOptions{StartAt: 40, Paused: true}, 0, song(t, "a.mp3"))
	cast.did(t, "Seek", 1)
	f.set(func() {
		if asked["Pause"] != asked["Play"] {
			t.Errorf("it played until it was asked what it does: %v", asked)
		}
	})
}

func TestAPausedStartOnARenderer(t *testing.T) {
	onlyWhatPlays := func(f *fakeRenderer) {
		f.refuses["Pause"] = "701"
		f.after = func(action string) {
			if action == "Play" {
				f.state = "TRANSITIONING"
			}
			if action == "GetTransportInfo" && f.state == "TRANSITIONING" {
				f.state = "PLAYING"
				delete(f.refuses, "Pause")
			}
		}
	}
	for name, quirk := range map[string]func(f *fakeRenderer){
		"which takes everything":          func(*fakeRenderer) {},
		"which plays on when it is moved": func(f *fakeRenderer) { f.seekPlays = true },
		"which can only pause what plays": onlyWhatPlays,
		"which does both":                 func(f *fakeRenderer) { onlyWhatPlays(f); f.seekPlays = true },
		"which refuses to be moved at first": func(f *fakeRenderer) {
			refused := 0
			f.refuses["Seek"] = "701"
			f.after = func(action string) {
				if action == "Seek" {
					if refused++; refused == 2 {
						delete(f.refuses, "Seek")
					}
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Study", false)
			quirk(f)
			cast := castTo(t, f, queueOptions{StartAt: 40, Paused: true}, 0, song(t, "a.mp3"))
			cast.wait(t, "pause at its position", func(st map[string]any) bool {
				return st["playerState"] == "PAUSED" && int(st["position"].(float64)) == 40 && f.has(func() bool { return f.state == "PAUSED_PLAYBACK" && f.pos == 40 })
			})
			cast.wait(t, "end of the start", func(map[string]any) bool { return !cast.hold.Load() })
			cast.control(command{Cmd: "resume"})
			cast.playing(t, 0)
			cast.polled(t, 3)
			if !cast.has(0) || cast.position() < 40 {
				t.Errorf("at %v, did %v", cast.position(), f.did())
			}
		})
	}
}

// It is moved as soon as it plays instead.
func TestAPausedStartOnARendererThatOnlyMovesWhatPlays(t *testing.T) {
	f := newFakeRenderer(t, "Study", false)
	f.refuses["Seek"] = "701"
	f.after = func(action string) {
		switch action {
		case "Play":
			if count(f.calls, "Play") > 1 {
				delete(f.refuses, "Seek")
			}
		}
	}
	cast := castTo(t, f, queueOptions{StartAt: 40, Paused: true}, 0, song(t, "a.mp3"))
	cast.did(t, "Seek", 3)
	cast.polled(t, 4)
	if st := cast.status(); count(f.did(), "Seek") != 3 || st["playerState"] != "PAUSED" || int(st["position"].(float64)) != 40 {
		t.Errorf("state %v at %v, did %v", st["playerState"], st["position"], f.did())
	}
	cast.control(command{Cmd: "resume"})
	cast.wait(t, "its position", func(st map[string]any) bool {
		return st["playerState"] == "PLAYING" && f.has(func() bool { return f.pos == 40 })
	})
}

// Play is pressed before the device was seen doing anything.
func TestAResumeWhileAPausedStartLoads(t *testing.T) {
	for name, slow := range map[string]string{"during the address": "SetAVTransportURI", "during the order to play": "Play", "right after the pause": "Pause"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Kitchen", false)
			answer := make(chan struct{})
			f.late[slow] = answer
			cast := castTo(t, f, queueOptions{StartAt: 40, Paused: true}, 0, song(t, "a.mp3"))
			cast.did(t, slow, 1)
			cast.control(command{Cmd: "resume"})
			close(answer)
			cast.playing(t, 0)
			cast.wait(t, "its position", func(map[string]any) bool {
				return f.has(func() bool { return f.state == "PLAYING" && f.pos == 40 })
			})
		})
	}
}

// The same without a move: the pause came while the song was converted.
func TestAResumeWhileAPausedSongLoads(t *testing.T) {
	f := newFakeRenderer(t, "Kitchen", false)
	cast := castTo(t, f, queueOptions{}, 0, song(t, "a.mp3"), song(t, "b.mp3"))
	cast.playing(t, 0)
	cast.prepared(t, 1)
	release := cast.holdBack(1)
	cast.control(command{Cmd: "next"})
	cast.converting(t)
	cast.control(command{Cmd: "pause"})
	cast.paused(t)
	answer, refused := make(chan struct{}), 0
	f.set(func() {
		f.late["SetAVTransportURI"] = answer
		f.after = func(action string) { // it takes a moment until it can go on
			switch {
			case action == "Pause":
				f.refuses["Play"] = "701"
			case action == "Play" && f.refuses["Play"] != "":
				if refused++; refused == 2 {
					delete(f.refuses, "Play")
				}
			}
		}
	})
	release()
	cast.did(t, "SetAVTransportURI", 2)
	cast.control(command{Cmd: "resume"})
	close(answer)
	cast.playing(t, 1)
	if !cast.has(1) {
		t.Errorf("did %v", f.did())
	}
}

func TestPausesThatTheDeviceTakesAndIgnores(t *testing.T) {
	setFor(t, &settleTime, 300*time.Millisecond)
	for name, c := range map[string]struct {
		at      float64
		ignored int
		want    string
	}{
		"twice":                {0, 2, "PAUSED"},
		"twice, from a place":  {40, 2, "PAUSED"},
		"always":               {0, 1 << 30, "PLAYING"},
		"always, from a place": {40, 1 << 30, "PLAYING"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRenderer(t, "Kitchen", false)
			f.after = func(action string) {
				if action == "Pause" && count(f.calls, "Pause") <= c.ignored {
					f.state = "PLAYING"
				}
			}
			cast := castTo(t, f, queueOptions{StartAt: c.at, Paused: true}, 0, song(t, "a.mp3"))
			cast.did(t, "Pause", min(c.ignored+1, 6))
			cast.polled(t, 3)
			cast.wait(t, "end of the pause that waited", func(map[string]any) bool { return !cast.hold.Load() })
			cast.state(t, c.want)
			n := count(f.did(), "Pause")
			cast.polled(t, 3)
			if again := count(f.did(), "Pause"); n > 6 || again != n || cast.status()["playerState"] != c.want {
				t.Errorf("%v after %d pauses, then %d", cast.status()["playerState"], n, again)
			}
		})
	}
}
