package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// TestEncoderControl needs GStreamer and a VA encoder; it checks that a key
// frame can be forced and the bitrate changed while the pipeline runs.
func TestEncoderControl(t *testing.T) {
	p, err := startGstPipeline("videotestsrc is-live=true pattern=ball ! video/x-raw,width=640,height=360,framerate=30/1 ! " +
		"vapostproc ! vah264enc name=enc aud=true b-frames=0 key-int-max=300 rate-control=cbr bitrate=4000 ! " +
		"h264parse config-interval=-1 ! video/x-h264,stream-format=byte-stream,alignment=au ! appsink name=out sync=false")
	if err != nil {
		t.Skip(err)
	}
	defer p.Stop()

	type au struct {
		at   time.Time
		size int
		key  bool
	}
	aus := make(chan au, 1000)
	go readAccessUnits(p, nalCodec{}, func(b []byte, key bool) { aus <- au{time.Now(), len(b), key} })
	collect := func(d time.Duration) (keys, bytes int) {
		end := time.After(d)
		for {
			select {
			case a := <-aus:
				if a.key {
					keys++
				}
				bytes += a.size
			case <-end:
				return
			}
		}
	}

	collect(time.Second) // skip the first key frame and the encoder warming up
	asked := time.Now()
	p.KeyFrame()
	for a := range aus {
		if a.key {
			t.Logf("forced key frame after %v", a.at.Sub(asked).Round(time.Millisecond))
			break
		}
		if a.at.Sub(asked) > time.Second {
			t.Fatal("no key frame within 1 s of asking (GOP is 10 s)")
		}
	}

	_, high := collect(2 * time.Second)
	p.SetBitrate(500)
	collect(500 * time.Millisecond)
	_, low := collect(2 * time.Second)
	t.Logf("2 s at 4000 kbit/s: %d bytes, at 500 kbit/s: %d bytes", high, low)
	if low*3 > high {
		t.Fatal("output did not shrink after lowering the bitrate")
	}
}

// TestForcedKeyFrames needs GStreamer and VA encoders. Every request has to
// bring a frame a receiver can start from, in both codecs.
func TestForcedKeyFrames(t *testing.T) {
	for _, codec := range []string{"h264", "hevc"} {
		t.Run(codec, func(t *testing.T) {
			pp, enc, ok := vaElements(codec)
			if !ok {
				t.Skip("no VA encoder")
			}
			parse, caps := "h264parse", "video/x-h264"
			if codec == "hevc" {
				parse, caps = "h265parse", "video/x-h265"
			}
			p, err := startGstPipeline(fmt.Sprintf("videotestsrc is-live=true pattern=ball ! video/x-raw,width=640,height=360,framerate=30/1 ! "+
				"%s ! %s name=enc aud=true b-frames=0 key-int-max=300 rate-control=cbr bitrate=4000 ! "+
				"%s config-interval=-1 ! %s,stream-format=byte-stream,alignment=au ! appsink name=out sync=false", pp, enc, parse, caps))
			if err != nil {
				t.Fatal(err)
			}
			defer p.Stop()
			keys := make(chan bool, 1000)
			go readAccessUnits(p, nalCodec{hevc: codec == "hevc"}, func(_ []byte, key bool) { keys <- key })
			await := func(what string) {
				t.Helper()
				for i, timeout := 0, time.After(3*time.Second); ; i++ {
					select {
					case key := <-keys:
						if key {
							t.Logf("%s after %d frames", what, i)
							return
						}
					case <-timeout:
						t.Fatalf("no %s within 3 s (GOP is 10 s)", what)
					}
				}
			}
			await("first key frame")
			for range 3 {
				time.Sleep(300 * time.Millisecond)
				for len(keys) > 0 {
					<-keys
				}
				p.KeyFrame()
				await("forced key frame")
			}
			set(t, &gstVersion, func(major, minor, micro, nano *uint32) { *major, *minor, *micro, *nano = 1, 24, 2, 0 })
			var restarts int
			setArg := gstUtilSetObjectArg
			set(t, &gstUtilSetObjectArg, func(obj uintptr, name, value string) {
				if name == "target-usage" {
					restarts++
				}
				setArg(obj, name, value)
			})
			time.Sleep(300 * time.Millisecond)
			for len(keys) > 0 {
				<-keys
			}
			p.KeyFrame()
			await("key frame on GStreamer 1.24.2")
			if restarts != 1 {
				t.Errorf("target-usage set %d times, want 1", restarts)
			}
		})
	}
}

