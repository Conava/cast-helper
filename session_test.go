package main

import (
	"fmt"
	"os"
	"strconv"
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
	letterboxed := "add-borders=true ! video/x-raw(memory:VAMemory),format=BGRx,"
	if got := s.videoPipeline(p, "h264"); !strings.Contains(got, letterboxed) {
		t.Errorf("unknown screen size should letterbox on an RGB surface: %s", got)
	}
	s.fitToScreen(1536, 960, sourceMonitor)
	for _, st := range []uint32{0, sourceMonitor} {
		p.sourceType = st
		got := s.videoPipeline(p, "h264")
		if strings.Contains(got, "add-borders=true") || strings.Contains(got, "BGRx") ||
			!strings.Contains(got, "width=1728,height=1080") || !strings.Contains(got, fmt.Sprintf("bitrate=%d", s.kbps)) {
			t.Errorf("monitor pipeline (source type %d) = %s", st, got)
		}
	}
	w := newSession(nil, device{}, castOptions{})
	p.sourceType = sourceWindow
	w.fitToScreen(1901, 2076, p.sourceType)
	if got := w.videoPipeline(p, "h264"); !strings.Contains(got, letterboxed+"width=1920,height=1080") {
		t.Errorf("window pipeline should letterbox into the whole box: %s", got)
	}
}

// The whole VA-API pipeline, so that any change to it is deliberate. Only the
// element names depend on the machine.
func TestVideoPipelineVAAPI(t *testing.T) {
	const (
		head = "pipewiresrc name=src fd=0 path=7 do-timestamp=true keepalive-time={keepalive} provide-clock=false ! " +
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
		sink = "appsink name=out sync=false max-buffers=4"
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
		t.Run(fmt.Sprintf("%s source type %d at %d fps", tc.codec, tc.sourceType, tc.fps), func(t *testing.T) {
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

// A renegotiation restarts PipeWire's clock, and a pipeline running on it
// stalls; see startScreenPipeline.
func TestVideoPipelineAvoidsPipeWireClock(t *testing.T) {
	s := newSession(nil, device{}, castOptions{})
	// name=src attaches startScreenPipeline's sourceWatch.
	if got := s.videoPipeline(&portalSession{}, "h264"); !strings.Contains(got, "pipewiresrc name=src ") ||
		!strings.Contains(got, "provide-clock=false") {
		t.Errorf("pipeline = %s", got)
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
