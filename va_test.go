package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestEncoderReason(t *testing.T) {
	for _, c := range []struct {
		name    string
		vendors []string
		iHD     bool
		want    string
	}{
		{"NVIDIA alone can't be fixed", []string{"nvidia"}, false, "nvidiaOnly"},
		{"two NVIDIA cards", []string{"nvidia", "nvidia"}, false, "nvidiaOnly"},
		{"Intel without its driver", []string{"intel"}, false, "intelDriver"},
		{"a hybrid laptop reports what can be fixed", []string{"nvidia", "intel"}, false, "intelDriver"},
		{"Intel with its driver still failing", []string{"intel"}, true, "noEncoder"},
		{"hybrid with the Intel driver there", []string{"intel", "nvidia"}, true, "noEncoder"},
		{"AMD", []string{"amd"}, false, "noEncoder"},
		{"AMD beside NVIDIA", []string{"nvidia", "amd"}, false, "noEncoder"},
		{"no GPU found", nil, false, "noEncoder"},
	} {
		if got := encoderReason(c.vendors, c.iHD); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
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

// fakeVA stands in for this machine's GStreamer and GPUs.
func fakeVA(t *testing.T, installed, encoder bool, gpus string) {
	set(t, &vaInstalled, func() bool { return installed })
	set(t, &vaEncoder, func() bool { return encoder })
	set(t, &nvEncoder, func() bool { return false })
	set(t, &cpuEncoder, func() bool { return false })
	set(t, &fakeGPU, gpus)
	set(t, &intelDriverInstalled, func() bool { return false })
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
	}{
		{"package missing", "arch", "intel", false, map[string]any{"present": false}},
		{"Intel driver missing", "arch", "intel", true,
			map[string]any{"present": false, "installed": true, "reason": "intelDriver", "driver": "intel-media-driver"}},
		{"Debian driver name, hybrid", "debian", "intel,nvidia", true,
			map[string]any{"present": false, "installed": true, "reason": "intelDriver", "driver": "intel-media-va-driver"}},
		{"Fedora's own driver can't encode, so only the hint", "fedora", "intel", true,
			map[string]any{"present": false, "installed": true, "reason": "intelDriver", "hint": "rpmfusionVA"}},
		{"NVIDIA gets no Mesa hint", "fedora", "nvidia", true, map[string]any{"present": false, "installed": true, "reason": "nvidiaOnly"}},
		{"openSUSE AMD", "opensuse", "amd", true,
			map[string]any{"present": false, "installed": true, "reason": "noEncoder", "hint": "packmanVA"}},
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
			if !slices.Contains(missing, "gst-plugin-va") {
				t.Errorf("not in missing: %v", missing)
			}
		})
	}
}

func TestVAHintOnlyWhereItHelps(t *testing.T) {
	for _, c := range []struct {
		gpus            string // empty: no vendor can be determined
		opensuse, other any    // fedora's hint
	}{
		{"amd", "packmanVA", "rpmfusionVA"},
		{"intel", nil, "rpmfusionVA"},
		{"intel,amd", "packmanVA", "rpmfusionVA"},
		{"nvidia", nil, "rpmfusionVA"},
		{"", "packmanVA", "rpmfusionVA"},
	} {
		for _, installed := range []bool{true, false} {
			fakeVA(t, installed, false, c.gpus)
			set(t, &drmClass, t.TempDir())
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
	fakeVA(t, true, true, "nvidia")
	if d, _ := vaDep(t, "arch"); d["present"] != false || d["reason"] != "nvidiaOnly" {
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
	fakeVA(t, true, false, "nvidia")
	err := need("convert")
	var m *missingError
	if !errors.As(err, &m) {
		t.Fatalf("%v", err)
	}
	want := []map[string]any{{"id": "gst-plugin-va", "installed": true, "reason": "nvidiaOnly"}}
	if got := errorEvent("missingDependency", err)["deps"]; !reflect.DeepEqual(got, want) {
		t.Errorf("error event: %v", got)
	}
	s := &mediaSession{items: []*queueItem{{status: "failed", code: "missingDependency", err: err}}}
	if got := s.status()["queue"].([]map[string]any)[0]["deps"]; !reflect.DeepEqual(got, want) {
		t.Errorf("queue item: %v", got)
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
	if err := need("convert"); errors.As(err, &m) && slices.Contains(m.missing, "gst-plugin-va") {
		t.Error(err)
	}
}

func TestCheckCommandRescans(t *testing.T) {
	fakeInstallDuringRun(t)
	var out bytes.Buffer
	newHelper().handle(command{Cmd: "check"}, newClient(&out, nil))
	var report struct{ Deps []map[string]any }
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(report.Deps, func(d map[string]any) bool { return d["id"] == "gst-plugin-va" })
	if i < 0 || report.Deps[i]["present"] != true {
		t.Errorf("%s", out.Bytes())
	}
}

func TestInstallWithoutAnEncoder(t *testing.T) {
	va := dependencies[slices.IndexFunc(dependencies, func(d dependency) bool { return d.ID == "gst-plugin-va" })]
	for _, c := range []struct {
		name, gpus string
		installed  bool
		want       [][]string
	}{
		{"not installed yet", "intel", false, [][]string{{"sudo", "apt", "install", "gstreamer1.0-plugins-bad"}}},
		{"Intel gets its driver", "intel", true, [][]string{{"sudo", "apt", "install", "intel-media-va-driver"}}},
		{"NVIDIA installs nothing", "nvidia", true, nil},
		{"AMD installs nothing", "amd", true, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeVA(t, c.installed, false, c.gpus)
			install, notes := toInstall("debian", []dependency{va})
			steps, _ := installSteps("debian", "", install)
			if !reflect.DeepEqual(steps, c.want) {
				t.Errorf("got %v, want %v", steps, c.want)
			}
			if wantNote := c.installed && c.want == nil; wantNote != (len(notes) == 1) {
				t.Errorf("notes: %q", notes)
			}
		})
	}
}

func TestInstallOnFedoraLeavesTheIntelDriverToRPMFusion(t *testing.T) {
	va := dependencies[slices.IndexFunc(dependencies, func(d dependency) bool { return d.ID == "gst-plugin-va" })]
	fakeVA(t, true, false, "intel")
	install, notes := toInstall("fedora", []dependency{va})
	if len(install) != 0 || len(notes) != 1 || !strings.Contains(notes[0], "RPM Fusion") {
		t.Errorf("install %v, notes %q", install, notes)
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
