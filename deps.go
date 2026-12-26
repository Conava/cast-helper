package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
)

// Nothing is needed to start the helper. Each feature checks the packages it
// uses when it's used and reports what's missing, so a system without, say,
// gst-libav still mirrors and only misses converting DTS audio.
//
// Features: discovery, mirroring, sound (sending sound), tvOnlySound, files
// (probing and serving), mkv, convert, photos (shrinking), heic, thumbnails.

type dependency struct {
	ID       string // the package's name on Arch, used as a stable id
	Required bool   // needed for discovery and mirroring, the core of the plugin
	Features []string
	present  func() bool // nil for the encoder packages, see encoding.apply
	// Optional marks a package its features work without.
	Optional bool
	Packages map[string]string // distro family -> package; the ID is Arch's name and the upstream one
	// Hints name an extra step a distro needs beyond its package, such as a
	// third-party repository; the plugin turns the code into text.
	Hints  map[string]string
	Manual bool // installed by hand, never part of the install command
	// Distro families whose repositories don't carry it; it's manual there.
	NoPackage []string
}

func (d dependency) manualOn(distro string) bool {
	return d.Manual || slices.Contains(d.NoPackage, distro)
}

// fakeMissing lists dependency ids to report as missing, to test how a client
// handles them: a development build with -ldflags "-X main.fakeMissing=a,b".
var fakeMissing string

func faked(id string) bool { return slices.Contains(strings.Split(fakeMissing, ","), id) }

const (
	gpuPackage = "gst-plugin-va"
	cpuPackage = "gst-plugins-ugly"
	glPackage  = "gst-plugins-base-gl"
)

// encoding is what mirroring encodes with.
type encoding struct {
	kind string // empty when nothing works
	// gap says why no GPU encodes. Without one, installing gst-plugin-va can help.
	gap *vaGap
}

func findEncoding(distro, hint string) (e encoding) {
	if !faked(gpuPackage) {
		switch {
		case fakeGPU == "" && vaEncoder():
			return encoding{kind: kindVAAPI}
		case nvencProblem() == nil:
			return encoding{kind: kindNVENC}
		}
		e.gap = diagnoseGPU(distro, hint)
	}
	if !faked(cpuPackage) && cpuEncoder() {
		e.kind = kindCPU
	}
	return e
}

// apply fits the entry of an encoder package to what encodes here, and says
// whether to list it. gst-plugin-va only counts as missing while installing
// something helps, and is only required while nothing else encodes. The other
// two are left out where a GPU encodes, or will after that installation.
func (e encoding) apply(d *depState) (listed bool) {
	gpu := e.kind == kindVAAPI || e.kind == kindNVENC
	installHelps := !gpu && (e.gap == nil || e.gap.Driver != "")
	switch d.ID {
	case gpuPackage:
		d.gap = e.gap
		d.present = gpu || e.kind == kindCPU && !installHelps
		d.Required = gpu || e.kind == "" && installHelps
		d.Optional = !d.Required
	case cpuPackage:
		d.present = e.kind == kindCPU
		// Fedora installs a dummy OpenH264 library, which openh264 replaces.
		if _, err := lastTest("openh264enc"); err != nil && !d.present {
			d.Packages = maps.Clone(d.Packages)
			d.Packages["fedora"] = "openh264"
		}
		return !gpu && (d.present || !installHelps)
	case glPackage:
		return !d.present && e.kind != kindVAAPI && (e.kind != "" || !installHelps)
	}
	return true
}

// depState is a dependency as it is on this system.
type depState struct {
	dependency
	present bool
	gap     *vaGap // why gst-plugin-va can't encode although it's installed
}

