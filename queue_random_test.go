package main

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

// Commands on a Chromecast in any order, with items that can't be prepared or
// loaded: in the end, the TV has to play what clients are shown.
func TestAnyOrderOfCommandsOnAChromecastEndsInStep(t *testing.T) {
	isolate(t)
	for seed := range int64(12) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) { playAnyOrderOnAChromecast(t, rand.New(rand.NewSource(seed))) })
	}
}

func playAnyOrderOnAChromecast(t *testing.T, r *rand.Rand) {
	const bad = "bad.mp4"
	tv := newFakeTV(t)
	tv.fails = bad
	q := []string{linkA, linkB, photoA, photoB, "/nonexistent/x.mp4", "http://127.0.0.1:1/" + bad, linkA + "?2"}
	r.Shuffle(len(q), func(i, j int) { q[i], q[j] = q[j], q[i] })
	c := startCastOn(t, tv, queueOptions{Interval: 1, Repeat: "show"}, 0, q...)
	var log []string
	send := func(cmd command) {
		log = append(log, fmt.Sprint(cmd.Cmd, " ", cmd.Index, cmd.Position))
		c.control(cmd)
	}
	for range 60 {
		switch r.Intn(12) {
		case 0, 1:
			send(command{Cmd: "next"})
		case 2:
			send(command{Cmd: "previous"})
		case 3:
			send(command{Cmd: "jump", Index: r.Intn(8)})
		case 4, 5:
			send(command{Cmd: "pause"})
		case 6:
			send(command{Cmd: "resume"})
		case 7:
			send(command{Cmd: "seek", Position: float64(r.Intn(90))})
		case 8:
			longer := append([]string{q[r.Intn(len(q))]}, q...)
			send(command{Cmd: "edit", sources: asSources(longer[:len(q)]...), Index: r.Intn(len(q))})
		case 9:
			tv.mu.Lock()
			end := tv.send
			if n := len(tv.loads); n > 0 && strings.HasSuffix(tv.loads[n-1], ".jpg") {
				end = nil // a photo has none
			}
			tv.mu.Unlock()
			if end != nil {
				log = append(log, "end of the item")
				end(map[string]any{"playerState": "IDLE", "idleReason": "FINISHED"})
			}
		default:
			time.Sleep(time.Duration(r.Intn(40)) * time.Millisecond)
		}
	}
	send(command{Cmd: "repeat", Repeat: "item"})
	inStep := func() bool {
		_, loads := tv.log()
		shown := c.status()["playerState"]
		c.mu.Lock()
		defer c.mu.Unlock()
		it := c.items[c.index]
		if c.phase != "casting" {
			return false
		}
		if shown == "IDLE" { // nothing follows a last item that failed
			return it.status == "failed" || it.title == bad
		}
		state := "PLAYING"
		if c.paused {
			state = "PAUSED"
		}
		return it == c.loaded && len(loads) > 0 && strings.HasSuffix(it.source, "/"+loads[len(loads)-1]) && (it.photo() || shown == state)
	}
	for end := time.Now().Add(20 * time.Second); !inStep() || early(func() bool { return !inStep() }); time.Sleep(10 * time.Millisecond) {
		select {
		case <-c.ended:
			t.Fatalf("ended with %q\n%q", c.code, log)
		default:
		}
		if time.Now().After(end) {
			_, loads := tv.log()
			t.Fatalf("state %v, the TV loaded %q\n%q", c.status(), loads, log)
		}
	}
}

// Over any mix of moves between Chromecasts and renderers, each step counts once.
func TestAnyOrderOfMovesCountsEachStepOnce(t *testing.T) {
	isolate(t)
	for seed := range int64(8) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) { moveInAnyOrder(t, rand.New(rand.NewSource(seed))) })
	}
}

