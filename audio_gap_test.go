package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

type sentSound struct {
	at     time.Duration
	rtp    uint32
	silent bool
}

// soundRun feeds sendSound with bursts of packets at the times PipeWire would
// deliver them, and returns what it sent. playing says whether the capture
// delivers at that time.
func soundRun(t *testing.T, length, quantum time.Duration, playing func(at time.Duration) bool) (sent []sentSound) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var captured, delivered time.Duration
		pull := func() ([]byte, error) {
			for captured-delivered < 10*time.Millisecond {
				time.Sleep(time.Until(start.Add((time.Since(start)/quantum + 1) * quantum)))
				at := time.Since(start)
				if at > length {
					return nil, io.EOF
				}
				if playing(at) {
					captured += quantum
				}
			}
			delivered += 10 * time.Millisecond
			return []byte("sound"), nil
		}
		rtpNow := func(now time.Time) uint32 { return uint32(now.Sub(start).Seconds() * 48000) }
		sendSound(pull, rtpNow, func(p []byte, rtp uint32) {
			sent = append(sent, sentSound{time.Since(start), rtp, !bytes.Equal(p, []byte("sound"))})
		})
	})
	return sent
}

// checkSound fails unless the timestamps are continuous and no pause between
// two packets is longer than longest.
func checkSound(t *testing.T, sent []sentSound, longest time.Duration) {
	t.Helper()
	for i := 1; i < len(sent); i++ {
		if step := sent[i].rtp - sent[i-1].rtp; step != 480 {
			t.Fatalf("timestamp step of %d after packet %d, want 480", step, i-1)
		}
		if pause := sent[i].at - sent[i-1].at; pause > longest {
			t.Fatalf("no packet for %v from %v on", pause, sent[i-1].at)
		}
	}
}

func TestSoundWithoutGapsIsSentUnchanged(t *testing.T) {
	for _, samples := range []int{64, 1024, 2048, 8192} {
		quantum := time.Duration(samples) * time.Second / 48000
		sent := soundRun(t, time.Minute, quantum, func(time.Duration) bool { return true })
		checkSound(t, sent, max(quantum, 11*time.Millisecond))
		for _, s := range sent {
			if s.silent {
				t.Fatalf("quantum %d: silence sent at %v", samples, s.at)
			}
		}
		if want := int((time.Minute - 2*quantum) / (10 * time.Millisecond)); len(sent) < want {
			t.Errorf("quantum %d: %d packets sent, want at least %d", samples, len(sent), want)
		}
		if lag := meanLag(sent[:1], 0, time.Minute); lag < 0 || lag > time.Millisecond {
			t.Errorf("quantum %d: the first packet has a timestamp %v before its arrival", samples, lag)
		}
	}
}

func TestSilenceFillsAGapInTheSound(t *testing.T) {
	const quantum = 1024 * time.Second / 48000
	sent := soundRun(t, 60*time.Second, quantum, func(at time.Duration) bool { return at < 10*time.Second || at > 55*time.Second })
	checkSound(t, sent, 300*time.Millisecond)
	silent := 0
	for _, s := range sent {
		if s.silent {
			silent++
			if s.at < 10*time.Second || s.at > 55*time.Second+quantum {
				t.Fatalf("silence sent at %v, while sound was captured", s.at)
			}
		}
	}
	if silent < 4490 || silent > 4510 {
		t.Errorf("%d packets of silence for a gap of 45 s, want about 4500", silent)
	}
}

// meanLag is how much later than their timestamps the packets between two times
// were sent on average.
func meanLag(sent []sentSound, from, to time.Duration) time.Duration {
	var sum, n time.Duration
	for _, s := range sent {
		if s.at >= from && s.at < to {
			sum += s.at - time.Duration(s.rtp)*time.Second/48000
			n++
		}
	}
	return sum / max(n, 1)
}

func TestSoundIsInSyncAfterGaps(t *testing.T) {
	for _, samples := range []int{256, 1024, 2048} {
		quantum := time.Duration(samples) * time.Second / 48000
		for gap := 300 * time.Millisecond; gap < 3*time.Second; gap += 37 * time.Millisecond {
			sent := soundRun(t, 7*time.Second, quantum, func(at time.Duration) bool {
				return at < 2*time.Second || at > 2*time.Second+gap
			})
			before, after := meanLag(sent, time.Second, 2*time.Second), meanLag(sent, 6*time.Second, 7*time.Second)
			if d := after - before; d < -20*time.Millisecond || d > 20*time.Millisecond {
				t.Errorf("quantum %d, gap of %v: sound lags %v afterwards, %v before", samples, gap, after, before)
			}
		}
	}
}

func TestSilenceIsSentWhenNoSoundEverArrives(t *testing.T) {
	sent := soundRun(t, 10*time.Second, 20*time.Millisecond, func(at time.Duration) bool { return at > 8*time.Second })
	if len(sent) < 990 || sent[0].at > 300*time.Millisecond {
		t.Fatalf("%d packets sent in 10 s, want about 1000 from the start on", len(sent))
	}
	checkSound(t, sent, 300*time.Millisecond)
}

// TestSilencePacket needs GStreamer: the packet has to be what the encoder makes
// of silence, in the format of the stream.
func TestSilencePacket(t *testing.T) {
	p, err := startGstPipeline("audiotestsrc wave=silence num-buffers=20 ! audio/x-raw,rate=48000,channels=2 ! " +
		"opusenc name=enc bitrate=128000 frame-size=10 ! appsink name=out sync=false")
	if err != nil {
		t.Skip(err)
	}
	defer p.Stop()
	var last []byte
	for {
		b, err := p.Pull()
		if err != nil {
			break
		}
		last = b
	}
	if !bytes.Equal(last, opusSilence) {
		t.Errorf("the encoder sends %x for silence, want %x", last, opusSilence)
	}
}