// TestForcedKeyFramesWithoutVA needs GStreamer and x264. NVENC and the CPU
// encoders have no target-usage, so on an old GStreamer too they are asked with
// the event.
func TestForcedKeyFramesWithoutVA(t *testing.T) {
	needElements(t, "videotestsrc", "x264enc", "h264parse")
	p, err := startGstPipeline("videotestsrc is-live=true ! video/x-raw,format=NV12,width=320,height=180,framerate=30/1 ! " +
		"x264enc name=enc tune=zerolatency aud=true key-int-max=300 ! h264parse config-interval=-1 ! " +
		"video/x-h264,stream-format=byte-stream,alignment=au ! appsink name=out sync=false")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	set(t, &gstVersion, func(major, minor, micro, nano *uint32) { *major, *minor, *micro, *nano = 1, 24, 2, 0 })
	keys := make(chan bool, 1000)
	go readAccessUnits(p, nalCodec{}, func(_ []byte, key bool) { keys <- key })
	await := func(what string) {
		t.Helper()
		for timeout := time.After(5 * time.Second); ; {
			select {
			case key := <-keys:
				if key {
					return
				}
			case <-timeout:
				t.Fatalf("no %s within 5 s (GOP is 10 s)", what)
			}
		}
	}
	await("first key frame")
	p.KeyFrame()
	await("forced key frame")
}

// TestForcesPlainI covers the GStreamer releases around the fix.
func TestForcesPlainI(t *testing.T) {
	for v, want := range map[[3]uint32]bool{{1, 22, 12}: true, {1, 24, 2}: true, {1, 24, 3}: true,
		{1, 24, 4}: false, {1, 24, 13}: false, {1, 26, 0}: false, {1, 28, 10}: false, {2, 0, 0}: false} {
		if got := forcesPlainI(v[0], v[1], v[2]); got != want {
			t.Errorf("forcesPlainI(%v) = %v, want %v", v, got, want)
		}
	}
}

// TestPickVAElements covers the element names GStreamer gives VA devices: the
// first device plain, the others by render node, and low-power encoders.
func TestPickVAElements(t *testing.T) {
	nodes := []string{"/dev/dri/renderD128", "/dev/dri/renderD129"}
	cases := []struct {
		name, codec string
		elements    []string
		pp, enc     string
		ok          bool
	}{
		{"one GPU", "h264", []string{"vapostproc", "vah264enc"}, "vapostproc", "vah264enc", true},
		{"low power only", "hevc", []string{"vapostproc", "vah265lpenc"}, "vapostproc", "vah265lpenc", true},
		{"normal over low power", "h264", []string{"vapostproc", "vah264enc", "vah264lpenc"}, "vapostproc", "vah264enc", true},
		// An NVIDIA GPU on nouveau decodes but can't encode; the Intel one is second.
		{"second GPU encodes", "h264", []string{"vapostproc", "vah264dec", "varenderD129postproc", "varenderD129h264lpenc"},
			"varenderD129postproc", "varenderD129h264lpenc", true},
		{"encoder without its postproc", "h264", []string{"varenderD129h264enc"}, "vapostproc", "vah264enc", false},
		{"nothing", "hevc", nil, "vapostproc", "vah265enc", false},
	}
	for _, c := range cases {
		has := func(n string) bool { return slices.Contains(c.elements, n) }
		pp, enc, ok := pickVAElements(c.codec, nodes, has)
		if pp != c.pp || enc != c.enc || ok != c.ok {
			t.Errorf("%s: got %s %s %v, want %s %s %v", c.name, pp, enc, ok, c.pp, c.enc, c.ok)
		}
	}
}

// TestLetterboxStaysBlack needs GStreamer, a VA encoder and a software H.264
// decoder. A window share changes size mid-stream; the picture must keep its
// aspect inside the fixed encode size, with black borders (zeroed NV12 is
// green). It looks at what the encoder got, as a cast does: with libva before
// 2.21, Mesa gives the CPU only zeroes when it reads a vapostproc surface.
func TestLetterboxStaysBlack(t *testing.T) {
	const w, h = 1280, 720
	pp, enc, ok := vaElements("h264")
	if !ok {
		t.Skip("no VA encoder")
	}
	dec := ""
	switch {
	case hasElement("avdec_h264"):
		dec = "avdec_h264 max-threads=1" // frame threads would hold frames back
	case hasElement("openh264dec"):
		dec = "openh264dec"
	default:
		t.Skip("no software H.264 decoder")
	}
	p, err := startGstPipeline("videotestsrc is-live=true pattern=white ! video/x-raw,format=BGRx,framerate=30/1 ! " +
		"capsfilter name=cf caps=video/x-raw,width=1280,height=720 ! video/x-raw(ANY),pixel-aspect-ratio=1/1 ! " +
		letterbox(pp, w, h) + " ! video/x-raw(memory:VAMemory),format=NV12,width=1280,height=720 ! " +
		enc + " name=enc aud=true b-frames=0 key-int-max=60 rate-control=cbr bitrate=4000 target-usage=" + fmt.Sprint(targetUsage) +
		" ! video/x-h264,profile=main ! h264parse ! " + dec + " ! videoconvert ! video/x-raw,format=NV12 ! appsink name=out sync=false max-buffers=2")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	if _, err := p.Pull(); err != nil {
		t.Fatal(err)
	}
	cf := gstBinGetByName(p.pipe, "cf")
	defer gstObjectUnref(cf)

	// Pixel (x, y) as Y, U, V of the newest frame.
	pixel := func(x, y int) [3]byte {
		var f []byte
		for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); {
			b, err := p.Pull()
			if err != nil {
				t.Fatal(err)
			}
			f = b
		}
		if len(f) < w*h*3/2 {
			t.Fatalf("frame of %d bytes", len(f))
		}
		uv := w*h + y/2*w + x&^1
		return [3]byte{f[y*w+x], f[uv], f[uv+1]}
	}
	white, black := [3]byte{235, 128, 128}, [3]byte{16, 128, 128}
	// The encoder is lossy, so a value can be a few steps off.
	is := func(got, want [3]byte) bool {
		for i := range got {
			if d := int(got[i]) - int(want[i]); d < -4 || d > 4 {
				return false
			}
		}
		return true
	}
	if got := pixel(100, 360); !is(got, white) {
		t.Fatalf("full frame at the side = %v, want white %v", got, white)
	}
	for _, size := range []string{"360,height=720", "1280,height=360", "640,height=720"} {
		gstUtilSetObjectArg(cf, "caps", "video/x-raw,width="+size)
		side, top := pixel(100, 360), pixel(640, 20)
		tall := size != "1280,height=360"
		t.Logf("width=%s: side %v, top %v", size, side, top)
		if tall && !(is(side, black) && is(top, white)) || !tall && !(is(side, white) && is(top, black)) {
			t.Errorf("width=%s: side %v, top %v; want black borders %v around white %v", size, side, top, black, white)
		}
	}
}

