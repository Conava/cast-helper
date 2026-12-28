package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// inE2EChild runs scenario in a child process with its own registry and cache,
// and without a VA-API driver or NVENC, as on a machine that has no GPU encoder.
func inE2EChild(t *testing.T, scenario func(t *testing.T)) {
	if os.Getenv("CAST_E2E_CHILD") != "" {
		set(t, &nvEncoders, func() []videoEncoder { return nil })
		pick := pickEncoders
		set(t, &pickEncoders, func(codec string) []videoEncoder {
			return slices.DeleteFunc(pick(codec), func(e videoEncoder) bool { return e.kind == kindNVENC })
		})
		scenario(t)
		return
	}
	dir := t.TempDir()
	runChild(t, "CAST_E2E_CHILD=1", "LIBVA_DRIVERS_PATH="+dir, "GST_REGISTRY="+filepath.Join(dir, "reg"),
		"XDG_CACHE_HOME="+filepath.Join(dir, "cache"))
}

func TestMirrorWithoutGPUEncoder(t *testing.T) {
	inE2EChild(t, func(t *testing.T) {
		t.Setenv("CAST_CAPTURE", "copy")
		castWithoutGPU(t, func(desc string) string { return desc })
	})
}

func TestMirrorWithBrokenOpenGL(t *testing.T) {
	inE2EChild(t, func(t *testing.T) {
		needElements(t, "glshader")
		t.Setenv("CAST_CAPTURE", "")
		if captureWays()[0] != wayGL {
			t.Skip("OpenGL is not tried first without a render node")
		}
		castWithoutGPU(t, replaceIn("precision", "precisiom"))
	})
}

// keptFrames follows a test source and names the element the source watch looks
// at. As pipewiresrc does for its keepalive, it holds on to the last frames,
// those the rate limit drops included. Otherwise their memory is used for the
// next frame, which then passes for a repeat. keptFramesSink ends the pipeline.
const (
	keptFrames     = "tee name=kept ! identity name=src ! "
	keptFramesSink = " kept. ! queue min-threshold-buffers=2 ! fakesink sync=false async=false"
)

