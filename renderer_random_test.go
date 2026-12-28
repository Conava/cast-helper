package main

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

// Commands and what goes wrong on a device, in any order: in the end, the device
// has to play what clients are shown.
func TestAnyOrderOfCommandsEndsInStep(t *testing.T) {
	setFor(t, &repeatTime, 80*time.Millisecond)
	setFor(t, &gapTime, 60*time.Millisecond)
	setFor(t, &orderTimeout, 300*time.Millisecond)
	setFor(t, &refuseTime, 200*time.Millisecond)
	for seed := range int64(12) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) { playAnyOrder(t, rand.New(rand.NewSource(seed))) })
	}
}

func playAnyOrder(t *testing.T, r *rand.Rand) {
	f := newFakeTVRenderer(t)
	f.goesOnWithOld, f.playsByItself, f.emptyNextStops = r.Intn(2) == 0, r.Intn(4) == 0, r.Intn(2) == 0
	f.seekSticks, f.hideURI = r.Intn(3) == 0, r.Intn(4) == 0
	var q []queueSource
	for i := range 6 {
		name := string(rune('a' + i))
		if r.Intn(3) == 0 {
			q = append(q, photo(t, name+".jpg"))
		} else {
			q = append(q, song(t, name+".mp3"))
		}
	}
	cast := castTo(t, f, queueOptions{Interval: 1, Repeat: "show"}, 0, q...)
	cast.playing(t, 0)
	over := func() bool { // a song that ends in its middle was stopped on the device
		select {
		case <-cast.ended:
			return true
		default:
			return false
		}
	}
	var log []string
	send := func(c command) {
		log = append(log, fmt.Sprint(c.Cmd, " ", c.Index, c.Position))
		cast.control(c)
	}
	for i := 0; i < 60 && !over(); i++ {
		switch r.Intn(14) {
		case 0:
			send(command{Cmd: "next"})
		case 1:
			send(command{Cmd: "previous"})
		case 2:
			send(command{Cmd: "pause"})
		case 3:
			send(command{Cmd: "resume"})
		case 4:
			send(command{Cmd: "seek", Position: float64(r.Intn(100))})
		case 5:
			send(command{Cmd: "jump", Index: r.Intn(7)})
		case 6:
			send(command{Cmd: "slideshow", Interval: r.Intn(2)})
		case 7:
			longer := append([]queueSource{q[r.Intn(len(q))]}, q...)
			send(command{Cmd: "edit", sources: longer[:6], Index: r.Intn(len(q))})
		case 8:
			send(command{Cmd: "repeat", Repeat: []string{"show", "item"}[r.Intn(2)]})
		case 9:
			action := []string{"Play", "Stop", "SetAVTransportURI", "Seek", "Pause", "GetTransportInfo", "SetNextAVTransportURI"}[r.Intn(7)]
			log = append(log, "lose "+action)
			f.set(func() { f.hang[action]++ })
		case 10:
			log = append(log, "forget to play")
			f.set(func() { f.forgetsPlay = 1 })
		case 11:
			log = append(log, "end of the song")
			f.goOn()
		default:
			time.Sleep(time.Duration(r.Intn(60)) * time.Millisecond)
		}
	}
	f.set(func() { clear(f.hang); f.forgetsPlay = 0 })
	send(command{Cmd: "slideshow"}) // nothing moves on by itself any more
	send(command{Cmd: "repeat", Repeat: "item"})
	inStep := func() bool {
		cast.mu.Lock()
		it := cast.items[cast.index]
		phase, state, uri, isPhoto := cast.phase, cast.st.PlayerState, it.media.url, it.photo()
		cast.mu.Unlock()
		return phase == "casting" && f.has(func() bool {
			return f.uri == uri && (isPhoto || f.sounds == uri && state != "" && playerStates[f.state] == state)
		})
	}
	settled := func() bool {
		for range 5 {
			if !inStep() {
				return false
			}
			time.Sleep(2 * rendererPoll)
		}
		return true
	}
	for end := time.Now().Add(20 * time.Second); !over() && !settled(); {
		if time.Now().After(end) {
			st := cast.status()
			t.Fatalf("shows %v, %v, %v, and the device is %s with %s, playing %s\n%q\n%v", st["index"], st["phase"], st["playerState"], f.state, f.uri, f.sounds, log, f.did())
		}
	}
}
