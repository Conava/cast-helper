package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEncoderReason(t *testing.T) {
	noModule, noLibrary := errors.New("no module"), errors.New("no library")
	for _, c := range []struct {
		name          string
		vendors       []string
		iHD, hinted   bool
		driver        error // what NVIDIA's driver lacks
		failed        error // of the NVENC test
		want          string
		cause         string
		driverChecked bool
	}{
		{name: "nouveau", vendors: []string{"nvidia"}, driver: noModule, want: "nvidiaDriver", cause: "no module", driverChecked: true},
		{name: "a library missing", vendors: []string{"nvidia"}, driver: noLibrary, want: "nvidiaDriver", cause: "no library", driverChecked: true},
		{name: "two NVIDIA cards", vendors: []string{"nvidia", "nvidia"}, driver: noLibrary, want: "nvidiaDriver", cause: "no library", driverChecked: true},
		{name: "a GPU without NVENC", vendors: []string{"nvidia"}, want: "nvidiaEncoder", cause: "GStreamer's nvcodec plugin offers no encoder", driverChecked: true},
		{name: "a failed test", vendors: []string{"nvidia"}, failed: errors.New("no device"), want: "nvidiaEncoder", cause: "no device", driverChecked: true},
		{name: "Intel without its driver", vendors: []string{"intel"}, want: "intelDriver"},
		{name: "a hybrid laptop reports what is easiest to fix", vendors: []string{"nvidia", "intel"}, driver: noLibrary, want: "intelDriver"},
		{name: "hybrid with the Intel driver there", vendors: []string{"intel", "nvidia"}, iHD: true, driver: noLibrary, want: "nvidiaDriver", cause: "no library", driverChecked: true},
		{name: "hybrid with a hint for the other GPU", vendors: []string{"amd", "nvidia"}, hinted: true, driver: noLibrary, want: "noEncoder"},
		{name: "Intel with its driver still failing", vendors: []string{"intel"}, iHD: true, want: "noEncoder"},
		{name: "AMD", vendors: []string{"amd"}, want: "noEncoder"},
		{name: "no GPU found", want: "noEncoder"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeVA(t, true, false, "")
			checked := false
			set(t, &intelDriverInstalled, func() bool { return c.iHD })
			set(t, &nvidiaDriverProblem, func() error { checked = true; return c.driver })
			if c.failed != nil {
				fakeNVENC(t, true)
				encoderTests["nvh265enc"], encoderTests["nvh264enc"] = c.failed, c.failed
			}
			got := encoderGap(c.vendors, c.hinted)
			cause := ""
			if got.cause != nil {
				cause = got.cause.Error()
			}
			if got.Reason != c.want || cause != c.cause || checked != c.driverChecked {
				t.Errorf("got %s (%s), driver checked %v", got.Reason, cause, checked)
			}
		})
	}
}

func TestNVENCWorksUntilATestFails(t *testing.T) {
	fakeVA(t, true, false, "nvidia")
	broken := errors.New("no device")
	for _, c := range []struct {
		name       string
		registered bool
		results    map[string]error
		want       bool
	}{
		{"not registered", false, nil, false},
		{"not tested", true, nil, true},
		{"tested", true, map[string]error{"nvh265enc": nil, "nvh264enc": nil}, true},
		{"HEVC fails, H.264 not tested", true, map[string]error{"nvh265enc": broken}, false},
		{"H.264 fails, HEVC not tested", true, map[string]error{"nvh264enc": broken}, false},
		{"HEVC fails, H.264 works", true, map[string]error{"nvh265enc": broken, "nvh264enc": nil}, true},
		{"both fail", true, map[string]error{"nvh265enc": broken, "nvh264enc": broken}, false},
	} {
		fakeNVENC(t, c.registered)
		maps.Copy(encoderTests, c.results)
		want := "encoder <nil>"
		if c.want {
			want = "encoder nvenc"
		}
		if got := encoderReport(t, "arch"); !strings.HasPrefix(got, want+"\n") {
			t.Errorf("%s: got %s", c.name, got)
		}
	}
}