// TestRefusedStartSaysWhy needs GStreamer: the reason on the bus belongs to the
// error, because what follows a failed start depends on it.
func TestRefusedStartSaysWhy(t *testing.T) {
	if err := loadGst(); err != nil {
		t.Skip(err)
	}
	p, err := startScreenPipeline("filesrc location=/nonexistent/none name=src ! identity name=enc ! appsink name=out", false)
	if err == nil {
		p.Stop()
		t.Fatal("pipeline started")
	}
	if got := err.Error(); !strings.HasPrefix(got, `pipeline refused to start: Resource not found: No such file "/nonexistent/none"`) {
		t.Errorf("err = %q", got)
	}
}

// TestSinkTemplateCaps needs GStreamer.
func TestSinkTemplateCaps(t *testing.T) {
	if !hasElement("videoconvert") {
		t.Skip("no videoconvert")
	}
	if got := sinkTemplateCaps("videoconvert"); !strings.HasPrefix(got, "video/x-raw") || !strings.Contains(got, "BGRx") {
		t.Errorf("caps = %.200q", got)
	}
	if got := sinkTemplateCaps("nosuchelement"); got != "" {
		t.Errorf("caps of a missing element = %q", got)
	}
}

// TestScreenPipelineIgnoresSourceTime needs GStreamer. A frame stamped an hour
// ahead has to come out right away, stamped with its arrival time.
func TestScreenPipelineIgnoresSourceTime(t *testing.T) {
	p, err := startScreenPipeline("videotestsrc name=src is-live=true ! video/x-raw,width=16,height=16,framerate=60/1 ! "+
		"identity name=enc ! appsink name=out sync=false max-buffers=1", false)
	if err != nil {
		t.Skip(err)
	}
	defer p.Stop()
	pull := func() time.Duration {
		t.Helper()
		sample := gstAppSinkTryPullSample(p.sink, uint64(2*time.Second))
		if sample == 0 {
			t.Fatal("no frame within 2 s")
		}
		defer gstMiniObjectUnref(sample)
		return time.Duration((*gstBuffer)(gstSampleGetBuffer(sample)).pts)
	}
	first := pull()
	began, last := time.Now(), first
	gstUtilSetObjectArg(p.watch.src, "timestamp-offset", "3600000000000")
	for range 10 { // more than the pipeline holds from before the jump
		pts := pull()
		if pts < last || pts-first > time.Since(began)+time.Second {
			t.Fatalf("frame stamped %v after one stamped %v, the first was %v", pts, last, first)
		}
		last = pts
	}
}

// pipelineClock returns a ref to the clock of p, 0 when it has none.
func pipelineClock(t *testing.T, p *gstPipeline) uintptr {
	t.Helper()
	lib, err := purego.Dlopen("libgstreamer-1.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatal(err)
	}
	var getClock func(el uintptr) uintptr
	purego.RegisterLibFunc(&getClock, lib, "gst_element_get_clock")
	return getClock(p.pipe)
}

// TestScreenPipelineHasNoClock needs GStreamer. pipewiresrc offers a clock of
// its own, so having none has to be forced.
func TestScreenPipelineHasNoClock(t *testing.T) {
	const desc = "videotestsrc is-live=true ! identity name=enc ! appsink name=out sync=false"
	p, err := startScreenPipeline(desc, false)
	if err != nil {
		t.Skip(err)
	}
	defer p.Stop()
	plain, err := startGstPipeline(desc)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Stop()
	if clock := pipelineClock(t, p); clock != 0 {
		gstObjectUnref(clock)
		t.Error("the screen pipeline has a clock")
	}
	clock := pipelineClock(t, plain)
	if clock == 0 {
		t.Fatal("a plain pipeline has no clock, so the check above proves nothing")
	}
	gstObjectUnref(clock)
}

