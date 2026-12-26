package main

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

func TestTiledLayout(t *testing.T) {
	for caps, want := range map[string]bool{
		"video/x-raw(memory:DMABuf), format=(string)DMA_DRM, drm-format=(string)XR24:0x0300000000606014, width=(int)1920": true,
		"video/x-raw(memory:DMABuf), format=(string)DMA_DRM, width=(int)1920, drm-format=(string)XR24:0x0200000000000a04": true,
		"video/x-raw(memory:DMABuf), format=(string)DMA_DRM, drm-format=(string)XR24, width=(int)1920":                    false,
		"video/x-raw(memory:DMABuf), format=(string)DMA_DRM, drm-format=(string)XR24:0x0000000000000000, width=(int)1920": false,
		"video/x-raw(memory:DMABuf), format=(string)BGRx, width=(int)1920":                                                false,
		"video/x-raw, format=(string)BGRx, width=(int)1920, height=(int)1080":                                             false,
	} {
		if got := tiledLayout.MatchString(caps); got != want {
			t.Errorf("%s: tiled %v, want %v", caps, got, want)
		}
	}
}

// Linear DMA-BUFs end up as the right picture: in OpenGL where the driver takes
// them, otherwise through the copy.
func TestLinearBuffersGiveAPicture(t *testing.T) { inGLChild(t, linearBuffersGiveAPicture) }

func linearBuffersGiveAPicture(t *testing.T) {
	needElements(t, "glupload", "glshader", "videoconvertscale")
	const (
		w, h   = 640, 360
		source = "videotestsrc is-live=true pattern=red ! video/x-raw,format=BGRx,framerate=30/1,width=640,height=360 ! "
	)
	asks, isBuf := linearStaysBlack, isDMABuf
	for _, c := range []struct {
		name, export string // export: turns the memory of the source into what the compositor sends
		refuses      bool   // act as NVIDIA's driver
	}{
		{"with their layout in the caps", "glupload ! video/x-raw(memory:DMABuf),format=DMA_DRM ! ", false},
		{"in plain caps", "", false},
		{"with their layout in the caps, refused", "glupload ! video/x-raw(memory:DMABuf),format=DMA_DRM ! ", true},
		{"in plain caps, refused", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var linear, black atomic.Bool
			set(t, &isDMABuf, func(mem uintptr) bool {
				is := isBuf(mem)
				linear.Store(linear.Load() || is)
				return is
			})
			set(t, &linearStaysBlack, func(upload uintptr) (bool, bool) {
				b, known := asks(upload)
				if !known {
					t.Error("no OpenGL context at the first picture")
				}
				black.Store(b || c.refuses)
				return b || c.refuses, known
			})
			logged := captureLog(t)
			start := func(way captureWay) (*gstPipeline, error) {
				export := c.export
				if way == wayCopy {
					export = "" // a compositor sends shared memory when asked for it
				}
				scale, _ := videoEncoder{format: "NV12"}.scaleTo(way, w, h)
				return startScreenPipeline(source+export+"identity name=src ! "+scale+
					" ! identity name=enc ! appsink name=out sync=false max-buffers=2", false)
			}
			p, err := startWays(t.Context(), []captureWay{wayGL, wayCopy}, 10*time.Second, start,
				func(context.Context) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			defer p.Stop()
			if !linear.Load() {
				t.Skip("GStreamer makes no DMA-BUFs here")
			}
			f := p.pending
			if len(f) != w*h*3/2 {
				t.Fatalf("a frame of %d bytes", len(f))
			}
			uv := w*h + h/4*w + w/2
			got := [3]int{int(f[h/2*w+w/2]), int(f[uv]), int(f[uv+1])}
			for i, red := range [3]int{63, 102, 240} { // rounded differently by the two ways
				if got[i] < red-1 || got[i] > red+1 {
					t.Errorf("the picture is %v and not red", got)
					break
				}
			}
			want := wayGL
			if black.Load() {
				want = wayCopy
			}
			if text := logged.String(); !strings.Contains(text, "first picture over "+want.String()) || strings.Contains(text, errLinear.Error()) != black.Load() {
				t.Errorf("want %v:\n%s", want, text)
			}
		})
	}
}