// castWithoutGPU mirrors a red window from the codec offer to decoded frames.
// edit changes each pipeline before it starts.
func castWithoutGPU(t *testing.T, edit func(string) string) {
	needElements(t, "videotestsrc", "videoconvertscale", "h264parse")
	decoder := "avdec_h264"
	if !hasElement(decoder) {
		decoder = "openh264dec"
	}
	needElements(t, decoder)
	if !cpuEncoder() {
		t.Skip("needs a CPU encoder")
	}
	if got := dependencyReport()["encoder"]; got != kindCPU {
		t.Fatalf("check says encoder %v, want %s", got, kindCPU)
	}

	logged := captureLog(t)
	// An animated all-red pattern: a still one sends the same memory for every
	// frame, which the source watch takes for a compositor repeating itself.
	const source = "videotestsrc is-live=true pattern=ball foreground-color=0xffff0000 background-color=0xffff0000 ! " +
		"capsfilter name=cf caps-change-mode=delayed caps=video/x-raw,format=BGRx,framerate=30/1,width=640,height=360 ! " +
		keptFrames
	set(t, &startScreenCast, func(desc string, bounded bool, _ func() (int, error)) (*gstPipeline, error) {
		_, rest, _ := strings.Cut(desc, " ! ") // drops pipewiresrc
		return startScreenPipeline(edit(source+rest)+keptFramesSink, bounded)
	})
	var remotes []*os.File
	for range 2 {
		f, err := os.CreateTemp(t.TempDir(), "remote")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		remotes = append(remotes, f)
	}
	fake, portal := startFakePortal(t, remotes...)
	t.Cleanup(func() { portal.Close() })
	portal.sourceType = sourceWindow

	s := newSession(nil, device{}, castOptions{Width: 640, Height: 360, FPS: 30, Kbps: 4000})
	codecs, err := s.videoCodecs(t.Context())
	if err != nil || !slices.Equal(codecs, []string{"h264"}) {
		t.Fatalf("offers %v, %v; want only h264", codecs, err)
	}
	p, _, err := s.startScreen(t.Context(), portal, "h264")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()
	want := 1
	if os.Getenv("CAST_CAPTURE") == "" { // the copy comes second, on its own connection
		want = 2
	}
	if n := len(fake.asked); n != want {
		t.Errorf("%d PipeWire connections, want %d", n, want)
	}
	for range len(fake.asked) {
		if got := <-fake.asked; got != portal.session {
			t.Errorf("a connection for session %s, want %s", got, portal.session)
		}
	}

	units := make(chan []byte, 1000)
	keys := make(chan int, 1000) // the number of each key frame
	ended := make(chan struct{})
	go func() {
		n := 0
		readAccessUnits(p, nalCodec{}, func(b []byte, key bool) {
			if key {
				keys <- n
				b = fixColour(b) // as in run
			}
			n++
			units <- b
		})
		close(ended)
	}()
	var stream []byte
	sent := 0
	collect := func(count int) {
		t.Helper()
		for range count {
			select {
			case u := <-units:
				stream = append(stream, u...)
				sent++
			case <-time.After(20 * time.Second):
				t.Fatalf("no unit after %d", sent)
			}
		}
	}

	collect(10)
	cf := gstBinGetByName(p.pipe, "cf")
	gstUtilSetObjectArg(cf, "caps", "video/x-raw,format=BGRx,framerate=30/1,width=180,height=360")
	gstObjectUnref(cf)
	collect(20)
	p.KeyFrame()
	asked := sent
	collect(15) // the next key frame of its own comes at 60
	forced := false
	for len(keys) > 0 {
		n := <-keys
		forced = forced || n >= asked && n < sent
	}
	if !forced {
		t.Errorf("no key frame between unit %d and %d after asking for one", asked, sent)
	}
	control := s.bitrateFor("h264", p)
	for i := range 6 {
		control.update(time.Unix(int64(i), 0), time.Second)
	}
	if !strings.Contains(logged.String(), " -> ") || control.kbps >= control.max {
		t.Errorf("the bitrate stayed at %d of %d kbit/s", control.kbps, control.max)
	}
	collect(20)
	p.Stop()
	<-ended

	dir := t.TempDir()
	in, out := filepath.Join(dir, "cast.h264"), filepath.Join(dir, "cast.nv12")
	if err := os.WriteFile(in, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	err = runGst(t.Context(), "filesrc name=src ! h264parse ! "+decoder+" ! videoconvert ! video/x-raw,format=NV12 ! filesink name=sink",
		map[string]map[string]string{"src": {"location": in}, "sink": {"location": out}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}

	const w, h = 640, 360
	const size = w * h * 3 / 2
	if len(decoded) != sent*size {
		t.Fatalf("%d bytes decoded, want %d frames of %d", len(decoded), sent, size)
	}
	// red and black in BT.709, limited range
	red, black := [3]int{63, 102, 240}, [3]int{16, 128, 128}
	near := func(f []byte, x, y int, want [3]int) bool {
		uv := w*h + y/2*w + x&^1
		for i, v := range [3]int{int(f[y*w+x]), int(f[uv]), int(f[uv+1])} {
			if v < want[i]-4 || v > want[i]+4 {
				return false
			}
		}
		return true
	}
	// Every frame is either full red or, after the resize, red between borders.
	var shapes []string
	for i := range sent {
		f := decoded[i*size : (i+1)*size]
		shape := ""
		switch {
		case near(f, 50, 180, red) && near(f, 320, 180, red) && near(f, 590, 180, red):
			shape = "full"
		case near(f, 50, 180, black) && near(f, 320, 180, red) && near(f, 590, 180, black):
			shape = "bordered"
		default:
			t.Fatalf("frame %d of %d has the wrong colors: Y %d %d %d", i, sent, f[180*w+50], f[180*w+320], f[180*w+590])
		}
		if len(shapes) == 0 || shapes[len(shapes)-1] != shape {
			shapes = append(shapes, shape)
		}
	}
	if want := []string{"full", "bordered"}; !slices.Equal(shapes, want) {
		t.Errorf("frames went %v, want %v", shapes, want)
	}
	if text := logged.String(); strings.Contains(text, "OpenGL failed") != (os.Getenv("CAST_CAPTURE") == "") {
		t.Errorf("wrong way used:\n%s", text)
	}
}

func TestConvertAV1WithoutGPU(t *testing.T) {
	inE2EChild(t, func(t *testing.T) {
		needElements(t, "videotestsrc", "matroskamux", "h264parse", "mp4mux")
		encoder := "av1enc cpu-used=8"
		if !hasElement("av1enc") {
			encoder = "svtav1enc preset=12"
		}
		name, _, _ := strings.Cut(encoder, " ")
		needElements(t, name)
		if !hasElement("av1dec") && !hasElement("dav1ddec") && !hasElement("avdec_av1") {
			t.Skip("needs an AV1 decoder")
		}
		if err := loadDiscoverer(); err != nil {
			t.Skip(err)
		}
		if !cpuEncoder() {
			t.Skip("needs a CPU encoder")
		}
		captureLog(t)
		clip := filepath.Join(t.TempDir(), "clip.mkv")
		err := runGst(context.Background(), "videotestsrc num-buffers=10 ! video/x-raw,format=I420,width=320,height=240,framerate=30/1 ! "+
			encoder+" ! matroskamux ! filesink name=sink", map[string]map[string]string{"sink": {"location": clip}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		v, err := probeVideo(clip)
		if err != nil {
			t.Fatal(err)
		}
		if want := (videoInfo{width: 320, height: 240, codec: "video/x-av1"}); v != want || !v.needsConvert() {
			t.Fatalf("the clip probes as %+v", v)
		}
		out, err := convertVideo(context.Background(), clip, v, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := probeVideo(out)
		if err != nil {
			t.Fatal(err)
		}
		if want := (videoInfo{width: 320, height: 240, codec: "video/x-h264"}); got != want {
			t.Errorf("output %+v, want %+v", got, want)
		}
	})
}