func TestSourceWatchObserve(t *testing.T) {
	t0 := time.Unix(1000, 0)
	const capsA, capsB = 0xa, 0xb
	steps := []struct {
		name      string
		caps, mem uintptr
		pass      bool
		release   uintptr
		waiting   bool
	}{
		{"first frame", capsA, 0x10, true, 0, false},
		{"new memory passes", capsA, 0x20, true, capsA, false},
		{"repeat with unchanged caps passes", capsA, 0x20, true, capsA, false},
		{"repeat after a caps change is dropped", capsB, 0x20, false, capsA, true},
		{"and stays dropped", capsB, 0x20, false, capsB, true},
		{"a new frame ends the wait", capsB, 0x30, true, capsB, false},
		{"its repeats pass again", capsB, 0x30, true, capsB, false},
	}
	w := &sourceWatch{}
	for i, s := range steps {
		pass, release := w.observe(s.caps, s.mem, t0.Add(time.Duration(i)*time.Millisecond))
		if waiting := !w.waitSince.IsZero(); pass != s.pass || release != s.release || waiting != s.waiting {
			t.Errorf("%s: pass %v release %#x waiting %v; want %v %#x %v", s.name, pass, release, waiting, s.pass, s.release, s.waiting)
		}
	}

	w = &sourceWatch{}
	w.observe(capsA, 0x10, t0)
	w.observe(capsB, 0x10, t0.Add(time.Second))
	w.observe(capsB, 0x10, t0.Add(2*time.Second))
	if !w.waitSince.Equal(t0.Add(time.Second)) {
		t.Errorf("waitSince = %v, want the time of the caps change", w.waitSince)
	}
}

// TestReconnectForgetsLastFrame needs GStreamer. After a reconnect the first
// frame can have the address of the one before, and has to pass all the same.
func TestReconnectForgetsLastFrame(t *testing.T) {
	if err := loadGst(); err != nil {
		t.Skip(err)
	}
	w := &sourceWatch{src: gstElementFactoryMake("fakesrc", 0)}
	if w.src == 0 {
		t.Skip("no fakesrc")
	}
	defer gstObjectUnref(w.src)
	now := time.Now()
	w.observe(1, 0x10, now)
	if pass, _ := w.observe(2, 0x10, now); pass {
		t.Fatal("a repeat passed after a format change")
	}
	var stopped atomic.Bool
	if !w.reconnectSource(&stopped) {
		t.Fatal("no reconnect")
	}
	if pass, _ := w.observe(2, 0x10, now); !pass {
		t.Error("the first frame after a reconnect was dropped as a repeat")
	}
}

func TestSourceWatchStale(t *testing.T) {
	t0 := time.Unix(1000, 0)
	w := &sourceWatch{}
	w.observe(1, 1, t0)
	if w.stale(t0.Add(time.Hour)) {
		t.Error("stale without a format change")
	}
	w.observe(2, 1, t0)
	if w.stale(t0.Add(staleAfter - 1)) {
		t.Error("stale before staleAfter")
	}
	if !w.stale(t0.Add(staleAfter)) {
		t.Error("not stale after staleAfter")
	}
	if w.stale(t0.Add(2*staleAfter - 1)) {
		t.Error("stale again before another staleAfter")
	}
	if !w.stale(t0.Add(2 * staleAfter)) {
		t.Error("not stale again after another staleAfter")
	}
	w.observe(2, 2, t0.Add(2*staleAfter)) // a new frame ends the wait
	if w.stale(t0.Add(time.Hour)) {
		t.Error("stale after a new frame")
	}
}

func sourceCount() (n int) {
	sources.Range(func(_, _ any) bool { n++; return true })
	return
}

// TestStopWaitsForReconnect needs GStreamer: Stop must wait for a reconnect
// that holds the lock, and no reconnect may change state once Stop returned.
func TestStopWaitsForReconnect(t *testing.T) {
	p, err := startScreenPipeline("videotestsrc is-live=true name=src ! identity name=enc ! appsink name=out sync=false", false)
	if err != nil {
		t.Skip(err)
	}
	defer p.Stop()
	if p.watch == nil {
		t.Fatal("no source watch")
	}
	w := p.watch
	w.reconnect.Lock()
	done := make(chan struct{})
	go func() { p.Stop(); close(done) }()
	select {
	case <-done:
		t.Fatal("Stop returned while a reconnect held the lock")
	case <-time.After(100 * time.Millisecond):
	}
	if p.stopped.Load() {
		t.Error("stopped set before the reconnect finished")
	}
	w.reconnect.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after the reconnect finished")
	}
	if !p.stopped.Load() {
		t.Error("stopped not set after Stop")
	}
	if w.reconnectSource(&p.stopped) {
		t.Error("reconnect ran after Stop")
	}
	if sourceCount() != 0 {
		t.Error("source watch still registered after Stop")
	}
}