func TestCheckNVIDIADriver(t *testing.T) {
	loaded := filepath.Join(t.TempDir(), "version")
	os.WriteFile(loaded, nil, 0o600)
	for _, c := range []struct{ version, lacks, want string }{
		{loaded, "", "<nil>"},
		{loaded + ".gone", "", "NVIDIA's kernel module is not loaded"},
		{loaded, "libcuda.so.1", "no libcuda.so.1"},
		{loaded, "libnvidia-encode.so.1", "no libnvidia-encode.so.1"},
	} {
		err := checkNVIDIADriver(c.version, func(lib string) error {
			if lib == c.lacks {
				return errors.New("no " + lib)
			}
			return nil
		})
		if fmt.Sprint(err) != c.want {
			t.Errorf("%s, lacks %q: %v", c.version, c.lacks, err)
		}
	}
}

func TestGPUVendors(t *testing.T) {
	dir := t.TempDir()
	for node, id := range map[string]string{"renderD128": "0x10de", "renderD129": "0x8086", "renderD130": "0x1002", "renderD131": "0x1234", "card0": "0x8086"} {
		os.MkdirAll(filepath.Join(dir, node, "device"), 0o700)
		os.WriteFile(filepath.Join(dir, node, "device", "vendor"), []byte(id+"\n"), 0o600)
	}
	if got, want := gpuVendors(dir), []string{"nvidia", "intel", "amd"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	set(t, &fakeGPU, "intel,nvidia")
	if got, want := gpuVendors(dir), []string{"intel", "nvidia"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fake: got %v, want %v", got, want)
	}
}

func TestIntelDriverInstalled(t *testing.T) {
	empty, full := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(full, "iHD_drv_video.so"), nil, 0o600)
	t.Setenv("LIBVA_DRIVERS_PATH", empty)
	if intelDriverInstalled() {
		t.Error("found in an empty driver path")
	}
	t.Setenv("LIBVA_DRIVERS_PATH", empty+":"+full)
	if !intelDriverInstalled() {
		t.Error("not found in the second directory")
	}
}

func TestIntelDriverDirs(t *testing.T) {
	t.Setenv("LIBVA_DRIVERS_PATH", "")
	for _, dir := range []string{"/usr/lib64/dri", "/usr/lib64/dri-nonfree", "/usr/lib64/dri-freeworld"} {
		if !slices.Contains(intelDriverDirs(), dir) {
			t.Errorf("%s is not searched", dir)
		}
	}
}

