package main

import (
	"fmt"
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