// TestFailedStartReleasesWatch needs GStreamer: a pipeline that refuses to
// start names the reason and must not leave its source watch registered.
func TestFailedStartReleasesWatch(t *testing.T) {
	needElements(t, "filesrc", "appsink")
	before := sourceCount()
	p, err := startScreenPipeline("filesrc location=/nonexistent/none name=src ! identity name=enc ! appsink name=out", false)
	if err == nil {
		p.Stop()
		t.Fatal("pipeline started")
	}
	if want := `pipeline refused to start: Resource not found: No such file "/nonexistent/none"`; !strings.HasPrefix(err.Error(), want) {
		t.Errorf("got %v\nwant %s", err, want)
	}
	if got := sourceCount(); got != before {
		t.Errorf("%d source watches registered after a failed start, want %d", got, before)
	}
}

func TestAddReason(t *testing.T) {
	const where = "gstx.c(12): gst_x_start (): /GstPipeline:pipeline0/GstX:x0:"
	for _, c := range []struct{ name, message, debug, want string }{
		{"a reason", "Could not encode stream.", where + "\nFailed to open session", "Could not encode stream: Failed to open session"},
		{"an empty reason", "Could not encode stream.", where + "\n", "Could not encode stream."},
		{"only the place", "Could not encode stream.", where, "Could not encode stream."},
		{"no debug string", "Could not encode stream.", "", "Could not encode stream."},
		{"several lines", "Failed:\n\n0:3: error\n", where + "\n line 1\nline 2\n", "Failed: 0:3: error: line 1 line 2"},
	} {
		if got := addReason(c.message, c.debug); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestErrorsNameTheReason(t *testing.T) {
	needElements(t, "filesrc", "videoconvert")
	captureLog(t)
	run := func(desc string) error { return runGst(t.Context(), desc, nil, nil) }
	await := func(desc string) error {
		p, err := startGstPipeline(desc)
		if err != nil {
			return err
		}
		defer p.Stop()
		return p.awaitOutput(t.Context(), 10*time.Second)
	}
	const notNegotiated = "Internal data stream error: streaming stopped, reason not-negotiated (-4)"
	for _, c := range []struct {
		name  string
		start func(desc string) error
		desc  string
		want  string
	}{
		{"failed negotiation", run, "fakesrc ! videoconvert ! fakesink", notNegotiated},
		{"failed negotiation while mirroring", await, "fakesrc ! videoconvert name=enc ! appsink name=out", notNegotiated},
		{"refused start", run, "filesrc location=/nonexistent/none ! fakesink",
			`pipeline refused to start: Resource not found: No such file "/nonexistent/none"`},
	} {
		if err := c.start(c.desc); err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: got %v\nwant %s", c.name, err, c.want)
		}
	}
}

// A source that never delivers a new frame after a format change is given up
// on after maxReconnects reconnects; a new frame restarts the count.
func TestSourceWatchGivesUpAfterBoundedReconnects(t *testing.T) {
	t0 := time.Unix(1000, 0)
	w := &sourceWatch{bounded: true}
	w.observe(1, 1, t0)
	w.observe(2, 1, t0) // format change, only keepalive repeats follow
	now := t0
	fire := func() bool {
		now = now.Add(staleAfter)
		return w.stale(now)
	}
	for i := 1; i <= maxReconnects; i++ {
		if !fire() || w.exhausted() {
			t.Fatalf("reconnect %d: stale and not exhausted expected", i)
		}
	}
	if !fire() || !w.exhausted() {
		t.Errorf("reconnect %d should exhaust the watch", maxReconnects+1)
	}

	w = &sourceWatch{bounded: true}
	w.observe(1, 1, t0)
	w.observe(2, 1, t0)
	now = t0
	for i := 0; i < maxReconnects; i++ {
		fire()
	}
	w.observe(2, 2, now) // a frame arrives after the last reconnect
	w.observe(3, 2, now) // the next resize stalls again
	for i := 1; i <= maxReconnects; i++ {
		if !fire() || w.exhausted() {
			t.Fatalf("after a new frame, reconnect %d: count should have restarted", i)
		}
	}
}

// A monitor with a static screen can sit without new frames after a mode
// change, and a region is a crop of a monitor with nothing that can close, so
// only a lost window is given up on.
func TestSourceWatchUnboundedForMonitors(t *testing.T) {
	t0 := time.Unix(1000, 0)
	w := &sourceWatch{}
	w.observe(1, 1, t0)
	w.observe(2, 1, t0)
	now := t0
	for i := 0; i <= 3*maxReconnects; i++ {
		now = now.Add(staleAfter)
		w.stale(now)
	}
	if w.exhausted() {
		t.Error("a watch not bound to a window gave up")
	}
	for st, want := range map[uint32]bool{0: false, sourceMonitor: false, sourceWindow: true, 4: false} {
		if got := reconnectsBounded(st); got != want {
			t.Errorf("reconnectsBounded(%d) = %v, want %v", st, got, want)
		}
	}
	for st, want := range map[uint32]bool{0: false, sourceMonitor: false, sourceWindow: true, 4: true} {
		if got := isWindowOrRegion(st); got != want {
			t.Errorf("isWindowOrRegion(%d) = %v, want %v", st, got, want)
		}
	}
}

// TestSourceWatchLostSignals needs GStreamer: a source that stops sending new
// frames after a format change ends up on the lost channel.
func TestSourceWatchLostSignals(t *testing.T) {
	p, err := startScreenPipeline("videotestsrc is-live=true num-buffers=1 name=src ! identity name=enc ! appsink name=out sync=false", true)
	if err != nil {
		t.Skip(err)
	}
	defer p.Stop()
	if p.Lost() == nil {
		t.Fatal("no lost channel for a watched source")
	}
	time.Sleep(300 * time.Millisecond) // the single frame has passed
	p.watch.mu.Lock()
	p.watch.waitSince = time.Now().Add(-time.Hour) // as if a format change went unanswered
	p.watch.attempts = maxReconnects
	p.watch.mu.Unlock()
	select {
	case <-p.Lost():
	case <-time.After(5 * time.Second):
		t.Fatal("watch never reported the source lost")
	}
}

// failSource makes the source of a screen pipeline fail like pipewiresrc does,
// with an EOS sent downstream and these errors on the bus.
func failSource(t *testing.T, p *gstPipeline, errors ...string) {
	t.Helper()
	lib, err := purego.Dlopen("libgstreamer-1.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatal(err)
	}
	var (
		quark     func() uint32
		newError  func(domain uint32, code int32, text string) uintptr
		newMsg    func(src, gerr uintptr, debug string) uintptr
		post      func(el, msg uintptr) bool
		newEOS    func() uintptr
		sendEvent func(el, event uintptr) bool
	)
	purego.RegisterLibFunc(&quark, lib, "gst_resource_error_quark")
	purego.RegisterLibFunc(&newError, lib, "g_error_new_literal")
	purego.RegisterLibFunc(&newMsg, lib, "gst_message_new_error")
	purego.RegisterLibFunc(&post, lib, "gst_element_post_message")
	purego.RegisterLibFunc(&newEOS, lib, "gst_event_new_eos")
	purego.RegisterLibFunc(&sendEvent, lib, "gst_element_send_event")
	sendEvent(p.watch.src, newEOS())
	for deadline := time.Now().Add(5 * time.Second); ; {
		sample := gstAppSinkTryPullSample(p.sink, uint64(100*time.Millisecond))
		if sample == 0 {
			break // the source has stopped
		}
		gstMiniObjectUnref(sample)
		if time.Now().After(deadline) {
			t.Fatal("the source keeps running")
		}
	}
	// A real source has posted all of its errors by the time a reconnect has
	// stopped it. One that came later would count as another failure.
	p.watch.reconnect.Lock()
	defer p.watch.reconnect.Unlock()
	for _, e := range errors {
		post(p.watch.src, newMsg(p.watch.src, newError(quark(), 1, e), ""))
	}
}

// TestSourceSurvivesForgottenFormat needs GStreamer. The way pipewiresrc 1.4
// fails on a resize restarts it on a new connection, and frames keep coming.
func TestSourceSurvivesForgottenFormat(t *testing.T) {
	reopened := make(chan bool, 10)
	p, err := startPipeline("fakesrc name=src is-live=true do-timestamp=true sizetype=fixed sizemax=4 ! identity sleep-time=5000 name=enc ! "+
		"appsink name=out sync=false max-buffers=1 drop=true", true, false, func() (int, error) {
		reopened <- true
		return 0, errors.New("no portal in this test")
	})
	if err != nil {
		t.Skip(err)
	}
	defer p.Stop()
	for i := range 3 { // a resize is a series of format changes
		failSource(t, p, "stream error: "+formatForgotten, "Internal data stream error.")
		select {
		case <-reopened:
		case reason := <-p.failed:
			t.Fatalf("resize %d ended the pipeline: %s", i, reason)
		case <-time.After(5 * time.Second):
			t.Fatalf("resize %d: no reconnect", i)
		}
		for range 5 { // more than the pipeline holds from before
			sample := gstAppSinkTryPullSample(p.sink, uint64(30*time.Second))
			if sample == 0 {
				t.Fatalf("resize %d: no frame within 30 s, at the end of the stream: %v", i, gstAppSinkIsEOS(p.sink))
			}
			gstMiniObjectUnref(sample)
		}
	}
	failSource(t, p, "stream error: target not found")
	select {
	case reason := <-p.failed:
		if reason != "stream error: target not found" {
			t.Errorf("failed with %q", reason)
		}
	case <-time.After(5 * time.Second):
		t.Error("another error did not end the pipeline")
	}
}

// Reconnects that fail are repeated only for a window that was just resized.
func TestSourceWatchMayBeClosing(t *testing.T) {
	for _, c := range []struct{ bounded, renegotiating, want bool }{
		{true, true, true}, {true, false, false}, {false, true, false},
	} {
		w := &sourceWatch{bounded: c.bounded, renegotiating: c.renegotiating}
		if got := w.mayBeClosing(); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
		w.observe(1, 1, time.Unix(1000, 0))
		if w.mayBeClosing() {
			t.Errorf("%+v: still closing after a new frame", c)
		}
	}
}

// TestStopCutsReconnectShort needs GStreamer: Stop flushes a source that is
// stuck in a reconnect, which is what ends pipewiresrc's wait.
func TestStopCutsReconnectShort(t *testing.T) {
	p, err := startScreenPipeline("videotestsrc is-live=true name=src ! identity name=enc ! appsink name=out sync=false max-buffers=1 drop=true", false)
	if err != nil {
		t.Skip(err)
	}
	p.watch.reconnect.Lock()
	done := make(chan struct{})
	go func() { p.Stop(); close(done) }()
	defer func() { p.watch.reconnect.Unlock(); <-done }()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		sample := gstAppSinkTryPullSample(p.sink, uint64(300*time.Millisecond))
		if sample == 0 {
			return
		}
		gstMiniObjectUnref(sample)
	}
	t.Error("the source was not flushed")
}

