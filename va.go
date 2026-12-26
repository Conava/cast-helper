package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ebitengine/purego"
)

// GStreamer's va plugin only registers an encoder when a VA-API driver can
// encode, and nvcodec only with NVIDIA's driver. This works out why there is none.

// fakeGPU pretends these GPUs (intel, nvidia, amd) are the only ones and none
// has an encoder: -ldflags "-X main.fakeGPU=intel,nvidia".
var fakeGPU string

var (
	drmClass   = "/sys/class/drm"
	pciDevices = "/sys/bus/pci/devices"
)

var vaInstalled = func() bool { return slices.ContainsFunc(vaPlugins, hasPlugin) }

var nvInstalled = func() bool { return slices.ContainsFunc(nvPlugins, hasPlugin) }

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
	Reason string // intelDriver, nvidiaDriver, nvidiaEncoder or noEncoder
	Driver string // for intelDriver: the package to install, if the distro has one
	cause  error  // for the NVIDIA reasons: what exactly is missing
}

func (g *vaGap) nvidia() bool { return g != nil && strings.HasPrefix(g.Reason, "nvidia") }

// diagnoseGPU explains why no GPU encodes, or returns nil if installing the
// plugin for it can help. hint is the one the distro has for gst-plugin-va.
func diagnoseGPU(distro, hint string) *vaGap {
	vendors := gpuVendors(drmClass)
	onlyNVIDIA := len(vendors) > 0 && !slices.ContainsFunc(vendors, notNVIDIA)
	// Arch packages nvcodec without va, which wouldn't help an NVIDIA GPU.
	if !vaInstalled() && !(onlyNVIDIA && nvInstalled()) && !noGPU() {
		return nil
	}
	hinted := hint != "" && !onlyNVIDIA && hintHelps(hint, vendors)
	gap := encoderGap(vendors, hinted)
	if gap.Reason == "intelDriver" && !slices.Contains(intelDriver.NoPackage, distro) {
		gap.Driver = intelDriver.packageOn(distro)
	}
	return gap
}

// noGPU is true in most virtual machines, where no package brings an encoder.
// Their virtual display counts as a GPU only if it has a render node.
func noGPU() bool {
	nodes, _ := filepath.Glob(filepath.Join(drmClass, "renderD*"))
	return len(nodes) == 0 && len(gpuVendors(drmClass)) == 0
}

func notNVIDIA(vendor string) bool { return vendor != "nvidia" }

func (g *vaGap) addTo(dep map[string]any) {
	dep["installed"], dep["reason"] = true, g.Reason
	if g.Driver != "" {
		dep["driver"] = g.Driver
	}
}

// encoderGap prefers what is easiest to fix: a hybrid laptop with an Intel GPU
// only needs Intel's driver. hinted says that a hint helps the GPU beside an
// NVIDIA one.
func encoderGap(vendors []string, hinted bool) *vaGap {
	switch {
	case slices.Contains(vendors, "intel") && !intelDriverInstalled():
		return &vaGap{Reason: "intelDriver"}
	case !slices.Contains(vendors, "nvidia") || hinted:
		return &vaGap{Reason: "noEncoder"}
	}
	if err := nvidiaDriverProblem(); err != nil {
		return &vaGap{Reason: "nvidiaDriver", cause: err}
	}
	return &vaGap{Reason: "nvidiaEncoder", cause: nvencProblem()}
}

// nvidiaDriverProblem says what NVENC needs and NVIDIA's driver doesn't offer.
// Tests replace it.
var nvidiaDriverProblem = func() error {
	return checkNVIDIADriver("/proc/driver/nvidia/version", func(lib string) error {
		// Never closed, because GStreamer uses the same libraries.
		_, err := purego.Dlopen(lib, purego.RTLD_LAZY|purego.RTLD_LOCAL)
		return err
	})
}

func checkNVIDIADriver(version string, load func(lib string) error) error {
	if _, err := os.Stat(version); err != nil {
		return errors.New("NVIDIA's kernel module is not loaded")
	}
	for _, lib := range []string{"libcuda.so.1", "libnvidia-encode.so.1"} {
		if err := load(lib); err != nil {
			return err
		}
	}
	return nil
}

// hintHelps drops packmanVA where it can't help: the client's advice for it is
// Packman's Mesa, which only AMD GPUs use.
func hintHelps(hint string, vendors []string) bool {
	return hint != "packmanVA" || len(vendors) == 0 || slices.Contains(vendors, "amd")
}

// gpuVendors names the vendor of each render node under dir. Without any it
// asks the PCI bus, because a GPU has no render node until its driver is loaded.
func gpuVendors(dir string) (vendors []string) {
	if fakeGPU != "" {
		return strings.Split(fakeGPU, ",")
	}
	devices, _ := filepath.Glob(filepath.Join(dir, "renderD*", "device"))
	if len(devices) == 0 {
		devices, _ = filepath.Glob(filepath.Join(pciDevices, "*"))
		devices = slices.DeleteFunc(devices, func(d string) bool {
			class, _ := os.ReadFile(filepath.Join(d, "class"))
			return !strings.HasPrefix(string(class), "0x03") // display controllers
		})
	}
	for _, d := range devices {
		id, _ := os.ReadFile(filepath.Join(d, "vendor"))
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
