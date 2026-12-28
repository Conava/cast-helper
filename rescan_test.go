package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/ebitengine/purego"
)

// inChild runs scenario in a child process with its own plugin and driver
// directories, because GStreamer reads its paths once, when it starts.
func inChild(t *testing.T, scenario func(t *testing.T, dir string)) {
	if dir := os.Getenv("CAST_RESCAN_DIR"); dir != "" {
		scenario(t, dir)
		return
	}
	driver, _ := filepath.Glob("/usr/lib*/dri/radeonsi_drv_video.so")
	plugins, _ := filepath.Glob("/usr/lib*/gstreamer-1.0/*.so")
	if len(driver) == 0 || len(plugins) == 0 || !vaEncoder() {
		t.Skip("needs GStreamer and an AMD GPU with a VA-API encoder")
	}
	dir := t.TempDir()
	for _, sub := range []string{"dri", "plugins", "run"} {
		os.Mkdir(filepath.Join(dir, sub), 0o700)
	}
	for _, p := range plugins {
		if filepath.Base(p) != "libgstva.so" {
			os.Symlink(p, filepath.Join(dir, "plugins", filepath.Base(p)))
		}
	}
	runChild(t, "CAST_RESCAN_DIR="+dir, "XDG_RUNTIME_DIR="+dir+"/run", "XDG_CACHE_HOME="+dir+"/cache",
		"GST_REGISTRY="+dir+"/reg", "GST_PLUGIN_SYSTEM_PATH="+dir+"/plugins", "LIBVA_DRIVERS_PATH="+dir+"/dri")
}

// inGLChild runs scenario in a child process. The video encoder of an AMD GPU
// once faulted in a process that used both OpenGL and VA-API encoding. The
// cause is unknown.
func inGLChild(t *testing.T, scenario func(t *testing.T)) {
	if os.Getenv("CAST_GL_CHILD") != "" {
		scenario(t)
		return
	}
	runChild(t, "CAST_GL_CHILD=1")
}

// runChild runs the test again in a child process with env.
func runChild(t *testing.T, env ...string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout=2m")
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	switch text := string(out); {
	case err != nil || strings.Contains(text, "CRITICAL"):
		t.Errorf("%v\n%s", err, text)
	case strings.Contains(text, "\n--- SKIP: "):
		t.Skip(text)
	default:
		t.Log(text) // names the subtests that were skipped
	}
}

func systemFile(pattern string) string {
	m, _ := filepath.Glob(pattern)
	return m[0]
}

// nvcodec offers nothing here without NVIDIA's driver, which it only looks for
// when it is probed. So it has to be probed again, but only while neither
// VA-API nor NVENC has an encoder, because that may wake or crash the driver.
// The registry gets a new plugin object with every probe.
func TestRescanProbesNVENC(t *testing.T) {
	if m, _ := filepath.Glob("/usr/lib*/gstreamer-1.0/libgstnvcodec.so"); len(m) == 0 {
		t.Skip("needs the nvcodec plugin")
	}
	inChild(t, func(t *testing.T, dir string) {
		if err := loadGst(); err != nil {
			t.Fatal(err)
		}
		find := func() uintptr {
			p := gstRegistryFindPlugin(gstRegistryGet(), "nvcodec")
			if p == 0 {
				t.Fatal("no nvcodec in the registry")
			}
			return p // keeps the reference, so that no later object has this address
		}
		step := func(name string, va, nvenc, probed bool) {
			t.Helper()
			set(t, &vaEncoder, func() bool { return va })
			fakeNVENC(t, nvenc)
			before := find()
			rescanRegistry()
			if got := find() != before; got != probed {
				t.Errorf("%s: probed again: %v, want %v", name, got, probed)
			}
		}
		step("a VA-API encoder", true, false, false)
		step("an NVENC encoder", false, true, false)
		version := gstVersion
		gstVersion = func(major, minor, _, _ *uint32) { *major, *minor = 1, 22 }
		step("no encoder on GStreamer 1.22, where NVENC is never used", false, false, false)
		gstVersion = version
		step("no encoder", false, false, true)
		release := useGst()
		step("no encoder during a pipeline", false, false, false)
		release()

		var load func(plugin uintptr) uintptr
		lib, err := purego.Dlopen("libgstreamer-1.0.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			t.Fatal(err)
		}
		purego.RegisterLibFunc(&load, lib, "gst_plugin_load")
		if load(find()) == 0 {
			t.Fatal("nvcodec doesn't load")
		}
		step("no encoder, but the plugin is loaded", false, false, false)
	})
}

func rescanStep(t *testing.T, name string, installed, encoder bool) {
	t.Helper()
	rescanRegistry()
	if got, gotEnc := vaInstalled(), vaEncoder(); got != installed || gotEnc != encoder {
		t.Errorf("%s: installed %v, encoder %v; want %v, %v", name, got, gotEnc, installed, encoder)
	}
}

func TestRescanSeesChanges(t *testing.T) { inChild(t, rescanScenario) }