// TestResizeInSharedMemory needs GStreamer and a VA postproc. As with
// pipewiresrc, no allocation query follows the format change.
func TestResizeInSharedMemory(t *testing.T) {
	pp, _, ok := vaElements("h264")
	if !ok {
		t.Skip("no VA postproc")
	}
	p, err := startScreenPipeline("videotestsrc is-live=true ! capsfilter name=cf caps=video/x-raw,format=BGRx,framerate=30/1,width=640,height=360 ! "+
		"identity name=src ! "+pp+" ! video/x-raw(memory:VAMemory),format=NV12,width=320,height=180 ! identity name=enc ! "+
		"appsink name=out sync=false max-buffers=1", false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	if _, err := p.Pull(); err != nil {
		t.Fatal(err)
	}
	cf := gstBinGetByName(p.pipe, "cf")
	defer gstObjectUnref(cf)
	gstUtilSetObjectArg(p.watch.src, "drop-allocation", "true")
	gstUtilSetObjectArg(cf, "caps", "video/x-raw,format=BGRx,framerate=30/1,width=600,height=340")
	for i := range 15 {
		sample := gstAppSinkTryPullSample(p.sink, uint64(2*time.Second))
		if sample == 0 {
			t.Fatalf("no frame %d after the resize, errors: %q", i, busErrors(p.pipe))
		}
		gstMiniObjectUnref(sample)
	}
}

var finalized sync.Map // GObject -> struct{}, filled by the weak ref callback

var finalizedCallback = sync.OnceValue(func() uintptr {
	return purego.NewCallback(func(data, object uintptr) uintptr {
		finalized.Store(object, struct{}{})
		return 0
	})
})

// watchFinalize returns a check for whether GStreamer has freed the object.
func watchFinalize(t *testing.T, object uintptr) func() bool {
	t.Helper()
	lib, err := purego.Dlopen("libgobject-2.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatal(err)
	}
	var weakRef func(object, notify, data uintptr)
	purego.RegisterLibFunc(&weakRef, lib, "g_object_weak_ref")
	finalized.Delete(object)
	weakRef(object, finalizedCallback(), 0)
	return func() bool {
		_, ok := finalized.Load(object)
		return ok
	}
}

const pictures = "videotestsrc is-live=true name=src ! identity name=enc ! appsink name=out sync=false max-buffers=1 drop=true"

func openFiles(t *testing.T) int {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip(err)
	}
	return len(fds)
}

