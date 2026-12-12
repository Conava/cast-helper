package main

import (
	"fmt"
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
	s.fitToScreen(1536, 960)
	if s.encW != 1728 || s.encH != 1080 {
		t.Fatalf("size = %dx%d", s.encW, s.encH)
	}
	if want := 12000 * 1728 * 1080 / (1920 * 1080); s.kbps != want || want >= full {
		t.Errorf("kbps = %d, want %d (full box %d)", s.kbps, want, full)
	}
}

func TestFitToScreenKeepsExplicitBitrate(t *testing.T) {
	s := newSession(nil, device{}, castOptions{Kbps: 8000})
	s.fitToScreen(1536, 960)
	if s.kbps != 8000 {
		t.Errorf("kbps = %d, want 8000", s.kbps)
	}
}

// A device switch builds the next session from s.opts, so fitting must leave
// the client's request alone.
func TestFitToScreenLeavesRequestedOptions(t *testing.T) {
	s := newSession(nil, device{}, castOptions{})
	s.fitToScreen(1536, 960)
	if s.opts.Width != 1920 || s.opts.Height != 1080 || s.opts.Kbps != 0 {
		t.Errorf("opts = %dx%d %d kbps, want the request 1920x1080 and auto", s.opts.Width, s.opts.Height, s.opts.Kbps)
	}
	next := newSession(nil, device{}, s.opts)
	next.fitToScreen(2560, 1440)
	if next.encW != 1920 || next.encH != 1080 || next.kbps != autoKbps(1920, 1080, 30) {
		t.Errorf("next = %dx%d %d kbps", next.encW, next.encH, next.kbps)
	}
}

func TestVideoOfferUsesFittedSize(t *testing.T) {
	s := newSession(nil, device{}, castOptions{})
	s.fitToScreen(1536, 960)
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
	if !strings.Contains(s.videoPipeline(p, "h264"), "add-borders=true") {
		t.Error("unknown screen size should keep the letterboxing fallback")
	}
	s.fitToScreen(1536, 960)
	got := s.videoPipeline(p, "h264")
	if strings.Contains(got, "add-borders=true") || !strings.Contains(got, "width=1728,height=1080") ||
		!strings.Contains(got, fmt.Sprintf("bitrate=%d", s.kbps)) {
		t.Errorf("fitted pipeline = %s", got)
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