// currentDependencies is the state of what these features need, or of everything
// without features, and the encoder if mirroring or converting is among them.
func currentDependencies(distro string, features ...string) (deps []depState, encoder string) {
	find := sync.OnceValue(func() encoding {
		i := slices.IndexFunc(dependencies, func(d dependency) bool { return d.ID == gpuPackage })
		return findEncoding(distro, dependencies[i].Hints[distro])
	})
	for _, d := range dependencies {
		if len(features) > 0 && !slices.ContainsFunc(features, func(f string) bool { return slices.Contains(d.Features, f) }) {
			continue
		}
		s := depState{dependency: d, present: d.present != nil && !faked(d.ID) && d.present()}
		if slices.Contains([]string{gpuPackage, cpuPackage, glPackage}, d.ID) {
			encoder = find().kind
			if !find().apply(&s) {
				continue
			}
		}
		deps = append(deps, s)
	}
	return deps, encoder
}

func (d dependency) packageOn(distro string) string {
	if p, ok := d.Packages[distro]; ok {
		return p
	}
	return d.ID
}

func elements(names ...string) func() bool {
	return func() bool {
		for _, n := range names {
			if !hasElement(n) {
				return false
			}
		}
		return true
	}
}

func onPath(name string) func() bool {
	return func() bool {
		_, err := exec.LookPath(name)
		return err == nil
	}
}