// TestStopReleasesPipeline needs GStreamer: after Stop, or a refused start,
// nothing of a pipeline stays behind.
func TestStopReleasesPipeline(t *testing.T) {
	needElements(t, "videotestsrc", "appsink", "filesrc")
	cycle := func(t *testing.T, start func() (*gstPipeline, error), check bool) {
		t.Helper()
		p, err := start()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Pull(); err != nil {
			t.Fatal(err)
		}
		freed := map[string]func() bool{}
		if check {
			bus := gstElementGetBus(p.pipe)
			freed["bus"] = watchFinalize(t, bus)
			gstObjectUnref(bus)
			freed["pipeline"] = watchFinalize(t, p.pipe)
			freed["encoder"] = watchFinalize(t, p.enc)
			freed["sink"] = watchFinalize(t, p.sink)
			if p.watch != nil {
				freed["source"] = watchFinalize(t, p.watch.src)
				freed["source pad"] = watchFinalize(t, p.watch.pad)
			}
		}
		p.Stop()
		for name, done := range freed {
			if !done() {
				t.Errorf("%s still referenced after Stop", name)
			}
		}
	}
	for name, start := range map[string]func() (*gstPipeline, error){
		"plain":  func() (*gstPipeline, error) { return startGstPipeline(pictures) },
		"screen": func() (*gstPipeline, error) { return startScreenPipeline(pictures, false) },
		"refused": func() (*gstPipeline, error) {
			p, err := startScreenPipeline("filesrc location=/nonexistent/none name=src ! identity name=enc ! appsink name=out", false)
			if err == nil {
				return p, nil
			}
			return startGstPipeline(pictures)
		},
		"no encoder": func() (*gstPipeline, error) {
			if p, err := startGstPipeline("videotestsrc ! appsink name=out"); err == nil {
				return p, nil
			}
			return startGstPipeline(pictures)
		},
	} {
		t.Run(name, func(t *testing.T) {
			cycle(t, start, true)
			goroutines, files := runtime.NumGoroutine(), openFiles(t)
			for range 20 {
				cycle(t, start, false)
			}
			// Goroutines of earlier tests may still be ending, so only growth counts.
			if got := runtime.NumGoroutine(); got > goroutines+2 {
				t.Errorf("%d goroutines after 20 more casts, %d before", got, goroutines)
			}
			if got := openFiles(t); got > files+4 {
				t.Errorf("%d open files after 20 more casts, %d before", got, files)
			}
		})
	}
}

