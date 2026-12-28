package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNeedsConvert(t *testing.T) {
	for _, c := range []struct {
		v      videoInfo
		want   bool
		tw, th int
	}{
		{videoInfo{width: 7680, height: 4320, codec: "video/x-h265"}, true, 3840, 2160},
		{videoInfo{width: 4320, height: 7680, codec: "video/x-h265"}, true, 2160, 3840},
		{videoInfo{width: 3840, height: 2160, codec: "video/x-h265"}, false, 3840, 2160},
		{videoInfo{width: 1920, height: 1080, codec: "video/x-av1"}, true, 1920, 1080},
		{videoInfo{width: 5760, height: 2880, codec: "video/x-h264"}, true, 3840, 1920},
	} {
		w, h := c.v.target()
		if c.v.needsConvert() != c.want || w != c.tw || h != c.th {
			t.Errorf("%+v: convert %v to %dx%d", c.v, c.v.needsConvert(), w, h)
		}
	}
}

// The whole VA-API conversion, so that any change to it is deliberate.
func TestConvertPipelineVAAPI(t *testing.T) {
	const (
		video = "filesrc name=src ! decodebin name=d d. ! queue ! {postproc} ! " +
			"video/x-raw(memory:VAMemory),width=3840,height=2160 ! " +
			"{encoder} rate-control=cbr bitrate=30000 key-int-max=60 b-frames=0 ! h265parse ! " +
			"video/x-h265,stream-format=hvc1 ! mux.video_0 "
		audio = "d. ! queue ! audioconvert ! audioresample ! avenc_aac bitrate=256000 ! aacparse ! mux.audio_0 "
		mux   = "mp4mux name=mux faststart=true ! filesink name=sink"
	)
	postproc, encoder, _ := vaElements("hevc")
	names := strings.NewReplacer("{postproc}", postproc, "{encoder}", encoder)
	for _, tc := range []struct {
		name  string
		audio bool
		want  string
	}{
		{"with sound", true, video + audio + mux},
		{"without sound", false, video + mux},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := convertPipeline(videoInfo{width: 7680, height: 4320, codec: "video/x-h265", audio: tc.audio})
			if want := names.Replace(tc.want); got != want {
				t.Errorf("pipeline =\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestCPUTarget(t *testing.T) {
	for _, c := range []struct {
		name         string
		w, h, tw, th int
	}{
		{"8K", 7680, 4320, 1920, 1080},
		{"4K portrait", 2160, 3840, 1080, 1920},
		{"1080p AV1 keeps its size", 1920, 1080, 1920, 1080},
		{"small keeps its size", 640, 360, 640, 360},
		{"odd sizes", 853, 481, 852, 480},
		{"just too large", 1921, 1081, 1918, 1080},
		{"wide", 3840, 1600, 1920, 800},
		{"square", 2000, 2000, 1080, 1080},
	} {
		if w, h := (videoInfo{width: c.w, height: c.h}).cpuTarget(); w != c.tw || h != c.th {
			t.Errorf("%s: got %dx%d, want %dx%d", c.name, w, h, c.tw, c.th)
		}
	}
}

func TestConvertThreads(t *testing.T) {
	for cpus, want := range map[int]int{1: 1, 2: 1, 8: 4, 16: 8, 32: 8} {
		if got := convertThreads(cpus); got != want {
			t.Errorf("%d CPUs: got %d, want %d", cpus, got, want)
		}
	}
}

// The whole NVENC and CPU conversions.
func TestConvertPipelineSystemMemory(t *testing.T) {
	const (
		head  = "filesrc name=src ! decodebin name=d d. ! queue ! videoconvertscale n-threads=4 ! "
		uhd   = "video/x-raw,format=NV12,width=3840,height=2160 ! deinterlace fields=top ! "
		fhd   = ",width=1920,height=1080 ! deinterlace fields=top ! "
		hevc  = " ! h265parse ! video/x-h265,stream-format=hvc1 ! mux.video_0 "
		h264  = " ! video/x-h264,profile=main ! h264parse ! video/x-h264,stream-format=avc ! mux.video_0 "
		audio = "d. ! queue ! audioconvert ! audioresample ! avenc_aac bitrate=256000 ! aacparse ! mux.audio_0 "
		mux   = "mp4mux name=mux faststart=true ! filesink name=sink"
	)
	for _, c := range []struct {
		name    string
		element string
		minor   uint32
		video   string
	}{
		{"NVENC", "nvh265enc", 26,
			uhd + "nvh265enc preset=p4 tune=high-quality rc-mode=cbr bitrate=30000 gop-size=60" + hevc},
		{"NVENC on GStreamer 1.24", "nvcudah265enc", 24,
			uhd + "nvcudah265enc preset=p4 tune=high-quality rate-control=cbr bitrate=30000 gop-size=60" + hevc},
		{"x264", "x264enc", 28,
			"video/x-raw,format=NV12" + fhd + "x264enc speed-preset=veryfast bitrate=12000 key-int-max=60 bframes=0 threads={threads}" + h264},
		{"OpenH264", "openh264enc", 28,
			"video/x-raw,format=I420" + fhd + "openh264enc rate-control=bitrate bitrate=12000000 gop-size=60 multi-thread={threads} slice-mode=auto" + h264},
	} {
		t.Run(c.name, func(t *testing.T) {
			codec := "h264"
			if strings.Contains(c.element, "265") {
				codec = "hevc"
			}
			found := chooseEncoders(codec, nil, func(n string) bool { return n == c.element }, c.minor)
			if len(found) != 1 {
				t.Fatalf("found %v", found)
			}
			video := strings.ReplaceAll(c.video, "{threads}", strconv.Itoa(convertThreads(runtime.NumCPU())))
			v := videoInfo{width: 7680, height: 4320, codec: "video/x-h265", audio: true}
			if got, want := systemPipeline(v, found[0]), head+video+audio+mux; got != want {
				t.Errorf("pipeline =\n%s\nwant\n%s", got, want)
			}
			v.audio = false
			if got, want := systemPipeline(v, found[0]), head+video+mux; got != want {
				t.Errorf("without sound =\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestConversionEncoder(t *testing.T) {
	va, nv := []string{"vapostproc", "vah264enc", "vah265enc"}, []string{"nvh264enc", "nvh265enc"}
	cpu := []string{"openh264enc", "x264enc"}
	for _, c := range []struct {
		name, failing string
		elements      []string
		want          string
		tested        []string
		err           string
	}{
		{"VA-API needs no test", "", slices.Concat(va, nv, cpu), "vah265enc", nil, ""},
		{"NVENC", "", slices.Concat(nv, cpu), "nvh265enc", []string{"nvh265enc"}, ""},
		{"NVENC fails its test", "nvh265enc", slices.Concat(nv, cpu), "x264enc", []string{"nvh265enc", "x264enc"}, ""},
		{"an NVENC without HEVC", "", append([]string{"nvh264enc"}, cpu...), "x264enc", []string{"x264enc"}, ""},
		{"VA-API without HEVC", "", []string{"vapostproc", "vah264enc", "x264enc"}, "x264enc", []string{"x264enc"}, ""},
		{"x264 fails its test", "x264enc", cpu, "openh264enc", []string{"x264enc", "openh264enc"}, ""},
		{"nothing works", "openh264enc", []string{"openh264enc"}, "", []string{"openh264enc"},
			"no working encoder to convert with: openh264enc failed its test: no device"},
		{"nothing installed", "", nil, "", nil, "no working encoder to convert with"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tested := fakeEncoders(t, c.failing, c.elements...)
			set(t, &convertCPU, func() []videoEncoder {
				return chooseCPU(func(n string) bool { return slices.Contains(c.elements, n) })
			})
			e, err := conversionEncoder(t.Context())
			msg := ""
			if err != nil {
				msg = err.Error()
			}
			if e.element != c.want || msg != c.err || !slices.Equal(*tested, c.tested) {
				t.Errorf("got %q, tested %q, error %q", e.element, *tested, msg)
			}
		})
	}
}

func TestCancelledConversionTestsNoFurtherEncoder(t *testing.T) {
	fakeEncoders(t, "", "nvh265enc")
	set(t, &convertCPU, func() []videoEncoder { return []videoEncoder{testX264} })
	ctx, cancel := context.WithCancel(t.Context())
	runs := 0
	set(t, &testEncode, func(ctx context.Context, _ string, _ time.Duration) error { runs++; cancel(); return ctx.Err() })
	if _, err := conversionEncoder(ctx); !errors.Is(err, context.Canceled) || runs != 1 {
		t.Errorf("%v after %d tests", err, runs)
	}
	if tested, err := lastTest("nvh265enc"); tested {
		t.Errorf("the cancelled test left a result: %v", err)
	}
}

// A short clip that is larger than 1080p, converted without a GPU encoder.
func TestConvertOnCPU(t *testing.T) {
	for _, element := range []string{"x264enc", "openh264enc"} {
		t.Run(element, func(t *testing.T) {
			needElements(t, element, "jpegenc", "matroskamux", "avenc_aac", "mp4mux")
			if err := loadDiscoverer(); err != nil {
				t.Skip(err)
			}
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			set(t, &pickEncoders, func(string) []videoEncoder { return nil })
			set(t, &convertCPU, func() []videoEncoder {
				return chooseCPU(func(n string) bool { return n == element })
			})
			set(t, &encoderTests, map[string]error{})
			logged := captureLog(t)

			clip := filepath.Join(t.TempDir(), "clip.mkv")
			err := runGst(context.Background(), "videotestsrc num-buffers=15 ! video/x-raw,width=2000,height=1200,framerate=30/1 ! "+
				"jpegenc ! matroskamux name=mux ! filesink name=sink audiotestsrc num-buffers=22 ! audioconvert ! mux.",
				map[string]map[string]string{"sink": {"location": clip}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			v, err := probeVideo(clip)
			if err != nil {
				t.Fatal(err)
			}
			var progress []float64
			out, err := convertVideo(context.Background(), clip, v, func(p float64) { progress = append(progress, p) })
			if err != nil {
				t.Fatal(err)
			}
			got, err := probeVideo(out)
			if err != nil {
				t.Fatal(err)
			}
			if want := (videoInfo{width: 1800, height: 1080, codec: "video/x-h264", audio: true}); got != want {
				t.Errorf("output %+v, want %+v", got, want)
			}
			if b, err := os.ReadFile(out); err != nil || !bytes.Contains(b, []byte("avc1")) {
				t.Errorf("no avc1 track in the MP4: %v", err)
			}
			if len(progress) == 0 || progress[len(progress)-1] != 1 || slices.Max(progress) > 1 {
				t.Errorf("progress %v", progress)
			}
			if want := "to 1800x1080 H.264 with " + element + " (cpu)"; !strings.Contains(logged.String(), want) {
				t.Errorf("log lacks %q:\n%s", want, logged)
			}
		})
	}
}

// CUDA can break after a passed test, by a suspend for example.
func TestFailedConversionForgetsNVENCTest(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		name, kind string
		ctx        context.Context
		kept       bool
	}{
		{"NVENC", kindNVENC, context.Background(), false},
		{"cancelled", kindNVENC, cancelled, true},
		{"CPU", kindCPU, context.Background(), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			// No such element, so the pipeline fails.
			set(t, &pickEncoders, func(string) []videoEncoder {
				return []videoEncoder{{kind: c.kind, codec: "hevc", element: "nosuchenc"}}
			})
			set(t, &convertCPU, func() []videoEncoder { return nil })
			set(t, &encoderTests, map[string]error{"nosuchenc": nil})
			captureLog(t)
			if _, err := convertVideo(c.ctx, "clip", videoInfo{width: 640, height: 360}, nil); err == nil {
				t.Fatal("converted")
			}
			if kept, _ := lastTest("nosuchenc"); kept != c.kept {
				t.Errorf("test result kept: %v, want %v", kept, c.kept)
			}
		})
	}
}

// NVENC takes progressive frames only. A caps filter stands in for it.
func TestConvertDeinterlaces(t *testing.T) {
	needElements(t, "videotestsrc", "matroskamux", "matroskademux", "videoconvertscale", "deinterlace")
	dir := t.TempDir()
	run := func(t *testing.T, desc string, files map[string]string) {
		t.Helper()
		props := map[string]map[string]string{}
		for name, file := range files {
			props[name] = map[string]string{"location": file}
		}
		if err := runGst(context.Background(), desc, props, nil); err != nil {
			t.Fatal(err)
		}
	}
	const w, h, frames = 320, 240, 5
	chain := systemPipeline(videoInfo{width: w, height: h}, videoEncoder{kind: kindNVENC, codec: "hevc", element: "nvh265enc", format: "NV12"})
	chain, _, _ = strings.Cut(chain, "nvh265enc")
	chain += "identity ! video/x-raw,interlace-mode=progressive ! filesink name=sink"
	for _, mode := range []string{"interleaved", "progressive"} {
		t.Run(mode, func(t *testing.T) {
			clip, out := filepath.Join(dir, mode+".mkv"), filepath.Join(dir, mode+".raw")
			run(t, fmt.Sprintf("videotestsrc num-buffers=%d pattern=ball ! video/x-raw,format=I420,width=%d,height=%d,framerate=25/1,interlace-mode=%s ! "+
				"matroskamux ! filesink name=sink", frames, w, h, mode), map[string]string{"sink": clip})
			run(t, chain, map[string]string{"src": clip, "sink": out})
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != frames*w*h*3/2 {
				t.Errorf("%d bytes, want %d frames", len(got), frames)
			}
			if mode != "progressive" {
				return
			}
			plain := filepath.Join(dir, "plain.raw")
			run(t, strings.Replace(chain, "deinterlace fields=top ! ", "", 1), map[string]string{"src": clip, "sink": plain})
			if want, err := os.ReadFile(plain); err != nil || !bytes.Equal(got, want) {
				t.Errorf("progressive frames changed: %v", err)
			}
		})
	}
}

// Set CONVERT_FILE to a real video to check probing and GPU conversion.
func TestConvertFile(t *testing.T) {
	file := os.Getenv("CONVERT_FILE")
	if file == "" {
		t.Skip("set CONVERT_FILE")
	}
	v, err := probeVideo(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("probe: %+v needsConvert=%v", v, v.needsConvert())
	last := 0.0
	out, err := convertVideo(context.Background(), file, v, func(p float64) { last = p })
	defer os.Remove(out)
	if err != nil {
		t.Fatal(err)
	}
	got, err := probeVideo(out)
	t.Logf("output: %+v %v, last progress %.2f", got, err, last)
	e, _ := conversionEncoder(t.Context())
	if _, codec := e.stream(); got.width*got.height > maxPixels || got.codec != codec || got.audio != v.audio {
		t.Errorf("bad output %+v", got)
	}
}

// Needs -race: thumbnails load the libraries from several goroutines.
func TestLoadOnceFromSeveralGoroutines(t *testing.T) {
	calls := 0
	load := loadOnce(func() error {
		calls++
		return nil
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := load(); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if calls != 1 {
		t.Errorf("loaded %d times", calls)
	}
}