func set[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// fakeVA stands in for this machine's GStreamer and GPUs. There is no NVENC, no
// CPU encoder and no driver from Intel or NVIDIA.
func fakeVA(t *testing.T, installed, encoder bool, gpus string) {
	set(t, &vaInstalled, func() bool { return installed })
	set(t, &nvInstalled, func() bool { return installed })
	set(t, &vaEncoder, func() bool { return encoder })
	fakeNVENC(t, false)
	set(t, &cpuEncoder, func() bool { return false })
	set(t, &testEncode, func(context.Context, string, time.Duration) error { return nil })
	set(t, &fakeGPU, "")
	set(t, &intelDriverInstalled, func() bool { return false })
	set(t, &nvidiaDriverProblem, func() error { return errors.New("no driver") })
	dir := t.TempDir()
	for i, gpu := range strings.Split(gpus, ",") {
		if id := map[string]string{"intel": "0x8086", "nvidia": "0x10de", "amd": "0x1002", "unknown": "0x1af4"}[gpu]; id != "" {
			device := filepath.Join(dir, fmt.Sprintf("renderD%d", 128+i), "device")
			os.MkdirAll(device, 0o700)
			os.WriteFile(filepath.Join(device, "vendor"), []byte(id+"\n"), 0o600)
		}
	}
	set(t, &drmClass, dir)
	set(t, &pciDevices, t.TempDir())
}

// fakeNVENC registers NVENC encoders that weren't tested yet, or none.
func fakeNVENC(t *testing.T, registered bool) {
	set(t, &encoderTests, map[string]error{})
	set(t, &nvEncoders, func() []videoEncoder {
		if registered {
			return []videoEncoder{{kind: kindNVENC, codec: "hevc", element: "nvh265enc"}, {kind: kindNVENC, codec: "h264", element: "nvh264enc"}}
		}
		return nil
	})
}

// missingEncoders leaves out the other packages, which can be missing here.
func missingEncoders(feature string) (ids []string) {
	for _, d := range missingFor(distroFamily(), feature) {
		if d.ID == gpuPackage || d.ID == cpuPackage {
			ids = append(ids, d.ID)
		}
	}
	return ids
}

func vaDep(t *testing.T, distro string) (map[string]any, []string) {
	report := reportFor(distro)
	for _, d := range report["deps"].([]map[string]any) {
		if d["id"] == "gst-plugin-va" {
			return d, report["missing"].([]string)
		}
	}
	t.Fatal("no gst-plugin-va in the report")
	return nil, nil
}

func TestCheckReportsWhyThereIsNoEncoder(t *testing.T) {
	for _, c := range []struct {
		name, distro, gpus string
		installed          bool
		want               map[string]any // the fields beyond id, package, required, features
		missing            string
	}{
		{"package missing", "arch", "intel", false, map[string]any{"present": false}, "gst-plugin-va"},
		{"Intel driver missing", "arch", "intel", true,
			map[string]any{"present": false, "installed": true, "reason": "intelDriver", "driver": "intel-media-driver"}, "gst-plugin-va"},
		{"Debian driver name, hybrid", "debian", "intel,nvidia", true,
			map[string]any{"present": false, "installed": true, "reason": "intelDriver", "driver": "intel-media-va-driver"}, "gst-plugin-va"},
		{"Fedora's own driver can't encode, so only the hint", "fedora", "intel", true,
			map[string]any{"present": false, "installed": true, "reason": "intelDriver", "hint": "rpmfusionVA"}, "gst-plugins-ugly"},
		{"NVIDIA gets no Mesa hint", "fedora", "nvidia", true,
			map[string]any{"present": false, "installed": true, "reason": "nvidiaDriver"}, "gst-plugins-ugly"},
		{"openSUSE AMD", "opensuse", "amd", true,
			map[string]any{"present": false, "installed": true, "reason": "noEncoder", "hint": "packmanVA"}, "gst-plugins-ugly"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeVA(t, c.installed, false, c.gpus)
			d, missing := vaDep(t, c.distro)
			for _, k := range []string{"id", "package", "required", "features"} {
				delete(d, k)
			}
			if !reflect.DeepEqual(d, c.want) {
				t.Errorf("got %v, want %v", d, c.want)
			}
			if !slices.Contains(missing, c.missing) {
				t.Errorf("%s is not in missing: %v", c.missing, missing)
			}
		})
	}
}

// encoderReport is what check says about the encoders of this machine.
func encoderReport(t *testing.T, distro string) string {
	report := reportFor(distro)
	parts := []string{fmt.Sprintf("encoder %v", report["encoder"])}
	encoders := []string{"gst-plugin-va", "gst-plugins-ugly", "gst-plugins-base-gl"}
	for _, d := range report["deps"].([]map[string]any) {
		if id := d["id"].(string); slices.Contains(encoders, id) {
			part := fmt.Sprintf("%s present=%v required=%v", id, d["present"], d["required"])
			for _, k := range []string{"installed", "reason", "driver", "hint"} {
				if d[k] != nil {
					part += fmt.Sprintf(" %s=%v", k, d[k])
				}
			}
			parts = append(parts, part)
		}
	}
	for _, id := range report["missing"].([]string) {
		if slices.Contains(encoders, id) {
			parts = append(parts, "missing "+id)
		}
	}
	return strings.Join(parts, "\n")
}