// A plugin that fails while GStreamer probes it stays blacklisted in the
// registry until it is removed. A file that is no library fails the same way.
func TestRescanRecoversBlacklistedVA(t *testing.T) {
	inChild(t, func(t *testing.T, dir string) {
		plugin := filepath.Join(dir, "plugins", "libgstva.so")
		os.Symlink(systemFile("/usr/lib*/dri/radeonsi_drv_video.so"), filepath.Join(dir, "dri", "radeonsi_drv_video.so"))
		os.WriteFile(plugin, []byte("broken"), 0o600)
		rescanStep(t, "broken plugin", true, false)
		os.Remove(plugin)
		os.Symlink(systemFile("/usr/lib*/gstreamer-1.0/libgstva.so"), plugin)
		rescanStep(t, "healthy again", true, true)
	})
}

func rescanScenario(t *testing.T, dir string) {
	link := filepath.Join(dir, "dri", "radeonsi_drv_video.so")
	plugin := filepath.Join(dir, "plugins", "libgstva.so")
	rescanStep(t, "no plugin, no driver", false, false)
	os.Symlink(systemFile("/usr/lib*/gstreamer-1.0/libgstva.so"), plugin)
	rescanStep(t, "plugin added", true, false)
	release := useGst()
	os.Symlink(systemFile("/usr/lib*/dri/radeonsi_drv_video.so"), link)
	rescanStep(t, "driver added during a pipeline", true, false)
	release()
	rescanStep(t, "driver added", true, true)
	// Probing again would find nothing now, so this shows there is no probe.
	os.Remove(link)
	rescanStep(t, "a working encoder is left alone", true, true)
	os.Symlink(systemFile("/usr/lib*/dri/radeonsi_drv_video.so"), link)

	p, err := startGstPipeline("videotestsrc ! video/x-raw,width=640,height=480 ! vapostproc ! vah264enc name=enc ! appsink name=out sync=false")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	for range 4 {
		go func() {
			rescanRegistry()
			vaEncoder()
			done <- struct{}{}
		}()
	}
	for range 4 {
		<-done
	}
	if _, err := p.Pull(); err != nil {
		t.Error(err)
	}
	p.Stop()
	// The plugin is loaded now and must stay, even with no encoder to be seen.
	encoder := vaEncoder
	vaEncoder = func() bool { return false }
	rescanRegistry()
	vaEncoder = encoder
	p, err = startGstPipeline("videotestsrc num-buffers=5 ! vapostproc ! fakesink name=enc videotestsrc num-buffers=1 ! appsink name=out")
	if err != nil {
		t.Fatal(err)
	}
	p.Stop()
}

// The demuxers that open addresses stay out of use after a rescan. All apps of
// the user share the registry file, and must go on finding them.
func TestRescanKeepsPlaylistsFromOpening(t *testing.T) {
	rank := func() uint32 {
		f := gstElementFactoryFind("hlsdemux")
		if f == 0 {
			t.Fatal("no hlsdemux in the registry")
		}
		defer gstObjectUnref(f)
		return gstFeatureGetRank(f)
	}
	dir := os.Getenv("CAST_RANKS_DIR")
	switch os.Getenv("CAST_RANKS") {
	case "":
		if m, _ := filepath.Glob("/usr/lib*/gstreamer-1.0/libgsthls.so"); len(m) == 0 {
			t.Skip("needs the hls plugin")
		}
		dir = t.TempDir()
		os.Mkdir(filepath.Join(dir, "plugins"), 0o700)
		for _, p := range []string{"libgsthls.so", "libgstcoreelements.so"} {
			os.Symlink(systemFile("/usr/lib*/gstreamer-1.0/"+p), filepath.Join(dir, "plugins", p))
		}
		for _, who := range []string{"helper", "another app"} {
			runChild(t, "CAST_RANKS="+who, "CAST_RANKS_DIR="+dir, "XDG_CACHE_HOME="+dir+"/cache", "GST_REGISTRY="+dir+"/reg", "GST_PLUGIN_SYSTEM_PATH="+dir+"/plugins")
		}
	case "helper":
		if err := loadGst(); err != nil {
			t.Fatal(err)
		}
		if r := rank(); r != 0 {
			t.Errorf("hlsdemux has rank %d", r)
		}
		os.Symlink(systemFile("/usr/lib*/gstreamer-1.0/libgstwavparse.so"), filepath.Join(dir, "plugins", "libgstwavparse.so"))
		rescanRegistry()
		if !hasElement("wavparse") {
			t.Fatal("the rescan found nothing new")
		}
		if r := rank(); r != 0 {
			t.Errorf("hlsdemux has rank %d after a rescan", r)
		}
		// Other plugins bring such demuxers too, like the one for editing projects.
		letOpen()
		class := gstFactoryMetadata
		gstFactoryMetadata = func(uintptr, string) *byte { return unsafe.StringData("Codec/Demuxer/Editing\x00") }
		keepClosed()
		gstFactoryMetadata = class
		if f := gstElementFactoryFind("wavparse"); gstFeatureGetRank(f) != 0 {
			t.Error("a demuxer of the class of editing projects stays in use")
		}
	default:
		if err := loadGst(); err != nil {
			t.Fatal(err)
		}
		letOpen()
		if r := rank(); r == 0 {
			t.Error("the registry file says that hlsdemux isn't to be used")
		}
	}
}
