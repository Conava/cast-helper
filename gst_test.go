package main

import (
	"io"
	"os"
	"slices"
	"strings"
	"sync"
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

// TestLetterboxStaysBlack needs GStreamer and a VA postproc. A window share
// changes size mid-stream; the picture must keep its aspect inside the fixed
// encode size, with black borders (zeroed NV12 is green).
func TestLetterboxStaysBlack(t *testing.T) {
	const w, h = 1280, 720
	pp, _, ok := vaElements("h264")
	if !ok {
		t.Skip("no VA postproc")
	}
	p, err := startGstPipeline("videotestsrc is-live=true pattern=white ! video/x-raw,format=BGRx,framerate=30/1 ! " +
		"capsfilter name=cf caps=video/x-raw,width=1280,height=720 ! video/x-raw(ANY),pixel-aspect-ratio=1/1 ! " +
		letterbox(pp, w, h) + " ! video/x-raw(memory:VAMemory),format=NV12,width=1280,height=720 ! " +
		pp + " ! video/x-raw,format=NV12,width=1280,height=720 ! identity name=enc ! appsink name=out sync=false max-buffers=2")
	if err != nil {
		t.Skip(err)
	}
	defer p.Stop()
	if _, err := p.Pull(); err != nil {
		t.Skip(err)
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
	if got := pixel(100, 360); got != white {
		t.Fatalf("full frame at the side = %v, want white %v", got, white)
	}
	for _, size := range []string{"360,height=720", "1280,height=360", "640,height=720"} {
		gstUtilSetObjectArg(cf, "caps", "video/x-raw,width="+size)
		side, top := pixel(100, 360), pixel(640, 20)
		tall := size != "1280,height=360"
		if tall && (side != black || top != white) || !tall && (side != white || top != black) {
			t.Errorf("width=%s: side %v, top %v; want black borders %v around white %v", size, side, top, black, white)
		}
	}
}

// TestScreenPipelineZeroBaseTime needs GStreamer. Running time must equal clock
// time for the keepalive stamps of pipewiresrc, so the pipeline's base time
// has to stay 0 once it is PLAYING; a plain pipeline picks the clock's time.
func TestScreenPipelineZeroBaseTime(t *testing.T) {
	const desc = "videotestsrc is-live=true ! identity name=enc ! appsink name=out sync=false"
	p, err := startScreenPipeline(desc, false)
	if err != nil {
		t.Skip(err)
	}
	defer p.Stop()
	if _, err := p.Pull(); err != nil {
		t.Fatal(err)
	}
	var getBase func(el uintptr) uint64
	lib, err := purego.Dlopen("libgstreamer-1.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		t.Skip(err)
	}
	purego.RegisterLibFunc(&getBase, lib, "gst_element_get_base_time")
	if got := getBase(p.pipe); got != 0 {
		t.Errorf("screen pipeline base time = %d, want 0", got)
	}

	plain, err := startGstPipeline(desc)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Stop()
	if _, err := plain.Pull(); err != nil {
		t.Fatal(err)
	}
	if getBase(plain.pipe) == 0 {
		t.Error("plain pipeline base time is 0, so the check above proves nothing")
	}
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

// What a stopped pipeline keeps, threads and GPU memory included, stays until
// the helper exits.
func TestStopReleasesPipeline(t *testing.T) {
	needElements(t, "videotestsrc", "appsink")
	for name, start := range map[string]func() (*gstPipeline, error){
		"plain":  func() (*gstPipeline, error) { return startGstPipeline(pictures) },
		"screen": func() (*gstPipeline, error) { return startScreenPipeline(pictures, false) },
	} {
		p, err := start()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Pull(); err != nil {
			t.Fatal(err)
		}
		bus := gstElementGetBus(p.pipe)
		freed := map[string]func() bool{"bus": watchFinalize(t, bus), "pipeline": watchFinalize(t, p.pipe),
			"encoder": watchFinalize(t, p.enc), "sink": watchFinalize(t, p.sink)}
		gstObjectUnref(bus)
		if p.watch != nil {
			freed["source"] = watchFinalize(t, p.watch.src)
			freed["source pad"] = watchFinalize(t, p.watch.pad)
		}
		p.Stop()
		for object, done := range freed {
			if !done() {
				t.Errorf("%s: %s still referenced after Stop", name, object)
			}
		}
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