// Package names checked against the Arch, Debian trixie / Ubuntu noble,
// Fedora 43, openSUSE Tumbleweed and nixpkgs (nixos-unstable) indexes (2026-10).
var dependencies = []dependency{
	{ID: "avahi", Required: true, Features: []string{"discovery"}, present: avahiRunning,
		Packages: map[string]string{"debian": "avahi-daemon", "fedora": "avahi", "opensuse": "avahi", "nixos": "avahi"}},
	{ID: "gstreamer", Required: true, Features: []string{"mirroring", "sound", "files", "mkv", "convert", "photos", "thumbnails"},
		present:  func() bool { return loadGst() == nil },
		Packages: map[string]string{"debian": "libgstreamer1.0-0", "fedora": "gstreamer1", "opensuse": "gstreamer", "nixos": "gst_all_1.gstreamer"}},
	{ID: "gst-plugins-base-libs", Required: true, Features: []string{"mirroring", "files", "convert", "photos", "thumbnails"},
		present: func() bool {
			return loadDiscoverer() == nil && elements("videorate", "videoconvert", "videoscale", "audioconvert", "audioresample", "appsink", "decodebin")()
		},
		Packages: map[string]string{"debian": "gstreamer1.0-plugins-base", "fedora": "gstreamer1-plugins-base", "opensuse": "gstreamer-plugins-base", "nixos": "gst_all_1.gst-plugins-base"}},
	{ID: "gst-plugins-base", Required: true, Features: []string{"sound"}, present: elements("opusenc"),
		Packages: map[string]string{"debian": "gstreamer1.0-plugins-base", "fedora": "gstreamer1-plugins-base", "opensuse": "gstreamer-plugins-base", "nixos": "gst_all_1.gst-plugins-base"}},
	{ID: "gst-plugin-pipewire", Required: true, Features: []string{"mirroring", "sound"}, present: elements("pipewiresrc"),
		Packages: map[string]string{"debian": "gstreamer1.0-pipewire", "fedora": "pipewire-gstreamer", "opensuse": "gstreamer-plugin-pipewire", "nixos": "pipewire"}},
	{ID: "gst-plugins-bad-libs", Required: true, Features: []string{"mirroring", "mkv"},
		present:  elements("h264parse", "h265parse", "h264timestamper", "h265timestamper"),
		Packages: map[string]string{"debian": "gstreamer1.0-plugins-bad", "fedora": "gstreamer1-plugins-bad-free", "opensuse": "gstreamer-plugins-bad", "nixos": "gst_all_1.gst-plugins-bad"}},
	// Stands for encoding on the GPU, with NVENC too. A missing encoder can also
	// mean a missing driver, or one built without H.264/HEVC for patent reasons
	// (Fedora's and openSUSE's Mesa); see va.go.
	{ID: gpuPackage, Required: true, Features: []string{"mirroring", "convert"},
		Packages: map[string]string{"debian": "gstreamer1.0-plugins-bad", "fedora": "gstreamer1-plugins-bad-free", "opensuse": "gstreamer-plugins-bad", "nixos": "gst_all_1.gst-plugins-bad"},
		Hints:    map[string]string{"fedora": "rpmfusionVA", "opensuse": "packmanVA"}},
	// Stands for encoding on the CPU, with x264 or OpenH264. openSUSE has the
	// OpenH264 plugin in gstreamer-plugins-bad with a dummy library. The real one
	// has the same name, a higher version and its own repository, on by default.
	{ID: cpuPackage, Required: true, Features: []string{"mirroring", "convert"},
		Packages: map[string]string{"debian": "gstreamer1.0-plugins-ugly", "fedora": "gstreamer1-plugin-openh264", "opensuse": "libopenh264-8", "nixos": "gst_all_1.gst-plugins-ugly"}},
	// Without OpenGL the picture is copied through memory, which costs more CPU
	// time and doesn't work on niri.
	{ID: glPackage, Optional: true, Features: []string{"mirroring"},
		present:  elements("glupload", "glcolorconvert", "glshader", "gldownload"),
		Packages: map[string]string{"arch": "gst-plugins-base-libs", "debian": "gstreamer1.0-gl", "fedora": "gstreamer1-plugins-base", "opensuse": "gstreamer-plugins-base", "nixos": "gst_all_1.gst-plugins-base", "other": "gst-plugins-base"}},
	{ID: "gst-plugins-good", Features: []string{"mkv", "convert", "photos"},
		present:  elements("matroskademux", "mp4mux", "qtdemux", "aacparse", "ac3parse", "jpegdec", "jpegenc", "pngdec", "videoflip", "deinterlace"),
		Packages: map[string]string{"debian": "gstreamer1.0-plugins-good", "fedora": "gstreamer1-plugins-good", "opensuse": "gstreamer-plugins-good", "nixos": "gst_all_1.gst-plugins-good"}},
	{ID: "gst-libav", Features: []string{"convert"}, present: elements("avenc_aac"),
		Packages: map[string]string{"debian": "gstreamer1.0-libav", "fedora": "gstreamer1-plugin-libav", "opensuse": "gstreamer-plugins-libav", "nixos": "gst_all_1.gst-libav"}},
	{ID: "pipewire", Features: []string{"tvOnlySound"}, present: onPath("pw-metadata"),
		Packages: map[string]string{"debian": "pipewire-bin", "fedora": "pipewire-utils", "opensuse": "pipewire-tools", "nixos": "pipewire"}},
	// doubletake runs gst-launch-1.0 and pactl itself.
	{ID: "gstreamer-tools", Features: []string{"airplay"}, present: func() bool { return onPath("gst-launch-1.0")() && onPath("gst-inspect-1.0")() },
		Packages: map[string]string{"arch": "gstreamer", "debian": "gstreamer1.0-tools", "fedora": "gstreamer1", "opensuse": "gstreamer-utils", "nixos": "gst_all_1.gstreamer"}},
	{ID: "pactl", Features: []string{"airplay"}, present: onPath("pactl"),
		Packages: map[string]string{"arch": "libpulse", "debian": "pulseaudio-utils", "fedora": "pulseaudio-utils", "opensuse": "pulseaudio-utils", "nixos": "pulseaudio"}},
	// doubletake isn't in the distributions' main repositories: the AUR on
	// Arch, a release binary or a source build elsewhere. Manual keeps it
	// out of the install command.
	{ID: "doubletake", Features: []string{"airplay"}, present: func() bool { return doubletakePath() != "" },
		Manual: true, Packages: map[string]string{"arch": "doubletake-bin", "nixos": "doubletake"},
		Hints: map[string]string{"arch": "doubletakeAUR", "debian": "doubletakeRelease", "fedora": "doubletakeRelease",
			"opensuse": "doubletakeRelease", "other": "doubletakeRelease"}},
	// Ubuntu 24.04 ships only the older heif-convert.
	{ID: "libheif", Features: []string{"heic"}, present: func() bool { return heifTool() != "" },
		Packages:  map[string]string{"debian": "libheif-examples", "fedora": "libheif-tools", "opensuse": "heif-dec", "nixos": "libheif"},
		Hints:     map[string]string{"fedora": "rpmfusionHeif", "opensuse": "noPackage"},
		NoPackage: []string{"opensuse"}},
}

