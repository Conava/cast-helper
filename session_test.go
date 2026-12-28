package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestFitSize(t *testing.T) {
	tests := []struct {
		name         string
		boxW, boxH   int
		srcW, srcH   int
		wantW, wantH int
	}{
		{"16:9 fills the box", 1920, 1080, 2560, 1440, 1920, 1080},
		{"16:10 is pillarboxed by shrinking the width", 1920, 1080, 1536, 960, 1728, 1080},
		{"21:9 shrinks the height", 1920, 1080, 3440, 1440, 1920, 802},
		{"portrait", 1920, 1080, 1080, 1920, 606, 1080},
		{"odd result is rounded down to even", 1920, 1080, 1366, 768, 1920, 1078},
		{"unknown source keeps the box", 1920, 1080, 0, 0, 1920, 1080},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, h := fitSize(tc.boxW, tc.boxH, tc.srcW, tc.srcH)
			if w != tc.wantW || h != tc.wantH {
				t.Errorf("fitSize(%d,%d,%d,%d) = %dx%d, want %dx%d", tc.boxW, tc.boxH, tc.srcW, tc.srcH, w, h, tc.wantW, tc.wantH)
			}
			if w%2 != 0 || h%2 != 0 {
				t.Errorf("odd size %dx%d", w, h)
			}
		})
	}
}

func TestFitToScreenScalesAutoBitrate(t *testing.T) {
	s := newSession(nil, device{}, castOptions{})
	full := s.kbps
	s.fitToScreen(1536, 960, sourceMonitor)
	if s.encW != 1728 || s.encH != 1080 {
		t.Fatalf("size = %dx%d", s.encW, s.encH)
	}
	if want := 12000 * 1728 * 1080 / (1920 * 1080); s.kbps != want || want >= full {
		t.Errorf("kbps = %d, want %d (full box %d)", s.kbps, want, full)
	}
}

func TestFitToScreenKeepsExplicitBitrate(t *testing.T) {
	s := newSession(nil, device{}, castOptions{Kbps: 8000})
	s.fitToScreen(1536, 960, sourceMonitor)
	if s.kbps != 8000 {
		t.Errorf("kbps = %d, want 8000", s.kbps)
	}
}

// A device switch builds the next session from s.opts, so fitting must leave
// the client's request alone.
func TestFitToScreenLeavesRequestedOptions(t *testing.T) {
	s := newSession(nil, device{}, castOptions{})
	s.fitToScreen(1536, 960, sourceMonitor)
	if s.opts.Width != 1920 || s.opts.Height != 1080 || s.opts.Kbps != 0 {
		t.Errorf("opts = %dx%d %d kbps, want the request 1920x1080 and auto", s.opts.Width, s.opts.Height, s.opts.Kbps)
	}
	next := newSession(nil, device{}, s.opts)
	next.fitToScreen(2560, 1440, sourceMonitor)
	if next.encW != 1920 || next.encH != 1080 || next.kbps != autoKbps(1920, 1080, 30) {
		t.Errorf("next = %dx%d %d kbps", next.encW, next.encH, next.kbps)
	}
}

// A window changes shape after the cast starts, so its encode size stays the
// whole box and every frame is letterboxed into it.
func TestWindowSourceEncodesAtTheBox(t *testing.T) {
	s := newSession(nil, device{}, castOptions{})
	s.fitToScreen(1901, 2076, sourceWindow)
	if s.encW != 1920 || s.encH != 1080 || s.kbps != autoKbps(1920, 1080, 30) {
		t.Errorf("window = %dx%d %d kbps, want the box 1920x1080", s.encW, s.encH, s.kbps)
	}
	s.fitToScreen(1536, 960, sourceMonitor)
	if s.encW != 1728 || s.encH != 1080 {
		t.Errorf("monitor = %dx%d, want it fitted to 1728x1080", s.encW, s.encH)
	}
}