func TestFailedStartReleasesPipeline(t *testing.T) {
	needElements(t, "videotestsrc", "appsink", "filesrc")
	run := func(desc string) error { return runGst(t.Context(), desc, nil, nil) }
	start := func(desc string) error { _, err := startScreenPipeline(desc, false); return err }
	for _, c := range []struct {
		name, desc string
		start      func(desc string) error
	}{
		{"no encoder", "videotestsrc ! appsink name=out", start},
		{"refused", "filesrc location=/nonexistent/none name=src ! identity name=enc ! appsink name=out", start},
		{"partly built", "videotestsrc ! nosuchelement ! appsink name=out", start},
		{"partly built conversion", "videotestsrc ! nosuchelement ! appsink name=out", run},
	} {
		t.Run(c.name, func(t *testing.T) {
			freed := map[string]func() bool{}
			parse := gstParseLaunch
			set(t, &gstParseLaunch, func(desc string, err unsafe.Pointer) uintptr {
				pipe := parse(desc, err)
				freed["pipeline"] = watchFinalize(t, pipe)
				sink := gstBinGetByName(pipe, "out")
				freed["sink"] = watchFinalize(t, sink)
				gstObjectUnref(sink)
				return pipe
			})
			users := gstUsers.Load()
			if err := c.start(c.desc); err == nil {
				t.Fatal("it started")
			}
			for object, done := range freed {
				if !done() {
					t.Errorf("%s still referenced", object)
				}
			}
			if len(freed) == 0 || gstUsers.Load() != users {
				t.Errorf("%d objects watched, %d pipelines running, %d before", len(freed), gstUsers.Load(), users)
			}
		})
	}
}

// The senders and the bitrate control run on their own goroutines and can call
// into a pipeline during and after Stop. A call on a freed object only logs a
// warning, so GLib is told to abort on one.
func TestCallsAfterStop(t *testing.T) {
	if os.Getenv("G_DEBUG") != "fatal-criticals" {
		runChild(t, "G_DEBUG=fatal-criticals")
		return
	}
	needElements(t, "videotestsrc", "appsink")
	for i := range 20 {
		p, err := startScreenPipeline(pictures, false)
		if err != nil {
			t.Fatal(err)
		}
		var calls sync.WaitGroup
		stopped := make(chan struct{})
		for _, call := range []func(){p.KeyFrame, func() { p.SetBitrate(500) }} {
			calls.Go(func() {
				for {
					select {
					case <-stopped:
						call() // once more, after Stop has returned
						return
					default:
						call()
					}
				}
			})
		}
		read := make(chan error, 1)
		go func() {
			for b := make([]byte, 1<<20); ; {
				if _, err := p.Read(b); err != nil {
					read <- err
					return
				}
			}
		}()
		time.Sleep(5 * time.Millisecond) // the calls are under way
		began := time.Now()
		p.Stop()
		if took := time.Since(began); took > time.Second {
			t.Errorf("Stop took %v", took)
		}
		close(stopped)
		calls.Wait()
		select {
		case err := <-read:
			if err != io.EOF {
				t.Errorf("Read ended with %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Read still blocked after Stop")
		}
		if _, err := p.Pull(); err != io.EOF {
			t.Errorf("Pull after Stop: %v", err)
		}
		if i == 0 { // takes a second, in case an error is still on its way
			if err := p.awaitOutput(t.Context(), time.Minute); err == nil {
				t.Error("a picture after Stop")
			}
		}
		p.Stop()
	}
}
