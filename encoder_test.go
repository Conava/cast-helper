package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

func TestChooseEncoders(t *testing.T) {
	const h264, hevc = "h264", "hevc"
	va := []string{"vapostproc", "vah264enc", "vah265enc"}
	for _, c := range []struct {
		name     string
		minor    uint32
		elements []string
		fake     string
		want     map[string]string // codec -> kind and element of each encoder
	}{
		{"VA-API comes before NVENC", 28, append(va, "nvh264enc", "nvh265enc"), "",
			map[string]string{h264: "vaapi vah264enc", hevc: "vaapi vah265enc"}},
		{"NVENC fills in the codec VA-API lacks", 28, []string{"vapostproc", "vah264enc", "nvh264enc", "nvh265enc"}, "",
			map[string]string{h264: "vaapi vah264enc", hevc: "nvenc nvh265enc"}},
		{"NVENC from GStreamer 1.26 on", 26, []string{"nvh264enc", "nvh265enc"}, "",
			map[string]string{h264: "nvenc nvh264enc", hevc: "nvenc nvh265enc"}},
		{"NVENC on GStreamer 1.24", 24, []string{"nvh264enc", "nvh265enc", "nvcudah264enc", "nvcudah265enc"}, "",
			map[string]string{h264: "nvenc nvcudah264enc", hevc: "nvenc nvcudah265enc"}},
		{"plain nvh264enc on 1.24 is another element", 24, []string{"nvh264enc", "nvh265enc"}, "", map[string]string{}},
		{"1.22 lacks the presets", 22, []string{"nvh264enc", "nvcudah264enc"}, "", map[string]string{}},
		{"a GPU with only H.264", 28, []string{"nvh264enc"}, "", map[string]string{h264: "nvenc nvh264enc"}},
		{"nothing installed", 28, nil, "", map[string]string{}},
		{"the CPU only does H.264, with x264 before OpenH264", 28, []string{"openh264enc", "x264enc", "x265enc"}, "",
			map[string]string{h264: "cpu x264enc, cpu openh264enc"}},
		{"OpenH264 alone", 22, []string{"openh264enc"}, "", map[string]string{h264: "cpu openh264enc"}},
		{"the CPU comes after NVENC", 28, []string{"nvh264enc", "nvh265enc", "x264enc"}, "",
			map[string]string{h264: "nvenc nvh264enc, cpu x264enc", hevc: "nvenc nvh265enc"}},
		{"the CPU never fills in for VA-API", 28, append(va, "x264enc"), "",
			map[string]string{h264: "vaapi vah264enc", hevc: "vaapi vah265enc"}},
		{"a fake GPU has no encoder", 28, append(va, "nvh264enc", "nvh265enc"), "nvidia", map[string]string{}},
		{"the CPU encodes next to a fake GPU", 28, append(va, "nvh264enc", "x264enc"), "nvidia", map[string]string{h264: "cpu x264enc"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			set(t, &fakeGPU, c.fake)
			got := map[string]string{}
			for _, codec := range []string{h264, hevc} {
				has := func(n string) bool { return slices.Contains(c.elements, n) }
				var names []string
				for _, e := range chooseEncoders(codec, nil, has, c.minor) {
					names = append(names, e.kind+" "+e.element)
				}
				if names != nil {
					got[codec] = strings.Join(names, ", ")
				}
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// The whole NVENC pipelines, checked by hand against the element docs because
// most machines, CI included, can't run them.
func TestScreenPipelineNVENC(t *testing.T) {
	const (
		src     = "pipewiresrc name=src fd=5 path=7 do-timestamp=true keepalive-time={keepalive} ! "
		size    = "width=1920,height=1080,pixel-aspect-ratio=1/1"
		glRaw   = "video/x-raw(memory:GLMemory),format=NV12,colorimetry=bt709," + size
		copyRaw = "video/x-raw,format=NV12,colorimetry=bt709," + size
		gl      = "capsfilter name=capture caps=video/x-raw(ANY),pixel-aspect-ratio=1/1 ! glupload name=upload ! glcolorconvert ! {shader} ! " +
			"video/x-raw(memory:GLMemory)," + size + " ! glcolorconvert ! " + glRaw
		copied = "video/x-raw,pixel-aspect-ratio=1/1 ! videoconvertscale add-borders=true n-threads=2 ! " + copyRaw
		rate   = " ! videorate skip-to-first=true ! "
		queue  = ",framerate={fps}/1 ! queue max-size-buffers=1 max-size-bytes=0 max-size-time=0 leaky=downstream ! "
		new26  = " name=enc preset=p4 tune=low-latency rc-mode=cbr zerolatency=true aud=true repeat-sequence-header=true gop-size={gop} bitrate=12000"
		old24  = " name=enc preset=p4 tune=low-latency rate-control=cbr zero-reorder-delay=true aud=true repeat-sequence-header=true gop-size={gop} bitrate=12000"
		h264   = " ! video/x-h264,profile=main ! h264parse config-interval=-1 ! video/x-h264,stream-format=byte-stream,alignment=au"
		hevc   = " ! video/x-h265,profile=main ! h265parse config-interval=-1 ! video/x-h265,stream-format=byte-stream,alignment=au"
		sink   = " ! appsink name=out sync=false async=false max-buffers=4"
	)
	for _, c := range []struct {
		minor uint32
		codec string
		way   captureWay
		fps   int
		want  string
	}{
		{28, "h264", wayGL, 60, src + gl + rate + glRaw + queue + "nvh264enc" + new26 + h264 + sink},
		{28, "hevc", wayGL, 30, src + gl + rate + glRaw + queue + "nvh265enc" + new26 + hevc + sink},
		{28, "h264", wayCopy, 30, src + copied + rate + copyRaw + queue + "nvh264enc" + new26 + h264 + sink},
		{28, "hevc", wayCopy, 60, src + copied + rate + copyRaw + queue + "nvh265enc" + new26 + hevc + sink},
		{24, "h264", wayGL, 30, src + gl + rate + glRaw + queue + "nvcudah264enc" + old24 + h264 + sink},
		{24, "hevc", wayGL, 60, src + gl + rate + glRaw + queue + "nvcudah265enc" + old24 + hevc + sink},
		{24, "h264", wayCopy, 60, src + copied + rate + copyRaw + queue + "nvcudah264enc" + old24 + h264 + sink},
		{24, "hevc", wayCopy, 30, src + copied + rate + copyRaw + queue + "nvcudah265enc" + old24 + hevc + sink},
	} {
		t.Run(fmt.Sprintf("GStreamer 1.%d %s over %s", c.minor, c.codec, c.way), func(t *testing.T) {
			found := chooseEncoders(c.codec, nil, func(n string) bool { return strings.HasPrefix(n, "nv") }, c.minor)
			if len(found) != 1 {
				t.Fatalf("found %v", found)
			}
			e := found[0]
			keepalive, gop := "34", "60"
			if c.fps == 60 {
				keepalive, gop = "17", "120"
			}
			want := strings.NewReplacer("{keepalive}", keepalive, "{gop}", gop, "{fps}", fmt.Sprint(c.fps), "{shader}", fitShader).Replace(c.want)
			got := screenPipeline(e, c.way, 5, 7, screenFormat{1920, 1080, c.fps, 12000})
			if got != want {
				t.Errorf("pipeline =\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestScreenPipelineCPU(t *testing.T) {
	const (
		src  = "pipewiresrc name=src fd=5 path=7 do-timestamp=true keepalive-time=17 ! "
		size = "width=1920,height=1080,pixel-aspect-ratio=1/1"
		gl   = "capsfilter name=capture caps=video/x-raw(ANY),pixel-aspect-ratio=1/1 ! glupload name=upload ! glcolorconvert ! {shader} ! video/x-raw(memory:GLMemory)," + size +
			" ! glcolorconvert ! video/x-raw(memory:GLMemory),format={format},colorimetry=bt709," + size + " ! gldownload ! "
		copied = "video/x-raw,pixel-aspect-ratio=1/1 ! videoconvertscale add-borders=true n-threads=2 ! "
		raw    = "video/x-raw,format={format},colorimetry=bt709," + size
		rate   = raw + " ! videorate skip-to-first=true ! " + raw +
			",framerate=60/1 ! queue max-size-buffers=1 max-size-bytes=0 max-size-time=0 leaky=downstream ! "
		out = " ! video/x-h264,profile=main ! h264parse config-interval=-1 ! video/x-h264,stream-format=byte-stream,alignment=au" +
			" ! appsink name=out sync=false async=false max-buffers=4"
	)
	for _, c := range []struct{ element, format, properties string }{
		{"x264enc", "NV12", "speed-preset=superfast tune=zerolatency threads={threads} vbv-buf-capacity=200 key-int-max=120 bitrate=18000"},
		{"openh264enc", "I420", "rate-control=bitrate complexity=low multi-thread={threads} slice-mode=auto gop-size=120 bitrate=18000000"},
	} {
		for way, scale := range map[captureWay]string{wayGL: gl, wayCopy: copied} {
			e := chooseEncoders("h264", nil, func(n string) bool { return n == c.element }, 28)[0]
			want := strings.NewReplacer("{format}", c.format, "{shader}", fitShader, "{threads}", fmt.Sprint(encoderThreads(runtime.NumCPU()))).
				Replace(src + scale + rate + c.element + " name=enc " + c.properties + out)
			if got := screenPipeline(e, way, 5, 7, screenFormat{1920, 1080, 60, 18000}); got != want {
				t.Errorf("%s over %v:\n%s\nwant\n%s", c.element, way, got, want)
			}
		}
	}
	for cpus, want := range map[int]int{1: 1, 2: 1, 4: 2, 8: 4, 32: 4} {
		if got := encoderThreads(cpus); got != want {
			t.Errorf("%d threads on %d CPUs, want %d", got, cpus, want)
		}
	}
}

func TestRateLimit(t *testing.T) {
	for _, c := range []struct {
		hz, fps int
		want    int // frames that pass in 10 s
	}{
		{144, 30, 450}, {144, 60, 900}, {75, 60, 750}, {60, 60, 600}, {60, 30, 450}, {50, 60, 500}, {24, 30, 240},
	} {
		l := newRateLimit(c.fps)
		now := idle(t, l, 10*time.Minute)
		if passed := len(busy(l, now, c.hz, 10)); passed < c.want-1 || passed > c.want+2 {
			t.Errorf("%d of %d frames passed at %d fps, want %d", passed, 10*c.hz, c.fps, c.want)
		}
	}
}

// idle repeats a frame every 40 ms, as an idle screen does. None may be
// dropped, and none may be made up for later.
func idle(t *testing.T, l *rateLimit, d time.Duration) (now time.Time) {
	now = time.Unix(0, 0)
	for end := now.Add(d); now.Before(end); {
		now = now.Add(40 * time.Millisecond)
		if !l.pass(now) {
			t.Fatal("dropped a repeat of an idle screen")
		}
	}
	return now
}

// busy sends seconds of a moving screen, a little irregular, and returns the
// times that pass.
func busy(l *rateLimit, start time.Time, hz, seconds int) (passed []time.Time) {
	for i := range seconds * hz {
		jitter := []time.Duration{0, 700, -400, 300, -700}[i%5] * time.Microsecond
		if at := start.Add(time.Duration(i+1)*time.Second/time.Duration(hz) + jitter); l.pass(at) {
			passed = append(passed, at)
		}
	}
	return passed
}

// The videorate behind the limit takes the frame nearest to each of its own
// beats. A frame it takes twice is a picture that stands still.
func TestRateLimitRepeatsNoPicture(t *testing.T) {
	for _, fps := range []int{30, 60} {
		for _, hz := range []int{50, 60, 75, 90, 100, 120, 144, 165, 180, 240, 360} {
			if hz <= fps {
				continue // too few frames without a limit too
			}
			for phase := range 8 {
				l := newRateLimit(fps)
				frames := busy(l, idle(t, l, time.Second), hz, 20)
				frame, last, repeats := 0, -1, 0
				for slot := range 19 * fps {
					at := frames[5].Add(time.Duration(8*slot+phase) * time.Second / time.Duration(8*fps))
					for frames[frame+1].Sub(at).Abs() < frames[frame].Sub(at).Abs() {
						frame++
					}
					if frame == last {
						repeats++
					}
					last = frame
				}
				if repeats > 0 {
					t.Errorf("%d Hz at %d fps, phase %d/8: %d pictures repeated in 19 s", hz, fps, phase, repeats)
				}
			}
		}
	}
}

func TestOrderWays(t *testing.T) {
	for _, c := range []struct {
		name, only string
		renderNode bool
		want       []captureWay
	}{
		{"OpenGL first", "", true, []captureWay{wayGL, wayCopy}},
		{"software OpenGL costs more than a copy", "", false, []captureWay{wayCopy, wayGL}},
		{"only OpenGL", "gl", false, []captureWay{wayGL}},
		{"only a copy", "copy", true, []captureWay{wayCopy}},
		{"an unknown value changes nothing", "vulkan", true, []captureWay{wayGL, wayCopy}},
	} {
		if got := orderWays(c.only, c.renderNode); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func needElements(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if !hasElement(n) {
			t.Skipf("needs %s", n)
		}
	}
}

// A shared window changes its size while it is cast. The picture keeps its
// aspect inside the fixed encode size, with black borders, and the colors are
// BT.709 in limited range.
func TestWindowKeepsItsShape(t *testing.T) { inGLChild(t, windowKeepsItsShape) }

func windowKeepsItsShape(t *testing.T) {
	const w, h = 640, 360 // at this size BT.601 would be the default
	red, black := [3]int{63, 102, 240}, [3]int{16, 128, 128}
	software := videoEncoder{format: "NV12"}
	nvenc := videoEncoder{format: "NV12", glMemory: true}
	const inMemory = " ! " + ownMemory
	for _, c := range []struct {
		name, src, caps string // caps: of the frames the source hands over, src: how it makes them
		way             captureWay
		enc             videoEncoder
		out             string // brings the frames to system memory
		needs           []string
	}{
		{"OpenGL", inMemory, "video/x-raw", wayGL, software, "", []string{"glupload", "glshader"}},
		{"OpenGL from DMA-BUFs", " ! vapostproc", "video/x-raw(memory:DMABuf),format=DMA_DRM", wayGL, software, "", []string{"glupload", "glshader", "vapostproc"}},
		{"OpenGL into NVENC", inMemory, "video/x-raw", wayGL, nvenc, "gldownload ! video/x-raw,format=NV12 ! ", []string{"glupload", "glshader"}},
		{"copy", inMemory, "video/x-raw", wayCopy, software, "", []string{"videoconvertscale"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			needElements(t, c.needs...)
			if _, minor, _ := gstRelease(); slices.Contains(c.needs, "vapostproc") && minor < 28 {
				t.Skip("before GStreamer 1.28 vapostproc can name its layouts wrongly, and glupload may not link to it")
			}
			scale, _ := c.enc.scaleTo(c.way, w, h)
			p, err := startGstPipeline("videotestsrc is-live=true pattern=red ! video/x-raw,format=BGRx,framerate=30/1" + c.src +
				// delayed: otherwise a frame of the old size can fail the negotiation.
				" ! capsfilter name=cf caps-change-mode=delayed caps=" + c.caps + ",width=640,height=360 ! " + scale +
				" ! " + c.out + "identity name=enc ! appsink name=out sync=false max-buffers=2")
			if err != nil {
				t.Fatal(err)
			}
			defer p.Stop()
			cf := gstBinGetByName(p.pipe, "cf")
			defer gstObjectUnref(cf)

			var f []byte
			pixel := func(x, y int) [3]int {
				uv := w*h + y/2*w + x&^1
				return [3]int{int(f[y*w+x]), int(f[uv]), int(f[uv+1])}
			}
			near := func(a, b [3]int) bool {
				for i := range a {
					if d := a[i] - b[i]; d < -1 || d > 1 {
						return false
					}
				}
				return true
			}
			rounding := red
			if c.way == wayCopy {
				rounding = black // videoconvertscale draws even the thinnest border
			}
			for _, s := range []struct {
				size                    string
				side, top, edge, middle [3]int
			}{
				{"640,height=360", red, red, red, red},
				{"180,height=360", black, red, black, red},
				{"640,height=180", red, black, black, red},
				{"401,height=302", black, red, black, red},
				{"642,height=360", red, red, rounding, red}, // fits as 640x358.9
				{"640,height=360", red, red, red, red},
			} {
				gstUtilSetObjectArg(cf, "caps", c.caps+",width="+s.size)
				want := [4][3]int{s.side, s.top, s.edge, s.middle}
				var got [4][3]int
				ok := false
				// Frames of the old size are still on their way.
				for range 60 {
					if f, err = p.Pull(); err != nil || len(f) != w*h*3/2 {
						t.Fatalf("width=%s: frame of %d bytes, %v", s.size, len(f), err)
					}
					got = [4][3]int{pixel(50, 180), pixel(320, 10), pixel(639, 359), pixel(320, 180)}
					if ok = near(got[0], want[0]) && near(got[1], want[1]) && near(got[2], want[2]) && near(got[3], want[3]); ok {
						break
					}
				}
				if !ok {
					t.Errorf("width=%s: side, top, corner, middle = %v, want %v", s.size, got, want)
				}
			}
		})
	}
}

// ownMemory follows a test source that stands in for pipewiresrc, which brings
// its own memory. A test source would take DMA-BUFs from glupload 1.28 instead,
// and those are linear.
const ownMemory = "identity drop-allocation=true"

// testX264 stands in for NVENC where the pipelines have to run.
var testX264 = videoEncoder{kind: "test", codec: "h264", element: "x264enc", format: "NV12", bitrateScale: 1,
	live: "speed-preset=ultrafast tune=zerolatency threads=2 key-int-max=%d bitrate=%d"}

// wayStarter starts live test pipelines for startWays. broken edits the one of
// the first way.
type wayStarter struct {
	broken     func(string) string
	bothBroken bool
	sinks      []uintptr // of every pipeline built, to see whether it still holds them
	reconnects int
}

func newWayStarter(t *testing.T, broken func(string) string) *wayStarter {
	s := &wayStarter{broken: broken}
	parse := gstParseLaunch
	set(t, &gstParseLaunch, func(desc string, err unsafe.Pointer) uintptr {
		pipe := parse(desc, err)
		sink := gstBinGetByName(pipe, "out")
		if sink == 0 {
			t.Error("the pipeline has no sink to follow")
		}
		s.sinks = append(s.sinks, sink)
		return pipe
	})
	return s
}

func (s *wayStarter) start(way captureWay) (*gstPipeline, error) {
	desc := "videotestsrc name=src is-live=true pattern=ball ! video/x-raw,format=BGRx,width=640,height=360,framerate=30/1 ! " + ownMemory + " ! " +
		testX264.fromCapture(way, screenFormat{640, 360, 30, 2000})
	if way == wayGL || s.bothBroken {
		desc = s.broken(desc)
	}
	return startScreenPipeline(desc, false)
}

func (s *wayStarter) reconnect(context.Context) error { s.reconnects++; return nil }

func replaceIn(old, new string) func(string) string {
	return func(desc string) string { return strings.Replace(desc, old, new, 1) }
}

var noPicture = replaceIn("videorate", "valve drop=true ! videorate")

// checkNothingLeft reports pipelines and goroutines that outlive a failed way.
func (s *wayStarter) checkNothingLeft(t *testing.T, goroutines int) {
	t.Helper()
	if n := gstUsers.Load(); n != 0 {
		t.Errorf("%d pipelines still running", n)
	}
	var parent func(obj uintptr) uintptr
	lib, err := purego.Dlopen("libgstreamer-1.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		t.Fatal(err)
	}
	purego.RegisterLibFunc(&parent, lib, "gst_object_get_parent")
	for i, sink := range s.sinks {
		if parent(sink) != 0 {
			t.Errorf("pipeline %d of %d was not freed", i+1, len(s.sinks))
		}
		gstObjectUnref(sink)
	}
	s.sinks = nil
	// The goroutine of sourceWatch looks at stopped four times a second.
	for end := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > goroutines; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			buf := make([]byte, 64<<10)
			t.Fatalf("goroutines left:\n%s", buf[:runtime.Stack(buf, true)])
		}
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	var b bytes.Buffer
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

func TestFailedWayStartsTheNext(t *testing.T) { inGLChild(t, failedWayStartsTheNext) }

func failedWayStartsTheNext(t *testing.T) {
	needElements(t, "x264enc", "h264parse", "videoconvertscale", "glshader")
	for _, c := range []struct {
		name   string
		broken func(string) string
		limit  time.Duration
		reason string
	}{
		{"shader error", replaceIn("precision", "precisiom"), 30 * time.Second, "shader"},
		{"missing element", replaceIn("glupload", "gluploadmissing"), 30 * time.Second, `no element "gluploadmissing"`},
		{"refused start", func(desc string) string { return desc + " videotestsrc ! fakesink state-error=ready-to-paused" },
			30 * time.Second, "pipeline refused to start: .*Erroring out on state change as requested"},
		{"no picture", noPicture, 2 * time.Second, "no picture within 2s"},
	} {
		t.Run(c.name, func(t *testing.T) {
			logged := captureLog(t)
			before := runtime.NumGoroutine()
			s := newWayStarter(t, c.broken)
			p, err := startWays(t.Context(), []captureWay{wayGL, wayCopy}, c.limit, s.start, s.reconnect)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Stop()
			if s.reconnects != 1 {
				t.Errorf("%d new PipeWire connections, want 1", s.reconnects)
			}
			if n := gstUsers.Load(); n != 1 {
				t.Errorf("%d pipelines running, want only the second", n)
			}
			keys := make(chan bool, 1)
			read := make(chan struct{})
			go func() {
				readAccessUnits(p, nalCodec{}, func(_ []byte, key bool) {
					select {
					case keys <- key:
					default:
					}
				})
				close(read)
			}()
			select {
			case key := <-keys:
				if !key {
					t.Error("the first unit is no key frame")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("no unit")
			}
			text := logged.String()
			for _, want := range []string{
				"screen over OpenGL failed: .*" + c.reason + ".*, trying a copy through memory\n",
				"screen: first picture over a copy through memory after \\d+ms\n",
			} {
				if !regexp.MustCompile(want).MatchString(text) {
					t.Errorf("log lacks %q:\n%s", want, text)
				}
			}
			p.Stop()
			<-read
			s.checkNothingLeft(t, before)
		})
	}
}

func TestNoWayWorks(t *testing.T) { inGLChild(t, noWayWorks) }

func noWayWorks(t *testing.T) {
	needElements(t, "x264enc", "h264parse", "videoconvertscale", "glshader")
	captureLog(t)
	before := runtime.NumGoroutine()
	s := newWayStarter(t, replaceIn("x264enc", "nosuchencoder"))
	s.bothBroken = true
	ways := []captureWay{wayGL, wayCopy}
	_, err := startWays(t.Context(), ways, time.Minute, s.start, s.reconnect)
	want := `screen over OpenGL failed: parse: no element "nosuchencoder"; screen over a copy through memory failed: parse: no element "nosuchencoder"`
	if err == nil || err.Error() != want {
		t.Errorf("got %v\nwant %s", err, want)
	}
	s.checkNothingLeft(t, before)

	_, err = startWays(t.Context(), ways, time.Minute, s.start, func(context.Context) error { return errors.New("portal gone") })
	want = `screen over OpenGL failed: parse: no element "nosuchencoder"; portal gone`
	if err == nil || err.Error() != want {
		t.Errorf("got %v\nwant %s", err, want)
	}
}

func TestCancelWhileWaitingForAPicture(t *testing.T) { inGLChild(t, cancelWhileWaitingForAPicture) }

func cancelWhileWaitingForAPicture(t *testing.T) {
	needElements(t, "x264enc", "h264parse", "videoconvertscale", "glshader")
	logged := captureLog(t)
	before := runtime.NumGoroutine()
	s := newWayStarter(t, noPicture)
	ctx, cancel := context.WithCancel(t.Context())
	var cancelled time.Time
	time.AfterFunc(300*time.Millisecond, func() { cancelled = time.Now(); cancel() })
	p, err := startWays(ctx, []captureWay{wayGL, wayCopy}, time.Minute, s.start, s.reconnect)
	if p != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, %v", p, err)
	}
	if took := time.Since(cancelled); took > 2*time.Second {
		t.Errorf("returned %v after cancelling", took)
	}
	if s.reconnects != 0 || strings.Contains(logged.String(), "failed") {
		t.Errorf("a cancelled cast counts as a failure: %d reconnects\n%s", s.reconnects, logged)
	}
	s.checkNothingLeft(t, before)
}

func TestEncoderWorks(t *testing.T) {
	set(t, &encoderTests, map[string]error{})
	runs, result := 0, errors.New("no device")
	set(t, &testEncode, func(context.Context, string, time.Duration) error { runs++; return result })
	e := videoEncoder{element: "someh264enc", live: "gop-size=%d bitrate=%d"}
	check := func(name string, wantErr string, wantRuns int) {
		t.Helper()
		err := encoderWorks(t.Context(), e)
		if fmt.Sprint(err) != wantErr || runs != wantRuns {
			t.Errorf("%s: %v after %d runs, want %s after %d", name, err, runs, wantErr, wantRuns)
		}
		if tested, last := lastTest(e.element); !tested || fmt.Sprint(last) != wantErr {
			t.Errorf("%s: remembers %v, %v", name, tested, last)
		}
	}
	if tested, err := lastTest(e.element); tested || err != nil {
		t.Errorf("before the first test: %v, %v", tested, err)
	}
	captureLog(t)
	const failure = "someh264enc failed its test: no device"
	check("failure", failure, 1)
	check("a failure is tested again", failure, 2)
	result = nil
	check("the driver works now", "<nil>", 3)
	result = errors.New("no device")
	check("success is kept", "<nil>", 3)
}

func TestEncoderTestRuns(t *testing.T) {
	needElements(t, "x264enc")
	if err := encoderWorks(t.Context(), testX264); err != nil {
		t.Error(err)
	}
	captureLog(t)
	broken := testX264
	broken.element = "nosuchencoder"
	if err := encoderWorks(t.Context(), broken); err == nil || !strings.Contains(err.Error(), "nosuchencoder") {
		t.Errorf("a missing encoder: %v", err)
	}
	if err := testEncode(t.Context(), "videotestsrc is-live=true ! fakesink", 100*time.Millisecond); fmt.Sprint(err) != "no picture within 100ms" {
		t.Errorf("an encoder that hangs: %v", err)
	}
	if n := gstUsers.Load(); n != 0 {
		t.Errorf("%d pipelines still running", n)
	}
}

// A cast on the CPU from a 144 Hz screen: most frames are dropped before they
// are scaled. The stream splits into units, gives a key frame when asked,
// follows the bitrate and ends up with the colors of the TV.
func TestCPUMirrors(t *testing.T) {
	needElements(t, "h264parse", "videoconvertscale")
	t.Setenv("CAST_CAPTURE", "copy")
	for _, element := range []string{"x264enc", "openh264enc"} {
		t.Run(element, func(t *testing.T) {
			needElements(t, element)
			cpuMirrors(t, element)
		})
	}
}

func cpuMirrors(t *testing.T, element string) {
	set(t, &pickEncoders, func(codec string) []videoEncoder {
		return chooseEncoders(codec, nil, func(n string) bool { return n == element }, 28)
	})
	set(t, &encoderTests, map[string]error{})
	set(t, &rescan, func() {})
	logged := captureLog(t)
	set(t, &startScreenCast, func(desc string, bounded bool, _ func() (int, error)) (*gstPipeline, error) {
		desc = regexp.MustCompile(`^pipewiresrc .*? ! `).ReplaceAllString(desc,
			"videotestsrc is-live=true pattern=zone-plate kx=30 ky=20 kt=3 kx2=40 ky2=60 ! video/x-raw,format=BGRx,width=800,height=600,framerate=144/1 ! identity name=src ! ")
		// A dropped frame would leave its share of the bitrate to the next one.
		desc = strings.Replace(desc, "leaky=downstream", "leaky=no", 1)
		return startScreenPipeline(strings.Replace(desc, "videoconvertscale", "videoconvertscale name=scaler", 1), bounded)
	})

	s := newSession(nil, device{}, castOptions{Width: 640, Height: 360, FPS: 30, Kbps: 6000})
	if _, err := s.videoCodecs(t.Context()); err != nil {
		t.Fatal(err)
	}
	p, _, err := s.startScreen(t.Context(), &portalSession{fd: os.Stdin, sourceType: sourceWindow}, "h264")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	if want := "encoder: " + element + " (cpu), "; !strings.Contains(logged.String(), want) {
		t.Errorf("the log lacks %q:\n%s", want, logged)
	}
	count := func(element string) *atomic.Int32 {
		n := new(atomic.Int32)
		el := gstBinGetByName(p.pipe, element)
		defer gstObjectUnref(el)
		pad := gstElementGetStaticPad(el, "sink")
		defer gstObjectUnref(pad)
		gstPadAddProbe(pad, 1<<4, purego.NewCallback(func(_, _, _ uintptr) uintptr { n.Add(1); return 1 }), 0, 0)
		return n
	}
	began := time.Now()
	sent, scaled := count("src"), count("scaler")

	type unit struct {
		data []byte
		key  bool
	}
	units := make(chan unit, 1000)
	ended := make(chan struct{})
	go func() {
		readAccessUnits(p, nalCodec{}, func(b []byte, key bool) { units <- unit{b, key} })
		close(ended)
	}()
	var stream []byte
	// In units and not in time, because the source falls behind the clock on a
	// busy machine.
	collect := func(count int) (keys, kbps int) {
		bytes := 0
		for range count {
			select {
			case u := <-units:
				bytes += len(u.data)
				if u.key {
					keys++
					u.data = fixColour(u.data) // as in run
				}
				stream = append(stream, u.data...)
			case <-time.After(20 * time.Second):
				t.Fatal("no unit")
			}
		}
		return keys, bytes * 8 * 30 / count / 1000
	}
	near := func(kbps, want int) bool { return kbps > want*6/10 && kbps < want*14/10 }

	if keys, _ := collect(33); keys != 1 {
		t.Errorf("%d key frames at the start", keys)
	}
	p.KeyFrame()
	if keys, _ := collect(15); keys != 1 {
		t.Errorf("%d key frames after asking for one", keys)
	}
	if _, kbps := collect(30); !near(kbps, 6000) {
		t.Errorf("%d kbit/s, want 6000", kbps)
	}
	control := s.bitrateFor("h264", p)
	for i := range 6 {
		control.update(time.Unix(int64(i), 0), time.Second)
	}
	collect(36) // OpenH264 first spends less, to make up for the time before
	if _, kbps := collect(30); !near(kbps, 1500) {
		t.Errorf("%d kbit/s, want 1500", kbps)
	}

	p.Stop()
	<-ended
	all, few, most := sent.Load(), scaled.Load(), int32(time.Since(began).Seconds()*45)+5
	if few > most || p.watch.limit == nil {
		t.Errorf("%d of %d frames scaled, want at most %d", few, all, most)
	}
	if all < most*3/2 {
		t.Logf("too busy to see the limit at work: %d frames sent, %d scaled, at most %d", all, few, most)
	}
	if ffprobe, err := exec.LookPath("ffprobe"); err == nil {
		path := filepath.Join(t.TempDir(), "out.h264")
		os.WriteFile(path, stream, 0o600)
		got, err := exec.Command(ffprobe, "-v", "error", "-show_entries",
			"stream=profile,width,height,color_range,color_space,color_primaries,color_transfer", "-of", "compact", path).CombinedOutput()
		want := "stream|profile=Main|width=640|height=360|color_range=tv|color_space=bt709|color_transfer=bt709|color_primaries=bt709\n"
		if err != nil || string(got) != want {
			t.Errorf("ffprobe: %v\n%s\nwant %s", err, got, want)
		}
	}
}

func TestAnyEncoderIsEnoughToMirror(t *testing.T) {
	for _, c := range []struct {
		va, nv, cpu bool
		fake        string
		want        bool
	}{
		{true, false, false, "", true},
		{false, true, false, "", true},
		{false, false, true, "", true},
		{false, false, false, "", false},
		{true, true, false, "nvidia", false},
		{true, true, true, "nvidia", true},
	} {
		for _, installed := range []bool{true, false} {
			fakeVA(t, installed, c.va, "amd")
			fakeNVENC(t, c.nv)
			set(t, &cpuEncoder, func() bool { return c.cpu })
			set(t, &fakeGPU, c.fake)
			if got := len(missingEncoders("mirroring")) == 0; got != c.want {
				t.Errorf("VA-API %v (installed %v), NVENC %v, CPU %v, fake GPU %q: works %v, want %v", c.va, installed, c.nv, c.cpu, c.fake, got, c.want)
			}
		}
	}
}

// A resize of a shared window reaches these ways too, where no allocation query
// follows the change of the format either.
func TestResizeWithoutVA(t *testing.T) { inGLChild(t, resizeWithoutVA) }

func resizeWithoutVA(t *testing.T) {
	needElements(t, "x264enc", "h264parse", "videoconvertscale", "glshader")
	for _, way := range []captureWay{wayGL, wayCopy} {
		t.Run(string(way), func(t *testing.T) {
			p, err := startScreenPipeline("videotestsrc is-live=true ! capsfilter name=cf caps=video/x-raw,format=BGRx,framerate=30/1,width=640,height=360 ! "+
				keptFrames+testX264.fromCapture(way, screenFormat{640, 360, 30, 2000})+keptFramesSink, false)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Stop()
			p.watch.limitRate(30)
			pull := func(what string) {
				sample := gstAppSinkTryPullSample(p.sink, uint64(5*time.Second))
				if sample == 0 {
					t.Fatalf("no frame %s, errors: %q", what, busErrors(p.pipe))
				}
				gstMiniObjectUnref(sample)
			}
			pull("at the start")
			cf := gstBinGetByName(p.pipe, "cf")
			defer gstObjectUnref(cf)
			gstUtilSetObjectArg(p.watch.src, "drop-allocation", "true")
			for _, size := range []string{"600,height=340", "900,height=700", "320,height=200"} {
				gstUtilSetObjectArg(cf, "caps", "video/x-raw,format=BGRx,framerate=30/1,width="+size)
				for i := range 15 {
					pull(fmt.Sprintf("%d after the resize to width=%s", i, size))
				}
			}
			select {
			case reason := <-p.failed:
				t.Errorf("the pipeline failed: %s", reason)
			default:
			}
		})
	}
}