// installSteps are the commands that install these dependencies on a distro,
// and the ones it can't install, which need a manual step. aur is the AUR helper,
// if there is one. Packages shared by several dependencies are listed once.
func installSteps(distro, aur string, deps []dependency) (steps [][]string, manual []string) {
	install := map[string][]string{
		"arch":     {"sudo", "pacman", "-S", "--needed"},
		"debian":   {"sudo", "apt", "install"},
		"fedora":   {"sudo", "dnf", "install"},
		"opensuse": {"sudo", "zypper", "install"},
	}[distro]
	var packages, fromAUR []string
	avahi := false
	for _, d := range deps {
		pkg := d.packageOn(distro)
		switch {
		case d.Manual && distro == "arch" && aur != "":
			fromAUR = append(fromAUR, pkg)
		case d.manualOn(distro) || install == nil:
			if !slices.Contains(manual, pkg) {
				manual = append(manual, pkg)
			}
		case !slices.Contains(packages, pkg):
			packages = append(packages, pkg)
		}
		avahi = avahi || d.ID == "avahi"
	}
	if len(packages) > 0 {
		steps = append(steps, append(slices.Clone(install), packages...))
	}
	if len(fromAUR) > 0 {
		steps = append(steps, append([]string{aur, "-S", "--needed"}, fromAUR...))
	}
	// avahi counts as missing until its daemon runs.
	if avahi && install != nil {
		steps = append(steps, []string{"sudo", "systemctl", "enable", "--now", "avahi-daemon"})
	}
	return steps, manual
}

