package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// GStreamer's va plugin only registers an encoder when a VA-API driver can
// encode, so an installed gst-plugin-va can still offer none. This works out why.

// fakeGPU pretends these GPUs (intel, nvidia, amd) are the only ones and none
// has an encoder: -ldflags "-X main.fakeGPU=intel,nvidia".
var fakeGPU string

var drmClass = "/sys/class/drm"

var vaInstalled = func() bool { return slices.ContainsFunc(vaPlugins, hasPlugin) }

var vaEncoder = func() bool {
	_, _, h264 := vaElements("h264")
	_, _, hevc := vaElements("hevc")
	return h264 || hevc
}

// Intel's driver for Broadwell and newer. The va plugin blocklists the older
// i965 driver for encoding. Fedora builds its own without H.264 and HEVC
// encoding, so there only RPM Fusion's helps.
var intelDriver = dependency{ID: "intel-media-driver", NoPackage: []string{"fedora"}, Packages: map[string]string{
	"arch": "intel-media-driver", "debian": "intel-media-va-driver",
	"opensuse": "intel-media-driver", "nixos": "intel-media-driver"}}

type vaGap struct {
	Reason string // intelDriver, nvidiaOnly or noEncoder
	Driver string // for intelDriver: the package to install, if the distro has one
}

// diagnoseVA explains a missing encoder, or returns nil if gst-plugin-va
// itself isn't installed.
func diagnoseVA(distro string) *vaGap {
	if !vaInstalled() {
		return nil
	}
	gap := &vaGap{Reason: encoderReason(gpuVendors(drmClass), intelDriverInstalled())}
	if gap.Reason == "intelDriver" && !slices.Contains(intelDriver.NoPackage, distro) {
		gap.Driver = intelDriver.packageOn(distro)
	}
	return gap
}

func (g *vaGap) addTo(dep map[string]any) {
	dep["installed"], dep["reason"] = true, g.Reason
	if g.Driver != "" {
		dep["driver"] = g.Driver
	}
}

// encoderReason prefers what the user can fix: a hybrid laptop with an Intel GPU
// only needs Intel's driver.
func encoderReason(vendors []string, haveIntelDriver bool) string {
	switch {
	case slices.Contains(vendors, "intel") && !haveIntelDriver:
		return "intelDriver"
	case len(vendors) > 0 && !slices.ContainsFunc(vendors, func(v string) bool { return v != "nvidia" }):
		return "nvidiaOnly"
	}
	return "noEncoder"
}

// hintHelps drops packmanVA where it can't help: the client's advice for it is
// Packman's Mesa, which only AMD GPUs use.
func hintHelps(hint string, vendors []string) bool {
	return hint != "packmanVA" || len(vendors) == 0 || slices.Contains(vendors, "amd")
}

// gpuVendors names the vendor of each render node under dir.
func gpuVendors(dir string) []string {
	if fakeGPU != "" {
		return strings.Split(fakeGPU, ",")
	}
	var vendors []string
	files, _ := filepath.Glob(filepath.Join(dir, "renderD*", "device", "vendor"))
	for _, f := range files {
		id, _ := os.ReadFile(f)
		if v := map[string]string{"0x8086": "intel", "0x10de": "nvidia", "0x1002": "amd"}[strings.TrimSpace(string(id))]; v != "" {
			vendors = append(vendors, v)
		}
	}
	return vendors
}

// intelDriverDirs are where libva loads drivers from on the supported distros.
// LIBVA_DRIVERS_PATH replaces them.
func intelDriverDirs() []string {
	if path := os.Getenv("LIBVA_DRIVERS_PATH"); path != "" {
		return filepath.SplitList(path)
	}
	// Fedora's libva also searches dri-nonfree (RPM Fusion) and dri-freeworld.
	return []string{"/usr/lib/dri", "/usr/lib64/dri", "/usr/lib64/dri-nonfree", "/usr/lib64/dri-freeworld",
		"/usr/lib/x86_64-linux-gnu/dri", "/run/opengl-driver/lib/dri"}
}

var intelDriverInstalled = func() bool {
	return slices.ContainsFunc(intelDriverDirs(), func(dir string) bool {
		_, err := os.Stat(filepath.Join(dir, "iHD_drv_video.so"))
		return err == nil
	})
}
