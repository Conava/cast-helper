# cast-helper

Cast your Linux desktop, files, music and links to Chromecast, Google TV and AirPlay devices, and files, music and links to DLNA devices and Sonos speakers.

cast-helper is developed to serve the backend of [Cast plugin](https://github.com/Conava/dux-plugins/tree/master/Cast)
in Dux Shell and the casting in [Dux Player](https://github.com/Conava/dux-player), but it has an open protocol and is compatible with any other app.
You install it once, and every app that uses it shares the same cast, so you can control the music cast from dux-player in your Cast plugin widget.

## Features

- Screen mirroring incl. sound, encoded in real time, on the GPU where it can. Chromecast gets up to 1080p at 60 fps. AirPlay receivers such as an Apple TV work too.
- Sound on the cast device, on your computer, or on both.
- Videos, photos and music on Chromecast and DLNA devices, and music on Sonos speakers, with title, artist and cover on the device. Incompatible files like 8K video, AV1 or HEIC photos are converted on the fly.
- Queues of files and links, photo shows on a timer, and `.m3u` and `.pls` playlists.
- Support for direct media links on the web and YouTube (Controls the cast devices youtube app)
- MPRIS support, so a cast shows up in media widgets and answers the media keys like any other player.

## Supported devices

| Device | Mirroring | Files, music, links |
|---|---|---|
| Chromecast, Google TV, TVs with Chromecast built-in | Yes | Yes |
| Apple TV and TVs with AirPlay | Yes, through doubletake | Not yet, except on TVs that also have DLNA |
| HomePod and other AirPlay speakers | No | Not yet |
| Sonos speakers and groups | No | Yes, new and not yet tested on real speakers |
| DLNA devices: many TVs, AV receivers and network speakers | No | Yes, new and not yet tested on real devices |

A TV that speaks both Chromecast and AirPlay allows to select the connection protocol with Chromecast as the default. AirPlay has fewer features, but may offer better quality and lower latency. 
A TV with AirPlay and DLNA, but without Chromecast, is listed once. It mirrors over AirPlay and plays files, music and links over DLNA.

## Installation

cast-helper runs on Linux, on x86_64 and aarch64. 
It finds Chromecast and AirPlay devices through Avahi and uses GStreamer to encode and convert.

### Video encoding

Mirroring to a Chromecast encodes on the GPU through VA-API when your driver can encode H.264 or HEVC that way.
Otherwise it uses NVENC on NVIDIA GPUs, and if that doesn't work either, the CPU.
The CPU encodes H.264 at 1080p at most and needs much more power.
Videos the cast device can't play are converted to HEVC on the GPU, or else to H.264 on the CPU.
Without GPU encoding, you need the CPU encoder package from the optional dependencies below.

Mirroring from niri on an Intel GPU also needs `gst-plugins-good` (`gstreamer1.0-plugins-good` on Debian and Ubuntu), which is listed as optional below.
Mirroring is fully supported with PipeWire 1.6 or newer. With older versions, resizing a shared window can end the cast (seen with PipeWire 1.0).

NVENC needs NVIDIA's own driver (also with its open kernel modules, not nouveau) and GStreamer 1.24 or newer, plus these packages:

- Arch Linux: `nvidia-utils`
- Debian: `libnvidia-encode1` and `libcuda1`, from `non-free`
- Fedora: `xorg-x11-drv-nvidia-cuda-libs`, from RPM Fusion

### Arch Linux

cast-helper is packaged on the AUR.

| Package | Description |
|---|---|
| [`cast-helper`](https://aur.archlinux.org/packages/cast-helper) | The latest release, built on your machine |
| [`cast-helper-bin`](https://aur.archlinux.org/packages/cast-helper-bin) | Prebuilt binary of the latest release |
| [`cast-helper-git`](https://aur.archlinux.org/packages/cast-helper-git) | The git `master` branch to get all changes immediately. Potentially unstable |

```bash
yay -S cast-helper
sudo systemctl enable --now avahi-daemon
```

Optional dependencies for more formats, encoding on the CPU, sound on the TV only, HEIC photos and AirPlay:
```bash
yay -S --needed --asdeps gst-plugins-good gst-plugins-ugly gst-libav libheif pipewire libpulse doubletake-bin
```

Intel GPUs also need Intel's VA-API driver, `intel-media-driver`, to encode on the GPU.

### Debian, Ubuntu, Fedora, openSUSE

Install the dependencies first. The first line of each command are required dependencies, the second contains the optional dependencies for full feature support and can be omitted.

Debian / Ubuntu:

```bash
sudo apt install avahi-daemon gstreamer1.0-plugins-base gstreamer1.0-plugins-bad gstreamer1.0-pipewire \
  gstreamer1.0-plugins-good gstreamer1.0-plugins-ugly gstreamer1.0-gl gstreamer1.0-libav pipewire-bin libheif-examples
```

Fedora:

```bash
sudo dnf install avahi gstreamer1-plugins-base gstreamer1-plugins-bad-free pipewire-gstreamer \
  gstreamer1-plugins-good gstreamer1-plugin-openh264 openh264 gstreamer1-plugin-libav pipewire-utils libheif-tools
```

openSUSE:

```bash
sudo zypper install avahi gstreamer-plugins-base gstreamer-plugins-bad gstreamer-plugin-pipewire \
  gstreamer-plugins-good libopenh264-8 gstreamer-plugins-libav pipewire-tools
```

Then start Avahi:

```bash
sudo systemctl enable --now avahi-daemon
```

Fedora's and openSUSE's Mesa can't encode H.264 or HEVC. To encode on the GPU, install the full drivers from [RPM Fusion](https://rpmfusion.org/Howto/Multimedia) or [Packman](https://en.opensuse.org/Additional_package_repositories#Packman).
Intel GPUs also need Intel's VA-API driver: `intel-media-driver` on Arch and openSUSE, `intel-media-va-driver` on Debian and Ubuntu (`intel-media-va-driver-non-free` if that one offers no encoder), and `intel-media-driver` from RPM Fusion on Fedora.

Now install cast-helper:

Apps look for it on `PATH` and in `~/.local/share/dms/cast/bin`, so put the release build there:

```bash
mkdir -p ~/.local/share/dms/cast/bin && cd ~/.local/share/dms/cast/bin \
  && curl -fLO https://github.com/Conava/cast-helper/releases/latest/download/cast-helper-$(uname -m) \
  && curl -fsL https://github.com/Conava/cast-helper/releases/latest/download/SHA256SUMS \
    | grep " cast-helper-$(uname -m)$" | sha256sum -c \
  && mv cast-helper-$(uname -m) cast-helper && chmod +x cast-helper
```

The Cast plugin can also download it for you from its settings in the background and will handle updates itself.

### NixOS

cast-helper ships as a Nix flake with a NixOS module. Add it as an input and enable it:

```nix
# flake.nix
inputs.cast-helper.url = "github:Conava/cast-helper";

# in your nixosSystem modules
modules = [ inputs.cast-helper.nixosModules.default ];

# in your configuration
services.cast-helper = {
  enable = true;
  airPlayEnable = true; # optional: AirPlay through doubletake
};
```

This installs cast-helper with everything it needs, starts Avahi, and opens TCP port 47830 and UDP port 47831 in the firewall.
With `airPlayEnable` it also opens ports 47840-47849 (TCP and UDP) for AirPlay.
Intel GPUs also need Intel's VA-API driver, which the module doesn't add: set `hardware.graphics.extraPackages = [ pkgs.intel-media-driver ];`.

To use the flake directly:

```bash
nix run github:Conava/cast-helper
nix develop github:Conava/cast-helper
nix build github:Conava/cast-helper
```

`nix develop` gives you a shell with Go.

### Building from source / other distributions

Install Avahi and these GStreamer packages under your distribution's names: `gstreamer`, `gst-plugins-base`, `gst-plugins-bad`, `gst-plugin-pipewire` and `gst-plugin-va`.
Optionally install `gst-plugins-good`, `gst-plugins-ugly` (encoding on the CPU), `gst-libav` and `libheif`.
If your distribution packages GStreamer's OpenGL elements separately, install those too.
Then build with Go 1.25 or newer:

```bash
git clone https://github.com/Conava/cast-helper.git && cd cast-helper && CGO_ENABLED=0 go build -o ~/.local/share/dms/cast/bin/cast-helper .
```

### AirPlay

cast-helper mirrors to AirPlay through [doubletake](https://github.com/omarroth/doubletake), which is not affiliated with this project. Install and trust it at your own discretion.
cast-helper is tested with doubletake 0.5.0 and looks for it on `PATH`, in `~/.local/share/dms/cast/bin` or in `~/go/bin`.

On Arch, you can install `doubletake-bin` from the AUR. Elsewhere, download the release (on aarch64 the file is `doubletake-arm64`):

```bash
curl -fL -o ~/.local/share/dms/cast/bin/doubletake \
  https://github.com/omarroth/doubletake/releases/download/v0.5.0/doubletake \
  && chmod +x ~/.local/share/dms/cast/bin/doubletake
```

doubletake runs `gst-launch-1.0` and `pactl` too. They're in `gstreamer1.0-tools` and `pulseaudio-utils` on Debian and Ubuntu, `pulseaudio-utils` on Fedora, `gstreamer-utils` and `pulseaudio-utils` on openSUSE, and `libpulse` on Arch.

The first AirPlay cast asks for a PIN that is shown on the TV. 
With AirPlay, sound on the TV is currently not supported, so it stays on your computer.

### DLNA and Sonos

These devices are found without Avahi and need no extra packages.
Songs in a format the device can't play are converted before they play, which needs `gst-plugins-good`, and `gst-libav` for some formats such as AAC.
Files and links play through your computer, so it has to stay on while you listen.

YouTube links, segmented web streams (HLS, DASH) and subtitles don't work on these devices.
Some web radio stations, and songs from servers that don't state their length, can take half a minute to start.

Sonos speakers that play as a group are listed as one device.
If a speaker is missing from the list, check in the Sonos app whether UPnP is switched off.
With more than about 20 speakers, a group can have the name of only one of its rooms.

The support is new, and so far it has only been tested against simulated devices. Please [report](https://github.com/Conava/cast-helper/issues/new/choose) what works and what doesn't on yours.

### Firewall

If your computer has a firewall, open these ports. The NixOS module already does.

| Port | Needed for |
|---|---|
| TCP 47830 | Playing files on any cast device, and links on DLNA and Sonos devices |
| UDP 47831 | Finding DLNA and Sonos devices |

With `ufw`, for a home network with addresses like 192.168.1.20:

```bash
sudo ufw allow from 192.168.1.0/24 to any port 47830 proto tcp
sudo ufw allow from 192.168.1.0/24 to any port 47831 proto udp
```

With `firewalld`:

```bash
sudo firewall-cmd --permanent --add-port=47830/tcp --add-port=47831/udp && sudo firewall-cmd --reload
```

### Checking the setup

```bash
cast-helper version
cast-helper install-missing
```

`install-missing` asks to install whatever's missing through your package manager. 
On NixOS it only lists the missing packages, because the module above already installs them.

## Network and files

cast-helper talks to the cast devices on your network. 
While an app shows its device list or a cast looks for its device, it searches for DLNA and Sonos devices every 10 seconds, with multicast messages to 239.255.255.250, port 1900, in every local network your computer is connected to.
It reads the descriptions of the devices that answer, and asks Sonos speakers for their group, or for what they play if they don't tell it.
The answers to the search come in on UDP port 47831, and the cast device fetches files on TCP port 47830, unless the app asks for another one. If one of these two ports is taken, a random one is used.
Links you play on DLNA and Sonos devices are fetched by cast-helper and passed on, so the device never sees the address. The same goes for links on your own computer (`localhost`) that you play on a Chromecast.
It doesn't follow a redirect of such a link from the internet into your home network, or from another computer to yours.
The public address of your router counts as internet, even if the router forwards it to a device in your home network.
If a proxy is set in the environment, links are fetched through it, but cast-helper still looks up the names of their servers itself.
Beyond that it contacts any server that hosts a file you want to cast when a link is provided, and youtube.com to control the YouTube app on the cast device when a YouTube link is provided.
It never sends your files to the internet.
It also talks to the portal of your desktop over D-Bus to pick what to share, and, when you cast a window on Hyprland, to Hyprland on your computer to notice when that window closes.
It opens no other connections.
Your files are served to the cast device and nothing else.

| Path | Description |
|---|---|
| `~/.cache/dms/cast` | Converted files and downloaded songs while they are playing, thumbnails, the log |
| `~/.local/share/dms/cast` | AirPlay pairings, a downloaded cast-helper or doubletake |
| `$XDG_RUNTIME_DIR/hypr/<signature>/` | Hyprland's own sockets, read and written (window list and close events) during a window cast, nothing is created there |
| `$XDG_RUNTIME_DIR` | `cast-helper.sock`, `cast-helper.lock` and `cast-helper.start.lock` (in `~/.cache/dms/cast` if `$XDG_RUNTIME_DIR` is unset), and `dms-cast/` during an AirPlay cast |

## Issues and questions

If the casting fails, [open an issue here](https://github.com/Conava/cast-helper/issues/new/choose):
For example: no image on the cast device, a device that won't connect, a file that won't play or a package reported missing that's installed. 
Buttons, menus and settings in Dux Shell are part of the [Cast plugin](https://github.com/Conava/dux-plugins/issues). If in doubt, please open an issue in the Plugin repo since that is monitored more closely.

Feature requests are welcome too. 

Often your support is required to debug issues and to successfully test bug fixes or new requested features, because this project depends a lot on the hardware and software of your computer, your network and your cast device. Please be patient and provide as much information as possible.

Want to use this in your app? [PROTOCOL.md](PROTOCOL.md) explains how to talk to cast-helper. 
To help with the code or contribute features yourself, see [CONTRIBUTING.md](CONTRIBUTING.md).

## Plans and development goals

- Native AirPlay: A sender built into cast-helper to replace doubletake, support sound on the TV at the right volume, make files and music possible over AirPlay and to support AirPlay speakers like a HomePod.
- Fewer dependencies: Implement as many features as possible in cast-helper itself, so that it can be installed with fewer dependencies and run on more distributions.

## License

MIT, see [LICENSE](LICENSE).