// A GPU has no render node while its driver isn't loaded.
func TestCheckFindsAGPUWithoutADriver(t *testing.T) {
	const cpuThere = "\ngst-plugins-ugly present=true required=true"
	const none = "encoder cpu\ngst-plugin-va present=true required=false installed=true reason=noEncoder" + cpuThere
	const nvidia = "encoder cpu\ngst-plugin-va present=true required=false installed=true reason=nvidiaDriver" + cpuThere
	type pci struct{ class, vendor string }
	for _, c := range []struct {
		name, gpus string // gpus with a render node
		devices    []pci
		want       string
	}{
		{"NVIDIA", "", []pci{{"0x030000", "0x10de"}}, nvidia},
		{"NVIDIA without a display output", "", []pci{{"0x030200", "0x10de"}}, nvidia},
		{"NVIDIA beside a virtual display", "", []pci{{"0x030000", "0x1234"}, {"0x030200", "0x10de"}}, nvidia},
		{"sound of an NVIDIA card", "", []pci{{"0x040300", "0x10de"}}, none},
		{"virtio", "", []pci{{"0x038000", "0x1af4"}}, none},
		{"QXL", "", []pci{{"0x030000", "0x1b36"}}, none},
		{"VMware", "", []pci{{"0x030000", "0x15ad"}}, none},
		{"Bochs", "", []pci{{"0x030000", "0x1234"}}, none},
		{"a render node decides", "amd", []pci{{"0x030000", "0x10de"}}, none},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeVA(t, true, false, c.gpus)
			set(t, &cpuEncoder, func() bool { return true })
			fakeGL(t, true)
			for i, d := range c.devices {
				dir := filepath.Join(pciDevices, fmt.Sprintf("0000:0%d:00.0", i))
				os.MkdirAll(dir, 0o700)
				os.WriteFile(filepath.Join(dir, "class"), []byte(d.class+"\n"), 0o600)
				os.WriteFile(filepath.Join(dir, "vendor"), []byte(d.vendor+"\n"), 0o600)
			}
			if got := encoderReport(t, "arch"); got != c.want {
				t.Errorf("got\n%s\nwant\n%s", got, c.want)
			}
		})
	}
}

func fakeGL(t *testing.T, installed bool) {
	set(t, &dependencies, slices.Clone(dependencies))
	i := slices.IndexFunc(dependencies, func(d dependency) bool { return d.ID == glPackage })
	dependencies[i].present = func() bool { return installed }
}