func TestVideoOfferUsesFittedSize(t *testing.T) {
	s := newSession(nil, device{}, castOptions{})
	s.fitToScreen(1536, 960, sourceMonitor)
	o := s.videoOffer("h264", 1, 101, 7, newKeys())
	res := o["resolutions"].([]any)[0].(map[string]int)
	if res["width"] != 1728 || res["height"] != 1080 {
		t.Errorf("resolution = %v", res)
	}
	if want := codecParameter("h264", 1728, 1080, 30); o["codecParameter"] != want {
		t.Errorf("codecParameter = %v, want %s", o["codecParameter"], want)
	}
	if o["maxBitRate"] != s.kbps*1000 {
		t.Errorf("maxBitRate = %v, want %d", o["maxBitRate"], s.kbps*1000)
	}
}

func TestVideoPipelineBorders(t *testing.T) {
	p := &portalSession{}
	s := newSession(nil, device{}, castOptions{})
	// Borders are only black on an RGB surface; which RGB format depends on the GPU.
	letterboxed := regexp.MustCompile(`add-borders=true ! video/x-raw\(memory:VAMemory\),format=(BGRx|BGRA),width=1920,height=1080,`)
	if got := s.videoPipeline(p, "h264"); !letterboxed.MatchString(got) {
		t.Errorf("unknown screen size should letterbox on an RGB surface: %s", got)
	}
	s.fitToScreen(1536, 960, sourceMonitor)
	for _, st := range []uint32{0, sourceMonitor} {
		p.sourceType = st
		got := s.videoPipeline(p, "h264")
		if strings.Contains(got, "add-borders=true") || strings.Contains(got, "format=BGR") ||
			!strings.Contains(got, "width=1728,height=1080") || !strings.Contains(got, fmt.Sprintf("bitrate=%d", s.kbps)) {
			t.Errorf("monitor pipeline (source type %d) = %s", st, got)
		}
	}
	w := newSession(nil, device{}, castOptions{})
	p.sourceType = sourceWindow
	w.fitToScreen(1901, 2076, p.sourceType)
	if got := w.videoPipeline(p, "h264"); !letterboxed.MatchString(got) {
		t.Errorf("window pipeline should letterbox into the whole box: %s", got)
	}
}

// gst_parse_launch fails on a property the element doesn't have, and Debian 13
// and Ubuntu 24.04 ship PipeWire 1.4 and 1.0.
func TestPipeWireSourcesSuitOldPipeWire(t *testing.T) {
	video := newSession(nil, device{}, castOptions{}).videoPipeline(&portalSession{}, "h264")
	// name=src attaches startScreenPipeline's sourceWatch.
	if !strings.HasPrefix(video, "pipewiresrc name=src ") {
		t.Errorf("video pipeline = %s", video)
	}
	inPipeWire1_0 := []string{"name", "fd", "path", "do-timestamp", "keepalive-time", "stream-properties"}
	nvenc := videoEncoder{codec: "h264", element: "nvh264enc", format: "NV12", glMemory: true, live: "gop-size=%d bitrate=%d"}
	for name, desc := range map[string]string{
		"video": video, "audio both": audioPipelineFor("both"), "audio tv": audioPipelineFor("tv"),
		"OpenGL way": screenPipeline(nvenc, wayGL, 0, 0, screenFormat{1280, 720, 30, 4000}),
		"copy way":   screenPipeline(testX264, wayCopy, 0, 0, screenFormat{1280, 720, 30, 4000}),
	} {
		src, _, _ := strings.Cut(desc, " ! ")
		fields := strings.Fields(src)
		if fields[0] != "pipewiresrc" {
			t.Errorf("%s: source = %s", name, src)
			continue
		}
		for _, f := range fields[1:] {
			if prop, _, _ := strings.Cut(f, "="); !slices.Contains(inPipeWire1_0, prop) {
				t.Errorf("%s: %s may be missing from the pipewiresrc of PipeWire 1.0", name, prop)
			}
		}
	}
}

func TestStreamSourceType(t *testing.T) {
	props := map[string]dbus.Variant{"source_type": dbus.MakeVariant(uint32(2))}
	if got := streamSourceType([]any{uint32(7), props}); got != 2 {
		t.Errorf("got %d", got)
	}
	if got := streamSourceType([]any{uint32(7), map[string]dbus.Variant{}}); got != 0 {
		t.Errorf("missing source_type: got %d", got)
	}
}

