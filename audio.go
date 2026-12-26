package main

import (
	"bufio"
	"log"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// "TV only" sound: the helper's capture stream is itself a sink, so PipeWire
// removes it with the helper's connection however the helper ends. It becomes
// the default only through the runtime key default.audio.sink, which
// WirePlumber never saves and recomputes from the user's configured default
// once the sink is gone. Nothing needs restoring.
const sinkName = "dux_cast"

func audioPipelineFor(target string) string {
	src := "pipewiresrc stream-properties=props,stream.capture.sink=true"
	if target != "both" {
		// String-typed values: GstStructure writes a plain false as FALSE, which
		// WirePlumber ignores. always-process starts the node before anything
		// plays; without it pipewiresrc waits and fails after 30 s.
		src = `pipewiresrc stream-properties="props,media.class=Audio/Sink,node.name=` + sinkName +
			`,node.description=Cast,state.restore-props=(string)false,node.always-process=(string)true"`
	}
	return src + " ! audioconvert ! audioresample ! audio/x-raw,rate=48000,channels=2 ! " +
		"opusenc name=enc bitrate=128000 frame-size=10 ! appsink name=out sync=false"
}

// holdDefault keeps the cast sink the default while the user's configured
// default stays what it was. Plugging in a device makes WirePlumber recompute
// the runtime default; a changed configured default means the user picked an
// output, and then the speakers win.
func holdDefault() (stop func()) {
	cmd := exec.Command("pw-metadata", "-m", "-n", "default", "0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		log.Printf("audio: %v, sound stays on this computer", err)
		return func() {}
	}
	go func() {
		var h holder
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			key, value, ok := parseUpdate(sc.Text())
			if !ok || !h.update(key, value) {
				continue
			}
			exec.Command("pw-metadata", "-n", "default", "0", "default.audio.sink",
				`{"name":"`+sinkName+`"}`, "Spa:String:JSON").Run()
		}
	}()
	return func() {
		cmd.Process.Kill()
		cmd.Wait()
	}
}

type holder struct {
	configured, initial string
	seenConfigured      bool
}

// update records one metadata change and says whether to claim the default.
func (h *holder) update(key, value string) bool {
	switch key {
	case "default.configured.audio.sink":
		if !h.seenConfigured {
			h.initial, h.seenConfigured = value, true
		}
		h.configured = value
		return false
	case "default.audio.sink":
		// ponytail: no brake; WirePlumber only recomputes on device or
		// configured-default changes, so nothing ping-pongs with it.
		return value != sinkName && h.configured == h.initial
	}
	return false
}

var updateRe = regexp.MustCompile(`^update: id:0 key:'([^']*)' value:'(.*)' type:'[^']*'$`)
var nameRe = regexp.MustCompile(`"name"\s*:\s*"([^"]*)"`)

// parseUpdate reads a pw-metadata line; value is the node name, "" if unset.
func parseUpdate(line string) (key, value string, ok bool) {
	m := updateRe.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return "", "", false
	}
	if n := nameRe.FindStringSubmatch(m[2]); n != nil {
		value = n[1]
	}
	return m[1], value, true
}

// startSound starts the audio pipeline without a clock, like the screen's. The
// clock of pipewiresrc jumps from 0 to the uptime while the stream starts. When
// the pipeline took its start time before that, the source waits one uptime
// before it passes on the second buffer, and the cast stays silent.
func startSound(target string) (*gstPipeline, error) {
	return startPipeline(audioPipelineFor(target), true, false, nil)
}

// opusSilence is a packet of digital silence in the format of the audio pipeline.
var opusSilence = []byte{0xf4, 0xff, 0xfe}

const (
	soundPacket  = 10 * time.Millisecond // opusenc's frame-size
	soundSamples = 480                   // in one packet at 48 kHz
	// Longer than PipeWire's largest quantum (8192 samples), so that the pause
	// between two buffers is never a gap.
	soundGap = 250 * time.Millisecond
)

// sendSound sends the captured packets, and silence while none come. An app that
// is stopped while it plays (SIGSTOP, a debugger) can keep its PipeWire graph from
// finishing a cycle, and the capture in it gets nothing, not even silence. Some
// TVs freeze the picture for good a few seconds after the sound stops.
//
// PipeWire delivers a buffer of several packets at once. Silence continues from
// the first packet of the last buffer, so the next captured one is on time again.
func sendSound(pull func() ([]byte, error), rtpNow func(time.Time) uint32, send func(packet []byte, rtp uint32)) {
	captured := make(chan []byte)
	go func() {
		defer close(captured)
		for {
			p, err := pull()
			if err != nil {
				return
			}
			captured <- p
		}
	}()

	burst := time.Now() // when the last buffer began to arrive
	sent := 0           // packets since then
	rtp := rtpNow(burst)
	next := func(p []byte) {
		send(p, rtp)
		rtp += soundSamples
		sent++
	}
	fill := func(now time.Time) {
		for due := int((now.Sub(burst) + soundPacket/2) / soundPacket); sent < due; {
			next(opusSilence)
		}
	}

	tick := time.NewTicker(soundPacket)
	defer tick.Stop()
	// Ticks since the last captured packet. Unlike the time, they don't add up
	// while the whole helper is held up and captured packets are waiting.
	idle := 0
	started, silent := false, false
	var last time.Time
	for {
		select {
		case p, ok := <-captured:
			if !ok {
				return
			}
			now := time.Now()
			switch {
			case silent:
				log.Print("audio: sound is captured again")
				fill(now)
			case !started:
				rtp = rtpNow(now)
			}
			if silent || now.Sub(last) > soundPacket/2 {
				burst, sent = now, 0
			}
			started, silent, idle, last = true, false, 0, now
			next(p)
		case now := <-tick.C:
			if idle++; !silent && idle > int(soundGap/soundPacket) {
				log.Printf("audio: no sound captured for %v, sending silence", soundGap)
				silent = true
			}
			if silent {
				fill(now)
			}
		}
	}
}