func TestCheckReportsWhatEncodes(t *testing.T) {
	const cpuThere = "\ngst-plugins-ugly present=true required=true"
	const cpuMissing = "\ngst-plugins-ugly present=false required=true\nmissing gst-plugins-ugly"
	for _, c := range []struct {
		name, distro, gpus              string
		installed, va, nvenc, cpu, noGL bool
		want                            string
	}{
		{name: "VA-API", gpus: "amd", installed: true, va: true, nvenc: true, cpu: true, noGL: true,
			want: "encoder vaapi\ngst-plugin-va present=true required=true"},
		{name: "VA-API keeps its hint", distro: "fedora", gpus: "amd", installed: true, va: true,
			want: "encoder vaapi\ngst-plugin-va present=true required=true hint=rpmfusionVA"},
		{name: "NVENC", distro: "fedora", gpus: "intel,nvidia", installed: true, nvenc: true, cpu: true,
			want: "encoder nvenc\ngst-plugin-va present=true required=true"},
		{name: "NVENC without OpenGL", gpus: "nvidia", installed: true, nvenc: true, noGL: true,
			want: "encoder nvenc\ngst-plugin-va present=true required=true\ngst-plugins-base-gl present=false required=false"},
		{name: "CPU, the Intel driver would help", gpus: "intel", installed: true, cpu: true,
			want: "encoder cpu\ngst-plugin-va present=false required=false installed=true reason=intelDriver driver=intel-media-driver" + cpuThere},
		{name: "CPU, gst-plugin-va would help", gpus: "amd", cpu: true,
			want: "encoder cpu\ngst-plugin-va present=false required=false" + cpuThere},
		{name: "CPU, no package helps AMD", distro: "opensuse", gpus: "amd", installed: true, cpu: true,
			want: "encoder cpu\ngst-plugin-va present=true required=false installed=true reason=noEncoder hint=packmanVA" + cpuThere},
		{name: "CPU, Fedora has no driver that encodes", distro: "fedora", gpus: "intel", installed: true, cpu: true,
			want: "encoder cpu\ngst-plugin-va present=true required=false installed=true reason=intelDriver hint=rpmfusionVA" + cpuThere},
		{name: "CPU without OpenGL", gpus: "amd", installed: true, cpu: true, noGL: true,
			want: "encoder cpu\ngst-plugin-va present=true required=false installed=true reason=noEncoder" + cpuThere + "\ngst-plugins-base-gl present=false required=false"},
		{name: "CPU, NVIDIA's driver is missing", distro: "fedora", gpus: "nvidia", installed: true, cpu: true,
			want: "encoder cpu\ngst-plugin-va present=true required=false installed=true reason=nvidiaDriver" + cpuThere},
		{name: "nothing, NVIDIA's driver is missing", distro: "debian", gpus: "nvidia", installed: true, noGL: true,
			want: "encoder <nil>\ngst-plugin-va present=false required=false installed=true reason=nvidiaDriver\n" +
				"gst-plugins-ugly present=false required=true\ngst-plugins-base-gl present=false required=false\nmissing gst-plugins-ugly"},
		{name: "CPU without a GPU", distro: "fedora", cpu: true,
			want: "encoder cpu\ngst-plugin-va present=true required=false installed=true reason=noEncoder" + cpuThere},
		{name: "nothing without a GPU", distro: "opensuse",
			want: "encoder <nil>\ngst-plugin-va present=false required=false installed=true reason=noEncoder" + cpuMissing},
		{name: "nothing, unknown GPU", gpus: "unknown",
			want: "encoder <nil>\ngst-plugin-va present=false required=true\nmissing gst-plugin-va"},
		{name: "nothing, the Intel driver would help", gpus: "intel", installed: true, noGL: true,
			want: "encoder <nil>\ngst-plugin-va present=false required=true installed=true reason=intelDriver driver=intel-media-driver\nmissing gst-plugin-va"},
		{name: "nothing, gst-plugin-va would help", gpus: "amd", noGL: true,
			want: "encoder <nil>\ngst-plugin-va present=false required=true\nmissing gst-plugin-va"},
		{name: "nothing, no package helps AMD", gpus: "amd", installed: true,
			want: "encoder <nil>\ngst-plugin-va present=false required=false installed=true reason=noEncoder" + cpuMissing},
		{name: "nothing, Fedora has no driver that encodes", distro: "fedora", gpus: "intel", installed: true,
			want: "encoder <nil>\ngst-plugin-va present=false required=false installed=true reason=intelDriver hint=rpmfusionVA" + cpuMissing},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeVA(t, c.installed, c.va, c.gpus)
			fakeNVENC(t, c.nvenc)
			set(t, &cpuEncoder, func() bool { return c.cpu })
			fakeGL(t, !c.noGL)
			if got := encoderReport(t, cmp.Or(c.distro, "arch")); got != c.want {
				t.Errorf("got\n%s\nwant\n%s", got, c.want)
			}
		})
	}
}

func TestVAHintOnlyWhereItHelps(t *testing.T) {
	for _, c := range []struct {
		gpus            string
		opensuse, other any // fedora's hint
	}{
		{"amd", "packmanVA", "rpmfusionVA"},
		{"intel", nil, "rpmfusionVA"},
		{"intel,amd", "packmanVA", "rpmfusionVA"},
		{"nvidia", nil, "rpmfusionVA"},
		{"unknown", "packmanVA", "rpmfusionVA"},
		{"", nil, nil},
	} {
		for _, installed := range []bool{true, false} {
			fakeVA(t, installed, false, c.gpus)
			fedora := c.other
			if installed && c.gpus == "nvidia" {
				fedora = nil
			}
			for distro, want := range map[string]any{"opensuse": c.opensuse, "fedora": fedora} {
				if d, _ := vaDep(t, distro); d["hint"] != want {
					t.Errorf("%s, gpus %q, installed %v: hint %v, want %v", distro, c.gpus, installed, d["hint"], want)
				}
			}
		}
	}
}