const privatePipeWire = `
context.properties = { core.daemon = true core.name = pipewire-0 }
context.spa-libs = { audio.* = audioconvert/libspa-audioconvert support.* = support/libspa-support }
context.modules = [
	{ name = libpipewire-module-protocol-native }
	{ name = libpipewire-module-metadata }
	{ name = libpipewire-module-spa-node-factory }
	{ name = libpipewire-module-client-node }
	{ name = libpipewire-module-access }
	{ name = libpipewire-module-adapter }
	{ name = libpipewire-module-link-factory }
]
context.objects = [
	{ factory = metadata args = { metadata.name = default } }
	{ factory = spa-node-factory args = { factory.name = support.node.driver node.name = Dummy-Driver node.group = pipewire.dummy priority.driver = 20000 } }
]
`

const privateClient = `
context.properties = { }
context.spa-libs = { audio.* = audioconvert/libspa-audioconvert support.* = support/libspa-support }
context.modules = [
	{ name = libpipewire-module-protocol-native }
	{ name = libpipewire-module-client-node }
	{ name = libpipewire-module-adapter }
	{ name = libpipewire-module-metadata }
]
stream.properties = { adapter.auto-port-config = { mode = dsp } }
`

// TestSoundGoesOnWhileAnAppIsStopped needs PipeWire and GStreamer. It runs a
// PipeWire of its own that knows no hardware, in a child process so that its
// address is in the environment from the start.
func TestSoundGoesOnWhileAnAppIsStopped(t *testing.T) {
	if os.Getenv("CAST_TEST_PIPEWIRE") != "" {
		soundWithStoppedApp(t)
		return
	}
	for _, tool := range []string{"pipewire", "pw-link", "pw-loopback"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}
	if !hasElement("pipewiresrc") || !hasElement("opusenc") {
		t.Skip("no pipewiresrc or opusenc")
	}
	dir, err := os.MkdirTemp("", "pw") // a socket path has to be short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	os.WriteFile(filepath.Join(dir, "pipewire.conf"), []byte(privatePipeWire), 0o644)
	os.WriteFile(filepath.Join(dir, "client.conf"), []byte(privateClient), 0o644)
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), "CAST_TEST_PIPEWIRE=1", "PIPEWIRE_CONFIG_DIR="+dir, "PIPEWIRE_RUNTIME_DIR="+dir,
		"XDG_RUNTIME_DIR="+dir, "PIPEWIRE_REMOTE="+filepath.Join(dir, "pipewire-0"))
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
}

func soundWithStoppedApp(t *testing.T) {
	run := func(name string, args ...string) *exec.Cmd {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		return cmd
	}
	eventually := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not within 10 s: %s", what)
			}
		}
	}
	ports := func(flag, node string) (found []string) {
		out, _ := exec.Command("pw-link", flag).Output()
		for _, l := range strings.Fields(string(out)) {
			if strings.HasPrefix(l, node+":") {
				found = append(found, l)
			}
		}
		return found
	}

	run("pipewire")
	eventually("PipeWire runs", func() bool { return exec.Command("pw-link", "-o").Run() == nil })
	pipe, err := startSound("tv")
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Stop()
	if clock := pipelineClock(t, pipe); clock != 0 {
		gstObjectUnref(clock)
		t.Error("the audio pipeline has a clock, which can keep it from starting")
	}
	// Its streams run in PipeWire's realtime loop like those of most players. A
	// stopped one keeps the graph from finishing its cycle.
	app := run("pw-loopback", "-n", "app")
	eventually("both have ports", func() bool { return len(ports("-o", "output.app")) == 2 && len(ports("-i", sinkName)) == 2 })
	in := ports("-i", sinkName)
	for i, out := range ports("-o", "output.app") {
		if b, err := exec.Command("pw-link", out, in[i]).CombinedOutput(); err != nil {
			t.Fatalf("pw-link: %v: %s", err, b)
		}
	}

	var captured atomic.Int32
	start := time.Now()
	sound := make(chan sentSound, 10000)
	go sendSound(func() ([]byte, error) {
		b, err := pipe.Pull()
		captured.Add(1)
		return b, err
	}, func(now time.Time) uint32 { return uint32(now.Sub(start).Seconds() * 48000) },
		func(_ []byte, rtp uint32) { sound <- sentSound{at: time.Since(start), rtp: rtp} })

	time.Sleep(time.Second)
	if n := captured.Load(); n < 50 {
		t.Fatalf("only %d packets captured in the first second", n)
	}
	app.Process.Signal(syscall.SIGSTOP)
	time.Sleep(200 * time.Millisecond)
	atStop := captured.Load()
	time.Sleep(2 * time.Second)
	if n := captured.Load() - atStop; n > 5 {
		t.Fatalf("%d packets captured while the app is stopped, so this shows nothing", n)
	}
	app.Process.Signal(syscall.SIGCONT)
	time.Sleep(time.Second)
	if n := captured.Load() - atStop; n < 50 {
		t.Fatalf("only %d packets captured in the second after the app went on", n)
	}

	var sent []sentSound
	for len(sound) > 0 {
		sent = append(sent, <-sound)
	}
	checkSound(t, sent, 500*time.Millisecond)
	end := sent[len(sent)-1].at
	before, after := meanLag(sent, 500*time.Millisecond, time.Second), meanLag(sent, end-500*time.Millisecond, end)
	t.Logf("%d packets sent, %d captured, lag %v before the app was stopped and %v after", len(sent), captured.Load(), before, after)
	if d := after - before; d < -30*time.Millisecond || d > 30*time.Millisecond {
		t.Errorf("the sound lags %v after the app went on, %v before", after, before)
	}
}