func TestStreamSize(t *testing.T) {
	props := map[string]dbus.Variant{"size": dbus.MakeVariant([]any{int32(1536), int32(960)})}
	if w, h := streamSize([]any{uint32(7), props}); w != 1536 || h != 960 {
		t.Errorf("got %dx%d", w, h)
	}
	if w, h := streamSize([]any{uint32(7), map[string]dbus.Variant{}}); w != 0 || h != 0 {
		t.Errorf("missing size: got %dx%d", w, h)
	}
	if w, h := streamSize([]any{uint32(7)}); w != 0 || h != 0 {
		t.Errorf("no properties: got %dx%d", w, h)
	}
}

func TestUnlistedBGRx(t *testing.T) {
	for _, c := range []struct {
		name, caps, modifier string
		ok                   bool
	}{
		{"iHD", `video/x-raw(memory:DMABuf), format=(string)DMA_DRM, drm-format=(string){ NV12:0x0100000000000002, AR24:0x0100000000000002, XB24:0x0100000000000002 }; video/x-raw, format=(string){ NV12, BGRA, BGRx }`, ":0x0100000000000002", true},
		{"linear", `video/x-raw(memory:DMABuf), drm-format=(string){ NV12, AR24, XB24 }`, "", true},
		{"radeonsi", `video/x-raw(memory:DMABuf), drm-format=(string){ NV12, AR24, XB24, XR24 }`, "", false},
		{"no DMA-BUF", `video/x-raw, format=(string){ NV12, BGRA, BGRx }`, "", false},
	} {
		if modifier, ok := unlistedBGRx(c.caps); modifier != c.modifier || ok != c.ok {
			t.Errorf("%s: got %q, %v", c.name, modifier, ok)
		}
	}
}

func TestRelabelBGRx(t *testing.T) {
	desc := newSession(nil, device{}, castOptions{}).videoPipeline(&portalSession{}, "h264")
	got := relabelBGRx(desc, ":0x0100000000000002")
	want := "drm-format=XR24:0x0100000000000002,pixel-aspect-ratio=1/1 ! capssetter caps=video/x-raw,drm-format=AR24:0x0100000000000002 ! "
	if strings.Contains(got, captureCaps) || !strings.Contains(got, want) {
		t.Errorf("pipeline = %s", got)
	}
}