func TestCheckWithAnEncoder(t *testing.T) {
	fakeVA(t, true, true, "")
	d, missing := vaDep(t, "arch")
	if d["present"] != true || d["installed"] != nil || d["reason"] != nil || slices.Contains(missing, "gst-plugin-va") {
		t.Errorf("%v, missing %v", d, missing)
	}
}

func TestFakeGPUHidesTheEncoder(t *testing.T) {
	fakeVA(t, true, true, "amd")
	fakeNVENC(t, true)
	set(t, &fakeGPU, "nvidia")
	if d, _ := vaDep(t, "arch"); d["present"] != false || d["reason"] != "nvidiaDriver" {
		t.Errorf("%v", d)
	}
}

func TestFakeMissingMeansNotInstalled(t *testing.T) {
	fakeVA(t, true, true, "")
	set(t, &fakeMissing, "gst-plugin-va")
	if d, _ := vaDep(t, "arch"); d["present"] != false || d["installed"] != nil || d["reason"] != nil {
		t.Errorf("%v", d)
	}
}

func TestMissingDependencyErrorSaysWhy(t *testing.T) {
	distro := distroFamily()
	if slices.Contains(intelDriver.NoPackage, distro) {
		t.Skip("no package with Intel's driver here")
	}
	fakeVA(t, true, false, "intel")
	err := need("convert")
	var m *missingError
	if !errors.As(err, &m) {
		t.Fatalf("%v", err)
	}
	want := []map[string]any{{"id": "gst-plugin-va", "installed": true, "reason": "intelDriver", "driver": intelDriver.packageOn(distro)}}
	if got := errorEvent("missingDependency", err)["deps"]; !reflect.DeepEqual(got, want) {
		t.Errorf("error event: %v", got)
	}
	s := &mediaSession{items: []*queueItem{{status: "failed", code: "missingDependency", err: err}}}
	if got := s.status()["queue"].([]map[string]any)[0]["deps"]; !reflect.DeepEqual(got, want) {
		t.Errorf("queue item: %v", got)
	}
}

func TestMissingDependencyNamesThePackageThatHelps(t *testing.T) {
	for _, c := range []struct {
		gpu       string
		installed bool
		want      []string
	}{
		{"nvidia", true, []string{"gst-plugins-ugly"}},
		{"amd", true, []string{"gst-plugins-ugly"}},
		{"amd", false, []string{"gst-plugin-va"}},
	} {
		fakeVA(t, c.installed, false, c.gpu)
		for _, feature := range []string{"mirroring", "convert"} {
			if got := missingEncoders(feature); !reflect.DeepEqual(got, c.want) {
				t.Errorf("%s, %s with gst-plugin-va %v: %v, want %v", feature, c.gpu, c.installed, got, c.want)
			}
		}
	}
}

// Without a CPU encoder the next cast has to get past need to test NVENC again.
func TestNVENCRecoversAfterAFailure(t *testing.T) {
	for _, feature := range []string{"mirroring", "convert"} {
		fakeVA(t, true, false, "nvidia")
		fakeNVENC(t, true)
		set(t, &nvidiaDriverProblem, func() error { return nil })
		set(t, &rescan, func() {})
		set(t, &pickEncoders, func(string) []videoEncoder { return nvEncoders() })
		runs, broken := 0, errors.New("out of memory")
		set(t, &testEncode, func(context.Context, string, time.Duration) error { runs++; return broken })
		encoders := func() []string { // that need reports as missing
			var m *missingError
			errors.As(need(feature), &m)
			if m == nil {
				return nil
			}
			return slices.DeleteFunc(m.missing, func(id string) bool { return id != gpuPackage && id != cpuPackage })
		}
		s := &session{opts: castOptions{Codec: "auto"}}

		if _, err := s.videoCodecs(t.Context()); err == nil || !strings.Contains(err.Error(), "out of memory") {
			t.Errorf("%s: the failed start says %v", feature, err)
		}
		if got := encoderReport(t, "arch"); !strings.Contains(got, "reason=nvidiaEncoder") {
			t.Errorf("%s: check after the failure: %s", feature, got)
		}
		before := runs
		if missing := encoders(); len(missing) > 0 || runs != before {
			t.Errorf("%s: missing %v after a failed test, %d tests in need", feature, missing, runs-before)
		}
		broken = nil
		if codecs, err := s.videoCodecs(t.Context()); err != nil || len(codecs) != 2 {
			t.Errorf("%s: after the recovery: %v, %v", feature, codecs, err)
		}
	}
}