func moveInAnyOrder(t *testing.T, r *rand.Rand) {
	chromecast := func(id string) device {
		return device{ID: id, Host: "localhost", Port: newFakeTV(t).port, Protocols: []string{"chromecast"}}
	}
	a, b := newFakeRenderer(t, "Study", false), newFakeRenderer(t, "Attic", false)
	a.delay, b.delay = time.Duration(r.Intn(15))*time.Millisecond, time.Duration(r.Intn(15))*time.Millisecond
	h, c, _ := castClient(t, chromecast("tv"), chromecast("tv2"))
	h.setFound(t.Context(), "upnp", []device{a.device(), b.device()}, nil)
	ids := []string{"tv", "dlna:Study", "tv2", "dlna:Attic"}
	const songs = 5
	var items []commandItem
	for i := range songs {
		items = append(items, commandItem{Path: song(t, fmt.Sprintf("%d.mp3", i)).Source})
	}
	at, want := r.Intn(len(ids)), 0
	h.handle(command{Cmd: "queue", Device: ids[at], Items: items, Repeat: "show"}, c)
	var log []string
	send := func(cmd command) {
		log = append(log, fmt.Sprint(cmd.Cmd, " ", cmd.Index, cmd.Device))
		h.handle(cmd, c)
	}
	for range 40 {
		switch r.Intn(9) {
		case 0, 1:
			want++
			send(command{Cmd: "next"})
		case 2:
			want += songs - 1
			send(command{Cmd: "previous"})
		case 3:
			want = r.Intn(songs)
			send(command{Cmd: "jump", Index: want})
		case 4:
			send(command{Cmd: "pause"})
		case 5:
			send(command{Cmd: "seek", Position: 20})
		case 6, 7:
			at = (at + 1 + r.Intn(len(ids)-1)) % len(ids)
			send(command{Cmd: "move", Device: ids[at]})
		default:
			time.Sleep(time.Duration(r.Intn(80)) * time.Millisecond)
		}
	}
	arrived := func() bool {
		s := h.current()
		if s == nil {
			return false
		}
		st := s.status()
		return st["index"] == want%songs && st["phase"] == "casting" && st["device"] == ids[at]
	}
	for end := time.Now().Add(20 * time.Second); !arrived() || early(func() bool { return !arrived() }); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("want song %d on %s, state %v\n%q", want%songs, ids[at], h.stateEvent()["session"], log)
		}
	}
}

// Over any mix of moves, the last pause or resume counts, on the device too.
func TestAnyOrderOfPausesOverMovesEndsInStep(t *testing.T) {
	isolate(t)
	setFor(t, &unreachableAfter, time.Hour) // the fake TV fetches nothing
	for seed := range int64(8) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) { pauseInAnyOrder(t, rand.New(rand.NewSource(seed))) })
	}
}

func pauseInAnyOrder(t *testing.T, r *rand.Rand) {
	renderers := map[string]*fakeRenderer{"dlna:Study": newFakeRenderer(t, "Study", false), "sonos:Attic": newFakeRenderer(t, "Attic", true)}
	var found []device
	for _, id := range []string{"dlna:Study", "sonos:Attic"} {
		f := renderers[id]
		f.duration, f.delay = 1000, time.Duration(r.Intn(20))*time.Millisecond
		if r.Intn(2) == 0 { // it can only be paused or moved once it plays
			f.after = func(action string) {
				switch {
				case action == "Play" && f.state == "PLAYING":
					f.state, f.refuses["Pause"], f.refuses["Seek"] = "TRANSITIONING", "701", "701"
				case action == "GetTransportInfo" && f.state == "TRANSITIONING":
					f.state = "PLAYING"
					delete(f.refuses, "Pause")
					delete(f.refuses, "Seek")
				}
			}
		}
		found = append(found, f.device())
	}
	chromecast := func(id string) device {
		return device{ID: id, Host: "localhost", Port: newFakeTV(t).port, Protocols: []string{"chromecast"}}
	}
	h, c, _ := castClient(t, chromecast("tv"), chromecast("tv2"))
	h.setFound(t.Context(), "upnp", found, nil)
	ids := []string{"tv", "dlna:Study", "tv2", "sonos:Attic"}
	at, want := r.Intn(len(ids)), "PLAYING"
	h.handle(command{Cmd: "queue", Device: ids[at], Items: []commandItem{{Path: song(t, "a.mp3").Source}}}, c)
	var log []string
	send := func(cmd command) {
		log = append(log, fmt.Sprint(cmd.Cmd, " ", cmd.Position, cmd.Device))
		h.handle(cmd, c)
	}
	for range 25 {
		switch r.Intn(6) {
		case 0:
			want = "PAUSED"
			send(command{Cmd: "pause"})
		case 1:
			want = "PLAYING"
			send(command{Cmd: "resume"})
		case 2:
			send(command{Cmd: "seek", Position: float64(r.Intn(300))})
		case 3:
			at = (at + 1 + r.Intn(len(ids)-1)) % len(ids)
			send(command{Cmd: "move", Device: ids[at]})
		default:
			time.Sleep(time.Duration(r.Intn(120)) * time.Millisecond)
		}
	}
	f := renderers[ids[at]]
	inStep := func() bool {
		s := h.current()
		if s == nil {
			return false
		}
		st := s.status()
		return st["device"] == ids[at] && st["phase"] == "casting" && st["playerState"] == want && st["paused"] == (want == "PAUSED") &&
			(f == nil || f.has(func() bool { return playerStates[f.state] == want }))
	}
	for end := time.Now().Add(20 * time.Second); !inStep() || early(func() bool { return !inStep() }); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			var did []string
			if f != nil {
				did = f.did()
			}
			t.Fatalf("want %s on %s, state %v\n%q\n%v", want, ids[at], h.stateEvent()["session"], log, did)
		}
	}
}