func TestLacksVABGRx(t *testing.T) {
	const dmabuf = `video/x-raw(memory:DMABuf), drm-format=(string){ NV12, AR24, XB24 }; video/x-raw, format=(string){ NV12, BGRA, BGRx }`
	for _, c := range []struct {
		name, caps string
		want       bool
	}{
		{"not listed for VAMemory", `video/x-raw(memory:VAMemory), width=(int)[ 1, 16384 ], format=(string){ NV12, RGBA, BGRA, RGBx }; ` + dmabuf, true},
		{"listed for VAMemory", `video/x-raw(memory:VAMemory), width=(int)[ 1, 16384 ], format=(string){ NV12, BGRA, BGRx }; ` + dmabuf, false},
		{"listed in a later VAMemory structure", `video/x-raw(memory:VAMemory), format=(string)NV12; video/x-raw(memory:VAMemory), format=(string)BGRx`, false},
		{"no VAMemory caps", dmabuf, false},
		{"no element", "", false},
	} {
		if got := lacksVABGRx(c.caps); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

func TestRetryRelabelled(t *testing.T) {
	refused := errors.New("pipeline refused to start: stream error: no more input formats; Internal data stream error.")
	second := errors.New("pipeline refused to start: second")
	desc := newSession(nil, device{}, castOptions{}).videoPipeline(&portalSession{}, "h264")
	for _, c := range []struct {
		name                 string
		first                error
		unlisted, capssetter bool
		retryErr             error
		retried              bool
		code                 string
		causes               []error
	}{
		{"GPU that lists BGRx", refused, false, true, nil, false, "pipelineFailed", []error{refused}},
		{"parse error", errors.New(`parse: no element "vah264enc"`), true, true, nil, false, "pipelineFailed", nil},
		{"dead portal stream", errors.New("pipeline refused to start: stream error: target not found"), true, true, nil, false, "pipelineFailed", nil},
		{"failure without a reason", errors.New("pipeline refused to start"), true, false, nil, false, "pipelineFailed", nil},
		{"no capssetter", refused, true, false, nil, false, "missingDependency", nil},
		{"retry works", refused, true, true, nil, true, "", nil},
		{"retry fails too", refused, true, true, second, true, "pipelineFailed", []error{refused, second}},
	} {
		var started []string
		p, code, err := retryRelabelled(c.first, desc, ":0x1", c.unlisted, c.capssetter, func(d string) (*gstPipeline, error) {
			started = append(started, d)
			if c.retryErr != nil {
				return nil, c.retryErr
			}
			return &gstPipeline{}, nil
		})
		var want []string
		if c.retried {
			want = []string{relabelBGRx(desc, ":0x1")}
		}
		if !slices.Equal(started, want) || code != c.code || (p != nil) != (c.code == "") || (err == nil) != (c.code == "") {
			t.Errorf("%s: started %d, pipeline %v, code %q, err %v", c.name, len(started), p != nil, code, err)
		}
		for _, cause := range c.causes {
			if !errors.Is(err, cause) {
				t.Errorf("%s: %v lost %v", c.name, err, cause)
			}
		}
		var missing *missingError
		switch {
		case c.code == "missingDependency":
			if !errors.As(err, &missing) || !slices.Equal(missing.missing, []string{"gst-plugins-good"}) {
				t.Errorf("%s: err %v", c.name, err)
			}
		case c.code == "pipelineFailed" && c.causes == nil:
			if err != c.first {
				t.Errorf("%s: err %v, want the first one unchanged", c.name, err)
			}
		}
	}
}

func TestAudioDefaultsToTheTV(t *testing.T) {
	for given, want := range map[string]string{"": "tv", "tv": "tv", "both": "both", "local": "local", "TV": "tv"} {
		if got := newSession(nil, device{}, castOptions{Audio: given}).opts.Audio; got != want {
			t.Errorf("audio %q became %q, want %q", given, got, want)
		}
	}
}

func TestOldPipeWire(t *testing.T) {
	for version, old := range map[string]bool{"0.3.65": true, "1.0.5": true, "1.2.7": true, "1.4.2": true,
		"1.5.85": true, "1.6": false, "1.6.0": false, "1.6.12": false, "1.10.0": false, "2.0.0": false,
		"": false, "1": false, "unknown": false} {
		if got := olderThanFullSupport(version); got != old {
			t.Errorf("olderThanFullSupport(%q) = %v, want %v", version, got, old)
		}
	}
}

// A video pipeline that fails on a PipeWire older than 1.6 says so in the event.
func TestVideoErrorNamesOldPipeWire(t *testing.T) {
	cause := errors.New("Internal data stream error.")
	got := errorEvent("pipelineFailed", videoError(cause, "1.0.5"))
	want := map[string]any{"event": "error", "code": "pipelineFailed", "pipewire": "1.0.5",
		"detail": "Internal data stream error. (PipeWire 1.0.5 can cause this, 1.6 or newer is fully supported)"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if !errors.Is(videoError(cause, "1.0.5"), cause) {
		t.Error("the cause is lost")
	}
	for _, version := range []string{"1.6.0", ""} {
		got := errorEvent("pipelineFailed", videoError(cause, version))
		want := map[string]any{"event": "error", "code": "pipelineFailed", "detail": cause.Error()}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("version %q: got %v, want %v", version, got, want)
		}
	}
}

// TestPipeWireVersion needs GStreamer and the PipeWire plugin.
func TestPipeWireVersion(t *testing.T) {
	if !hasElement("pipewiresrc") {
		t.Skip("no pipewiresrc")
	}
	if got := pipewireVersion(); !regexp.MustCompile(`^\d+\.\d+\.\d+`).MatchString(got) {
		t.Errorf("version = %q", got)
	}
}

// The whole VA-API pipeline, so that any change to it is deliberate. Only the
// element names depend on the machine.
func TestVideoPipelineVAAPI(t *testing.T) {
	const (
		head = "pipewiresrc name=src fd=0 path=7 do-timestamp=true keepalive-time={keepalive} ! " +
			"video/x-raw(ANY),pixel-aspect-ratio=1/1 ! "
		screenRaw = "video/x-raw(memory:VAMemory),format=NV12,width=1728,height=1080,pixel-aspect-ratio=1/1"
		screen    = "{postproc} disable-passthrough=true add-borders=false ! " + screenRaw
		windowRaw = "video/x-raw(memory:VAMemory),format=NV12,width=1920,height=1080,pixel-aspect-ratio=1/1"
		window    = "{postproc} disable-passthrough=true add-borders=true ! " +
			"video/x-raw(memory:VAMemory),format=BGRx,width=1920,height=1080,pixel-aspect-ratio=1/1 ! {postproc} ! " + windowRaw
		rate = " ! videorate skip-to-first=true ! "
		enc  = ",framerate={fps}/1 ! queue max-size-buffers=1 max-size-bytes=0 max-size-time=0 leaky=downstream ! " +
			"{encoder} name=enc aud=true b-frames=0 key-int-max={gop} rate-control=cbr bitrate={kbps} target-usage=4 ! "
		h264 = "video/x-h264,profile=main ! h264parse config-interval=-1 ! video/x-h264,stream-format=byte-stream,alignment=au ! "
		hevc = "video/x-h265,profile=main ! h265parse config-interval=-1 ! video/x-h265,stream-format=byte-stream,alignment=au ! "
		sink = "appsink name=out sync=false async=false max-buffers=4"
	)
	for _, tc := range []struct {
		codec                     string
		sourceType                uint32
		fps                       int
		keepalive, gop, kbps, out string
	}{
		{"h264", sourceMonitor, 30, "34", "60", "10800", h264},
		{"h264", sourceMonitor, 60, "17", "120", "16200", h264},
		{"h264", sourceWindow, 30, "34", "60", "12000", h264},
		{"h264", sourceWindow, 60, "17", "120", "18000", h264},
		{"hevc", sourceMonitor, 30, "34", "60", "10800", hevc},
		{"hevc", sourceMonitor, 60, "17", "120", "16200", hevc},
		{"hevc", sourceWindow, 30, "34", "60", "12000", hevc},
		{"hevc", sourceWindow, 60, "17", "120", "18000", hevc},
	} {
		source := map[uint32]string{sourceMonitor: "screen", sourceWindow: "window"}[tc.sourceType]
		t.Run(fmt.Sprintf("%s %s at %d fps", tc.codec, source, tc.fps), func(t *testing.T) {
			s := newSession(nil, device{}, castOptions{FPS: tc.fps})
			s.fitToScreen(1536, 960, tc.sourceType)
			scale, raw := screen, screenRaw
			if tc.sourceType == sourceWindow {
				scale, raw = window, windowRaw
			}
			postproc, encoder, _ := vaElements(tc.codec)
			want := strings.NewReplacer("{postproc}", postproc, "{encoder}", encoder, "{fps}", strconv.Itoa(tc.fps),
				"{keepalive}", tc.keepalive, "{gop}", tc.gop, "{kbps}", tc.kbps,
			).Replace(head + scale + rate + raw + enc + tc.out + sink)
			got := s.videoPipeline(&portalSession{fd: os.Stdin, node: 7, sourceType: tc.sourceType}, tc.codec)
			if got != want {
				t.Errorf("pipeline =\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// fakeEncoders replaces this machine's GStreamer elements and the test encode.
// failing names the encoder that fails it. tested receives each one tested.
func fakeEncoders(t *testing.T, failing string, elements ...string) (tested *[]string) {
	set(t, &pickEncoders, func(codec string) []videoEncoder {
		return chooseEncoders(codec, nil, func(n string) bool { return slices.Contains(elements, n) }, 28)
	})
	set(t, &encoderTests, map[string]error{})
	set(t, &rescan, func() {})
	tested = new([]string)
	set(t, &testEncode, func(_ context.Context, desc string, _ time.Duration) error {
		name := regexp.MustCompile(`(\w+) name=enc`).FindStringSubmatch(desc)[1]
		*tested = append(*tested, name)
		if name == failing {
			return errors.New("no device")
		}
		return nil
	})
	captureLog(t)
	return tested
}

func TestOfferHasOnlyWorkingEncoders(t *testing.T) {
	va, nv := []string{"vapostproc", "vah264enc", "vah265enc"}, []string{"nvh264enc", "nvh265enc"}
	cpu := []string{"openh264enc", "x264enc"}
	for _, c := range []struct {
		name, codec, failing string
		elements             []string
		want, tested         []string
		err                  string
	}{
		{"NVENC, HEVC preferred", "auto", "", nv, []string{"hevc", "h264"}, []string{"nvh265enc", "nvh264enc"}, ""},
		{"HEVC fails its test", "auto", "nvh265enc", nv, []string{"h264"}, []string{"nvh265enc", "nvh264enc"}, ""},
		{"the only codec asked for fails its test", "h264", "nvh264enc", nv, nil, []string{"nvh264enc"},
			"no working encoder for h264: nvh264enc failed its test: no device"},
		{"no encoder", "auto", "", nil, nil, nil, "no working encoder for hevc or h264"},
		{"VA-API needs no test", "auto", "", slices.Concat(va, nv), []string{"hevc", "h264"}, nil, ""},
		{"NVENC adds nothing to VA-API", "auto", "", []string{"vapostproc", "vah264enc", "nvh265enc"}, []string{"h264"}, nil, ""},
		{"the CPU has no HEVC", "auto", "", cpu, []string{"h264"}, []string{"x264enc"}, ""},
		{"HEVC asked for, but only the CPU is there", "hevc", "", cpu, nil, nil, "no working encoder for hevc"},
		{"x264 fails its test", "auto", "x264enc", cpu, []string{"h264"}, []string{"x264enc", "openh264enc"}, ""},
		{"the CPU stays out while NVENC works", "auto", "nvh264enc", slices.Concat(nv, cpu), []string{"hevc"}, []string{"nvh265enc", "nvh264enc"}, ""},
		{"NVENC fails its test", "h264", "nvh264enc", slices.Concat(nv, cpu), []string{"h264"}, []string{"nvh264enc", "x264enc"}, ""},
		{"nothing passes its test", "auto", "openh264enc", []string{"openh264enc"}, nil, []string{"openh264enc"},
			"no working encoder for hevc or h264: openh264enc failed its test: no device"},
		{"the CPU adds nothing to VA-API", "auto", "", []string{"vapostproc", "vah265enc", "x264enc"}, []string{"hevc"}, nil, ""},
		{"unless HEVC is asked for", "hevc", "", []string{"vapostproc", "vah264enc", "nvh265enc"}, []string{"hevc"}, []string{"nvh265enc"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			tested := fakeEncoders(t, c.failing, c.elements...)
			got, err := newSession(nil, device{}, castOptions{Codec: c.codec}).videoCodecs(t.Context())
			if text := errText(err); text != c.err {
				t.Errorf("error %q, want %q", text, c.err)
			}
			if !slices.Equal(got, c.want) || !slices.Equal(*tested, c.tested) {
				t.Errorf("offers %v after testing %v, want %v after %v", got, *tested, c.want, c.tested)
			}
		})
	}
}

// Before the CPU is used, GStreamer looks for a driver installed since it started.
func TestDriverInstalledSinceTheStart(t *testing.T) {
	for _, c := range []struct {
		name          string
		before, after []string
		want          string
		rescans       int
	}{
		{"nothing new", []string{"x264enc"}, nil, "x264enc", 1},
		{"NVIDIA's driver", []string{"x264enc"}, []string{"nvh264enc", "x264enc"}, "nvh264enc", 1},
		{"a GPU encoder is there", []string{"nvh264enc", "x264enc"}, nil, "nvh264enc", 0},
	} {
		fakeEncoders(t, "")
		elements, rescans := c.before, 0
		set(t, &pickEncoders, func(codec string) []videoEncoder {
			return chooseEncoders(codec, nil, func(n string) bool { return slices.Contains(elements, n) }, 28)
		})
		set(t, &rescan, func() {
			rescans++
			if c.after != nil {
				elements = c.after
			}
		})
		s := newSession(nil, device{}, castOptions{})
		if _, err := s.videoCodecs(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := s.encoders["h264"].element; got != c.want || rescans != c.rescans {
			t.Errorf("%s: %s after %d rescans, want %s after %d", c.name, got, rescans, c.want, c.rescans)
		}
	}
}

func TestCPUMirrorsAt1080pAtMost(t *testing.T) {
	const cpu, gpu = "x264enc", "nvh264enc"
	uhd := castOptions{Width: 3840, Height: 2160, FPS: 60}
	explicit := uhd
	explicit.Kbps = 40000
	for _, c := range []struct {
		name, encoder    string
		opts             castOptions
		source           uint32
		srcW, srcH       int
		w, h, kbps       int
		codecParameterIs string
	}{
		{"4K screen", cpu, uhd, sourceMonitor, 3840, 2160, 1920, 1080, 18000, "avc1.4D402A"},
		{"16:10 screen", cpu, uhd, sourceMonitor, 2560, 1600, 1728, 1080, 16200, "avc1.4D402A"},
		{"window", cpu, uhd, sourceWindow, 800, 600, 1920, 1080, 18000, "avc1.4D402A"},
		{"explicit bitrate", cpu, explicit, sourceMonitor, 3840, 2160, 1920, 1080, 40000, "avc1.4D402A"},
		{"720p", cpu, castOptions{Width: 1280, Height: 720}, sourceMonitor, 3840, 2160, 1280, 720, 5333, "avc1.4D4028"},
		{"4K on the GPU", gpu, uhd, sourceMonitor, 3840, 2160, 3840, 2160, 72000, "avc1.4D4034"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeEncoders(t, "", c.encoder)
			s := newSession(nil, device{}, c.opts)
			before := s.opts
			if _, err := s.videoCodecs(t.Context()); err != nil {
				t.Fatal(err)
			}
			s.fitToScreen(c.srcW, c.srcH, c.source)
			offer := s.videoOffer("h264", 1, 101, 1, keys{})
			got := []any{offer["resolutions"], offer["maxBitRate"], offer["codecParameter"]}
			want := []any{[]any{map[string]int{"width": c.w, "height": c.h}}, c.kbps * 1000, c.codecParameterIs}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("offers %v, want %v", got, want)
			}
			if s.opts != before {
				t.Errorf("the request for the next device became %+v, was %+v", s.opts, before)
			}
		})
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// started is a pipeline startScreen asked for.
type started struct {
	desc    string
	bounded bool
	reopens bool // a source that fails on a resize can get a new connection
}

// failStarts records the pipelines instead of starting them. Each one fails.
func failStarts(t *testing.T) *[]started {
	all := new([]started)
	set(t, &startScreenCast, func(desc string, bounded bool, reopen func() (int, error)) (*gstPipeline, error) {
		*all = append(*all, started{desc, bounded, reopen != nil})
		return nil, fmt.Errorf("start %d failed", len(*all))
	})
	return all
}

func TestVAAPIStartsAsBefore(t *testing.T) {
	tested := fakeEncoders(t, "", "vapostproc", "vah264enc", "vah265enc")
	logged := captureLog(t)
	for _, sourceType := range []uint32{sourceMonitor, sourceWindow} {
		starts := failStarts(t)
		s := newSession(nil, device{}, castOptions{})
		if _, err := s.videoCodecs(t.Context()); err != nil {
			t.Fatal(err)
		}
		portal := &portalSession{fd: os.Stdin, node: 7, sourceType: sourceType}
		_, _, err := s.startScreen(t.Context(), portal, "hevc")
		if errText(err) != "start 1 failed" {
			t.Errorf("got %v, want the error as it is", err)
		}
		if want := []started{{s.videoPipeline(portal, "hevc"), sourceType == sourceWindow, true}}; !slices.Equal(*starts, want) {
			t.Errorf("started %v\nwant %v", *starts, want)
		}
	}
	if len(*tested) > 0 {
		t.Errorf("tested %v", *tested)
	}
	if want := regexp.MustCompile(`encoder: vah265enc \(vaapi\), GStreamer \d+\.\d+\.\d+\n`); !want.MatchString(logged.String()) {
		t.Errorf("the log lacks the encoder:\n%s", logged)
	}
}

// A pipeline uses up its connection to PipeWire, so the second way needs a new
// one from the portal. After a failed start the encoders are tested again.
func TestSecondWayGetsANewConnection(t *testing.T) {
	t.Run("screen", func(t *testing.T) { secondWay(t, sourceMonitor, 1728) })
	t.Run("window", func(t *testing.T) { secondWay(t, sourceWindow, 1920) })
}

func secondWay(t *testing.T, sourceType uint32, width int) {
	var files []*os.File
	for _, name := range []string{"first", "second"} {
		f, err := os.Create(filepath.Join(t.TempDir(), name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		files = append(files, f)
	}
	fake, portal := startFakePortal(t, files...)
	defer portal.Close()
	portal.sourceType = sourceType
	first := portal.fd
	tested := fakeEncoders(t, "", "nvh264enc", "nvh265enc")
	t.Setenv("CAST_CAPTURE", "")
	ways := captureWays() // both, in an order that depends on the machine
	starts := failStarts(t)

	s := newSession(nil, device{}, castOptions{Kbps: 8000, FPS: 60})
	if _, err := s.videoCodecs(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.fitToScreen(1536, 960, sourceType)
	e := pickEncoders("h264")[0]
	format := screenFormat{width, 1080, 60, 8000}
	bounded := sourceType == sourceWindow
	want := []started{{screenPipeline(e, ways[0], first.Fd(), 7, format), bounded, true}}
	_, _, err := s.startScreen(s.ctx, portal, "h264")
	want = append(want, started{screenPipeline(e, ways[1], portal.fd.Fd(), 7, format), bounded, true})
	if !slices.Equal(*starts, want) {
		t.Errorf("started %v\nwant %v", *starts, want)
	}
	if text := fmt.Sprintf("screen over %v failed: start 1 failed; screen over %v failed: start 2 failed", ways[0], ways[1]); errText(err) != text {
		t.Errorf("got %v\nwant %s", err, text)
	}
	got, err := portal.fd.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if second, _ := files[1].Stat(); !os.SameFile(got, second) {
		t.Fatal("the second way did not get the second connection")
	}
	if _, err := first.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("the first connection is still open: %v", err)
	}
	for i := range 2 {
		if session := <-fake.asked; session != portal.session {
			t.Errorf("connection %d is for session %s, want %s", i+1, session, portal.session)
		}
	}
	if len(fake.asked) > 0 {
		t.Error("more than one connection for the second way")
	}

	*tested = nil
	s.videoCodecs(t.Context())
	if want := []string{"nvh265enc", "nvh264enc"}; !slices.Equal(*tested, want) {
		t.Errorf("after a failed start %v were tested, want %v", *tested, want)
	}
	*tested = nil
	s.cancel()
	s.startScreen(s.ctx, portal, "h264")
	s.videoCodecs(t.Context())
	if len(*tested) > 0 {
		t.Errorf("after a cancelled start %v were tested again", *tested)
	}
}

func TestShareThatEndsDuringTheStart(t *testing.T) {
	for _, what := range []string{"portal session", "window"} {
		t.Run(what, func(t *testing.T) {
			f, err := os.Create(filepath.Join(t.TempDir(), "remote"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			fake, portal := startFakePortal(t, f)
			defer portal.Close()
			<-fake.asked
			fakeEncoders(t, "", "nvh264enc")
			t.Setenv("CAST_CAPTURE", "")
			failStarts(t)
			s := newSession(nil, device{}, castOptions{})
			if _, err := s.videoCodecs(t.Context()); err != nil {
				t.Fatal(err)
			}
			window := make(chan struct{})
			var ended time.Time
			go func() {
				<-fake.asked // for the second way. The portal never answers
				ended = time.Now()
				close(map[string]chan struct{}{"portal session": portal.closed, "window": window}[what])
			}()
			ctx, started := untilClosed(s.ctx, portal.closed, window, nil)
			defer started()
			if _, _, err := s.startScreen(ctx, portal, "h264"); !errors.Is(err, context.Canceled) {
				t.Errorf("got %v", err)
			}
			if took := time.Since(ended); took > time.Second {
				t.Errorf("gave up after %v", took)
			}
			if tested, _ := lastTest("nvh264enc"); !tested {
				t.Error("the test of the encoder is forgotten")
			}
		})
	}
}