// installMissing installs what's missing, for the plugin's one-click setup. It
// runs in a terminal, so the package manager can ask for the password and confirmation.
func installMissing(all bool) error {
	aur := ""
	for _, tool := range []string{"paru", "yay"} {
		if _, err := exec.LookPath(tool); err == nil {
			aur = tool
			break
		}
	}
	distro := distroFamily()
	missing, notes := findMissing(distro, all)
	for _, note := range notes {
		fmt.Println(note)
	}
	steps, manual := installSteps(distro, aur, missing)
	for _, step := range steps {
		cmd := exec.Command(step[0], step[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s: %w", strings.Join(step, " "), err)
		}
	}
	if len(manual) > 0 {
		fmt.Println("Install these yourself:", strings.Join(manual, " "))
	}
	return nil
}

// findMissing is toInstall for this system. It tests NVENC first, because the
// results of the running helper aren't known here.
func findMissing(distro string, all bool) (install []dependency, notes []string) {
	if fakeGPU == "" && !vaEncoder() {
		for _, e := range nvEncoders() {
			encoderWorks(context.Background(), e)
		}
	}
	deps, _ := currentDependencies(distro)
	return toInstall(distro, all, deps)
}

// toInstall swaps a package that is installed but unusable for what would fix
// it, and says so where installing nothing can.
func toInstall(distro string, all bool, deps []depState) (install []dependency, notes []string) {
	for _, d := range deps {
		gap := d.gap
		switch {
		case d.present && gap == nil, !all && !d.Required:
		case gap == nil:
			install = append(install, d.dependency)
		case gap.Driver != "":
			install = append(install, intelDriver)
		case gap.Reason == "intelDriver":
			notes = append(notes, d.ID+" is installed, but the Intel driver that can encode comes from RPM Fusion: https://rpmfusion.org/Howto/Multimedia")
		case gap.Reason == "nvidiaDriver":
			notes = append(notes, fmt.Sprintf("Encoding on your NVIDIA GPU needs NVIDIA's driver with NVENC. Install it yourself (%v).", gap.cause))
		case gap.Reason == "nvidiaEncoder":
			notes = append(notes, fmt.Sprintf("NVIDIA's driver is installed, but offers no video encoder (%v).", gap.cause))
		default:
			notes = append(notes, d.ID+" is installed, but no VA-API driver offers an H.264 or HEVC encoder.")
		}
	}
	return install, notes
}

// heifTool is the HEIC decoder on PATH, if any.
func heifTool() string {
	for _, t := range []string{"heif-dec", "heif-convert"} {
		if _, err := exec.LookPath(t); err == nil {
			return t
		}
	}
	return ""
}

// missingFor lists the packages a feature needs that aren't there.
func missingFor(distro, feature string) (missing []depState) {
	deps, _ := currentDependencies(distro, feature)
	for _, d := range deps {
		if !d.present && !d.Optional {
			missing = append(missing, d)
		}
	}
	return missing
}

// needPackage is need narrowed to one of a feature's packages.
func needPackage(feature, id string) error {
	distro := distroFamily()
	is := func(d depState) bool { return d.ID == id }
	if !slices.ContainsFunc(missingFor(distro, feature), is) {
		return nil
	}
	rescan()
	if !slices.ContainsFunc(missingFor(distro, feature), is) {
		return nil
	}
	return &missingError{feature: feature, missing: []string{id}}
}

// dependencyReport is the answer to "check": every package with what it's
// for, whether it's there, and its name on this distro.
func dependencyReport() map[string]any { return reportFor(distroFamily()) }

func reportFor(distro string) map[string]any {
	states, encoder := currentDependencies(distro)
	deps := make([]map[string]any, 0, len(states))
	missing := []string{}
	for _, d := range states {
		if !d.present && d.Required {
			missing = append(missing, d.ID)
		}
		dep := map[string]any{"id": d.ID, "package": d.packageOn(distro), "required": d.Required,
			"features": d.Features, "present": d.present}
		if d.manualOn(distro) {
			dep["manual"] = true
		}
		hint, hinted := d.Hints[distro]
		if d.gap != nil {
			d.gap.addTo(dep)
			if d.gap.cause != nil {
				log.Printf("no NVENC: %v", d.gap.cause)
			}
		}
		// Fuller Mesa drivers don't help an NVIDIA GPU, or without a GPU.
		if d.ID == gpuPackage && (d.gap.nvidia() || encoder == kindNVENC || d.gap != nil && noGPU()) {
			hinted = false
		}
		if hinted && hintHelps(hint, gpuVendors(drmClass)) {
			dep["hint"] = hint
		}
		deps = append(deps, dep)
	}
	// missing (required only) keeps the setup view working as before.
	report := map[string]any{"event": "check", "protocol": protocolVersion, "distro": distro, "deps": deps, "missing": missing}
	if encoder != "" {
		report["encoder"] = encoder // 8: what mirroring uses
	}
	return report
}

// distroFamily maps os-release to a package naming the table knows: arch,
// debian, fedora, opensuse or nixos, which their derivatives follow. Anything else
// is "other" and gets the upstream names without a command.
func distroFamily() string {
	f, err := os.Open("/etc/os-release")
	if err != nil {
		return "other"
	}
	defer f.Close()
	return familyOf(f)
}

func familyOf(r io.Reader) string {
	var ids []string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), "=")
		if k == "ID" || k == "ID_LIKE" {
			ids = append(ids, strings.Fields(strings.Trim(v, `"'`))...)
		}
	}
	for _, id := range ids {
		switch {
		case id == "arch", id == "fedora", id == "debian":
			return id
		case id == "ubuntu":
			return "debian"
		case strings.HasPrefix(id, "opensuse"), id == "suse":
			return "opensuse"
		case id == "rhel", id == "centos":
			return "fedora"
		case id == "nixos":
			return "nixos"
		}
	}
	return "other"
}

func avahiRunning() bool {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return false
	}
	defer conn.Close()
	var has bool
	conn.BusObject().Call("org.freedesktop.DBus.NameHasOwner", 0, avahiName).Store(&has)
	return has
}
