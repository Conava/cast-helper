package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

func TestChooseEncoder(t *testing.T) {
	const h264, hevc = "h264", "hevc"
	va := []string{"vapostproc", "vah264enc", "vah265enc"}
	for _, c := range []struct {
		name     string
		minor    uint32
		elements []string
		fake     string
		want     map[string]string // codec -> kind and element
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
		{"a fake GPU has no encoder", 28, append(va, "nvh264enc", "nvh265enc"), "nvidia", map[string]string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			set(t, &fakeGPU, c.fake)
			got := map[string]string{}
			for _, codec := range []string{h264, hevc} {
				has := func(n string) bool { return slices.Contains(c.elements, n) }
				if e, ok := chooseEncoder(codec, nil, has, c.minor); ok {
					got[codec] = e.kind + " " + e.element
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
		src     = "pipewiresrc name=src fd=5 path=7 do-timestamp=true keepalive-time={keepalive} provide-clock=false ! "
		size    = "width=1920,height=1080,pixel-aspect-ratio=1/1"
		glRaw   = "video/x-raw(memory:GLMemory),format=NV12,colorimetry=bt709," + size
		copyRaw = "video/x-raw,format=NV12,colorimetry=bt709," + size
		gl      = "video/x-raw(ANY),pixel-aspect-ratio=1/1 ! glupload ! glcolorconvert ! {shader} ! " +
			"video/x-raw(memory:GLMemory)," + size + " ! glcolorconvert ! " + glRaw
		copied = "video/x-raw,pixel-aspect-ratio=1/1 ! videoconvertscale add-borders=true n-threads=2 ! " + copyRaw
		rate   = " ! videorate skip-to-first=true ! "
		queue  = ",framerate={fps}/1 ! queue max-size-buffers=1 max-size-bytes=0 max-size-time=0 leaky=downstream ! "
		new26  = " name=enc preset=p4 tune=low-latency rc-mode=cbr zerolatency=true aud=true repeat-sequence-header=true gop-size={gop} bitrate=12000"
		old24  = " name=enc preset=p4 tune=low-latency rate-control=cbr zero-reorder-delay=true aud=true repeat-sequence-header=true gop-size={gop} bitrate=12000"
		h264   = " ! video/x-h264,profile=main ! h264parse config-interval=-1 ! video/x-h264,stream-format=byte-stream,alignment=au"
		hevc   = " ! video/x-h265,profile=main ! h265parse config-interval=-1 ! video/x-h265,stream-format=byte-stream,alignment=au"
		sink   = " ! appsink name=out sync=false max-buffers=4"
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
			e, ok := chooseEncoder(c.codec, nil, func(n string) bool { return strings.HasPrefix(n, "nv") }, c.minor)
			if !ok {
				t.Fatal("no encoder")
			}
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
	for _, c := range []struct {
		name, src, caps string // caps: of the frames the source hands over
		way             captureWay
		enc             videoEncoder
		out             string // brings the frames to system memory
		needs           []string
	}{
		{"OpenGL", "", "video/x-raw", wayGL, software, "", []string{"glupload", "glshader"}},
		{"OpenGL from DMA-BUFs", " ! vapostproc", "video/x-raw(memory:DMABuf),format=DMA_DRM", wayGL, software, "", []string{"glupload", "glshader", "vapostproc"}},
		{"OpenGL into NVENC", "", "video/x-raw", wayGL, nvenc, "gldownload ! video/x-raw,format=NV12 ! ", []string{"glupload", "glshader"}},
		{"copy", "", "video/x-raw", wayCopy, software, "", []string{"videoconvertscale"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			needElements(t, c.needs...)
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
	desc := "videotestsrc name=src is-live=true pattern=ball ! video/x-raw,format=BGRx,width=640,height=360,framerate=30/1 ! identity ! " +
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
	set(t, &testEncode, func(string, time.Duration) error { runs++; return result })
	e := videoEncoder{element: "someh264enc", live: "gop-size=%d bitrate=%d"}
	check := func(name string, wantErr string, wantRuns int) {
		t.Helper()
		err := encoderWorks(e)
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
	if err := encoderWorks(testX264); err != nil {
		t.Error(err)
	}
	captureLog(t)
	broken := testX264
	broken.element = "nosuchencoder"
	if err := encoderWorks(broken); err == nil || !strings.Contains(err.Error(), "nosuchencoder") {
		t.Errorf("a missing encoder: %v", err)
	}
	if err := testEncode("videotestsrc is-live=true ! fakesink", 100*time.Millisecond); fmt.Sprint(err) != "no picture within 100ms" {
		t.Errorf("an encoder that hangs: %v", err)
	}
	if n := gstUsers.Load(); n != 0 {
		t.Errorf("%d pipelines still running", n)
	}
}

func TestNVENCAloneIsEnoughToMirror(t *testing.T) {
	for _, c := range []struct {
		va, nv bool
		fake   string
		want   bool
	}{
		{true, false, "", true},
		{false, true, "", true},
		{false, false, "", false},
		{true, true, "nvidia", false},
	} {
		set(t, &vaEncoder, func() bool { return c.va })
		set(t, &nvEncoder, func() bool { return c.nv })
		set(t, &fakeGPU, c.fake)
		if got := !slices.Contains(missingFor("mirroring"), "gst-plugin-va"); got != c.want {
			t.Errorf("VA-API %v, NVENC %v, fake GPU %q: present %v, want %v", c.va, c.nv, c.fake, got, c.want)
		}
	}
}