// Only a missing encoder makes the next cast or conversion test NVENC again.
func TestOtherMissingPackagesKeepTheNVENCResult(t *testing.T) {
	fakeVA(t, true, false, "nvidia")
	fakeNVENC(t, true)
	set(t, &nvidiaDriverProblem, func() error { return nil })
	set(t, &cpuEncoder, func() bool { return true })
	set(t, &rescan, func() {})
	set(t, &fakeMissing, "gst-libav")
	encoderTests["nvh265enc"], encoderTests["nvh264enc"] = errors.New("no device"), errors.New("no device")
	var m *missingError
	if err := need("convert"); !errors.As(err, &m) || !slices.Contains(m.missing, "gst-libav") {
		t.Fatalf("got %v", err)
	}
	if got := encoderReport(t, "arch"); !strings.HasPrefix(got, "encoder cpu\n") {
		t.Errorf("check no longer says cpu: %s", got)
	}
}

// Stands in for a driver installed while the helper runs.
func fakeInstallDuringRun(t *testing.T) {
	fakeVA(t, true, false, "")
	encoder := false
	set(t, &vaEncoder, func() bool { return encoder })
	set(t, &rescan, func() { encoder = true })
}

func TestNeedRescansBeforeFailing(t *testing.T) {
	fakeInstallDuringRun(t)
	// Other packages of the feature can be missing on this machine.
	var m *missingError
	if err := need("convert"); errors.As(err, &m) && (slices.Contains(m.missing, gpuPackage) || slices.Contains(m.missing, cpuPackage)) {
		t.Error(err)
	}
}

func TestCheckCommandRescans(t *testing.T) {
	fakeInstallDuringRun(t)
	var out bytes.Buffer
	newHelper().handle(command{Cmd: "check"}, newClient(&out, nil))
	var report struct {
		Encoder string
		Deps    []map[string]any
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(report.Deps, func(d map[string]any) bool { return d["id"] == "gst-plugin-va" })
	if i < 0 || report.Deps[i]["present"] != true || report.Encoder != "vaapi" {
		t.Errorf("%s", out.Bytes())
	}
}

// installEncoders is what install-missing does about the encoders.
func installEncoders(distro string, all bool) (steps [][]string, notes []string) {
	install, notes := findMissing(distro, all)
	install = slices.DeleteFunc(install, func(d dependency) bool {
		return !slices.Contains([]string{gpuPackage, cpuPackage, intelDriver.ID}, d.ID)
	})
	steps, _ = installSteps(distro, "", install)
	return steps, notes
}

func TestInstallEncoders(t *testing.T) {
	apt := func(name string) [][]string { return [][]string{{"sudo", "apt", "install", name}} }
	for _, c := range []struct {
		name, gpus                     string
		installed, va, nvenc, cpu, min bool // min installs only what is required
		want                           [][]string
		note                           string
	}{
		{name: "not installed yet", gpus: "intel", want: apt("gstreamer1.0-plugins-bad")},
		{name: "Intel gets its driver", gpus: "intel", installed: true, want: apt("intel-media-va-driver")},
		{name: "Intel gets its driver although the CPU works", gpus: "intel", installed: true, cpu: true, want: apt("intel-media-va-driver")},
		{name: "Intel's driver isn't required then", gpus: "intel", installed: true, cpu: true, min: true},
		{name: "NVIDIA gets the CPU encoder", gpus: "nvidia", installed: true, want: apt("gstreamer1.0-plugins-ugly"), note: "NVIDIA's driver with NVENC"},
		{name: "NVIDIA with the CPU encoder", gpus: "nvidia", installed: true, cpu: true, note: "NVIDIA's driver with NVENC"},
		{name: "AMD gets the CPU encoder", gpus: "amd", installed: true, want: apt("gstreamer1.0-plugins-ugly"), note: "no VA-API driver"},
		{name: "VA-API needs nothing", gpus: "amd", installed: true, va: true},
		{name: "NVENC needs nothing", gpus: "intel,nvidia", installed: true, nvenc: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeVA(t, c.installed, c.va, c.gpus)
			fakeNVENC(t, c.nvenc)
			set(t, &cpuEncoder, func() bool { return c.cpu })
			steps, notes := installEncoders("debian", !c.min)
			if !reflect.DeepEqual(steps, c.want) {
				t.Errorf("got %v, want %v", steps, c.want)
			}
			if note := strings.Join(notes, "\n"); !strings.Contains(note, c.note) || (note == "") != (c.note == "") {
				t.Errorf("notes: %q", notes)
			}
		})
	}
}