// The buffers of a running cast can change, too, on a resize for example.
func TestBuffersTurnLinear(t *testing.T) {
	needElements(t, "videotestsrc", "capsfilter", "appsink")
	if err := loadGstGL(); err != nil {
		t.Skip(err)
	}
	var turned atomic.Bool
	set(t, &isDMABuf, func(uintptr) bool { return turned.Load() })
	set(t, &linearStaysBlack, func(uintptr) (bool, bool) { return true, true })
	// offers are the caps of the source. Its shape stands in for the memory, which
	// videotestsrc can't choose: 2/1 for DMA-BUFs, 1/1 for shared memory.
	start := func(t *testing.T, offers string, window, sendsMemory bool) *gstPipeline {
		turned.Store(false)
		p, err := startPipeline("videotestsrc name=src is-live=true ! "+offers+" ! capsfilter name=capture caps=video/x-raw(ANY),pixel-aspect-ratio=2/1 ! "+
			"identity name=upload ! identity name=enc ! appsink name=out sync=false", true, window,
			func() (int, error) { turned.Store(!sendsMemory); return 0, nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Stop)
		if err := p.awaitOutput(t.Context(), 5*time.Second); err != nil {
			t.Fatal(err)
		}
		turned.Store(true)
		return p
	}
	failure := func(p *gstPipeline, wait time.Duration) string {
		select {
		case reason := <-p.failed:
			return reason
		case <-time.After(wait):
			return ""
		}
	}

	t.Run("the source also has shared memory", func(t *testing.T) {
		logged := captureLog(t)
		p := start(t, "video/x-raw", false, true)
		for deadline := time.Now().Add(10 * time.Second); turned.Load() && len(p.failed) == 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the source was not reconnected")
			}
		}
		for range 100 { // more than were waiting
			if _, err := p.Pull(); err != nil {
				t.Fatal(err)
			}
		}
		if reason := failure(p, 0); reason != "" {
			t.Errorf("failed: %s", reason)
		}
		caps := gstPadGetCurrentCaps(p.watch.pad)
		s := gstCapsToString(caps)
		if text := goString(s); !strings.HasPrefix(text, "video/x-raw, ") || !strings.Contains(text, "pixel-aspect-ratio=(fraction)1/1") {
			t.Errorf("the source still sends %s", text)
		}
		gstFree(unsafe.Pointer(s))
		gstMiniObjectUnref(caps)
		p.Stop() // ends the goroutine that logs
		if n := strings.Count(logged.String(), "asking for shared memory"); n != 1 {
			t.Errorf("asked %d times:\n%s", n, logged)
		}
	})
	t.Run("the source keeps sending linear buffers", func(t *testing.T) {
		captureLog(t)
		if got := failure(start(t, "video/x-raw", false, false), 10*time.Second); got != errLinear.Error() {
			t.Errorf("failed with %q, want %q", got, errLinear)
		}
	})
	for name, window := range map[string]bool{"screen": false, "window": true} {
		t.Run("the source of a "+name+" has no shared memory", func(t *testing.T) {
			captureLog(t)
			p := start(t, "video/x-raw,pixel-aspect-ratio=2/1", window, true)
			want := errLinear.Error() + ", and it offers no shared memory: "
			if got := failure(p, 10*time.Second); !strings.HasPrefix(got, want) || !strings.Contains(got, "not-negotiated") {
				t.Errorf("failed with %q, want %q and the reason", got, want)
			}
		})
	}
	t.Run("at the start", func(t *testing.T) {
		turned.Store(true)
		p, err := startScreenPipeline("videotestsrc name=src is-live=true ! identity name=upload ! identity name=enc ! appsink name=out", false)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Stop()
		if err := p.awaitOutput(t.Context(), 5*time.Second); !errors.Is(err, errLinear) {
			t.Errorf("got %v", err)
		}
	})
}
