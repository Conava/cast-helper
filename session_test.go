package main

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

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
	for name, desc := range map[string]string{
		"video": video, "audio both": audioPipelineFor("both"), "audio tv": audioPipelineFor("tv"),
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