func TestInstallTestsNVENC(t *testing.T) {
	fakeVA(t, true, false, "nvidia")
	fakeNVENC(t, true)
	set(t, &nvidiaDriverProblem, func() error { return nil })
	set(t, &testEncode, func(context.Context, string, time.Duration) error { return errors.New("no device") })
	steps, notes := installEncoders("debian", true)
	want := [][]string{{"sudo", "apt", "install", "gstreamer1.0-plugins-ugly"}}
	if !reflect.DeepEqual(steps, want) || len(notes) != 1 || !strings.Contains(notes[0], "no device") {
		t.Errorf("install %v, notes %q", steps, notes)
	}
}

func TestInstallTheRealOpenH264(t *testing.T) {
	fakeVA(t, true, false, "amd")
	for _, c := range []struct {
		distro string
		dummy  bool
		want   string
	}{
		{"opensuse", true, "libopenh264-8"},
		{"fedora", true, "openh264"},
		{"fedora", false, "gstreamer1-plugin-openh264"},
	} {
		clear(encoderTests)
		if c.dummy {
			encoderTests["openh264enc"] = errors.New("dummy library")
		}
		steps, _ := installEncoders(c.distro, true)
		if len(steps) != 1 || steps[0][len(steps[0])-1] != c.want {
			t.Errorf("%s, dummy library %v: %v, want %s", c.distro, c.dummy, steps, c.want)
		}
	}
}

func TestOpenGLPackageName(t *testing.T) {
	i := slices.IndexFunc(dependencies, func(d dependency) bool { return d.ID == glPackage })
	for distro, want := range map[string]string{"other": "gst-plugins-base", "debian": "gstreamer1.0-gl"} {
		if got := dependencies[i].packageOn(distro); got != want {
			t.Errorf("%s: %s, want %s", distro, got, want)
		}
	}
}

func TestInstallOnFedoraLeavesTheIntelDriverToRPMFusion(t *testing.T) {
	fakeVA(t, true, false, "intel")
	steps, notes := installEncoders("fedora", true)
	want := [][]string{{"sudo", "dnf", "install", "gstreamer1-plugin-openh264"}}
	if !reflect.DeepEqual(steps, want) || len(notes) != 1 || !strings.Contains(notes[0], "RPM Fusion") {
		t.Errorf("install %v, notes %q", steps, notes)
	}
}

func TestLoadOnceRetriesUntilItWorks(t *testing.T) {
	calls := 0
	load := loadOnce(func() error {
		if calls++; calls < 3 {
			return errors.New("not installed")
		}
		return nil
	})
	got := []bool{load() == nil, load() == nil, load() == nil, load() == nil}
	if want := []bool{false, false, true, true}; !reflect.DeepEqual(got, want) || calls != 3 {
		t.Errorf("got %v after %d calls", got, calls)
	}
}
