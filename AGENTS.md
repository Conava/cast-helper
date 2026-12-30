# cast-helper

A Go service that casts from Linux to Chromecast, AirPlay, DLNA and Sonos devices.
Clients (the Cast plugin in Dux Shell, Dux Player) start `cast-helper attach` and exchange JSON lines with one shared helper per user.
[PROTOCOL.md](PROTOCOL.md) is the contract with those clients.
The README is for users, so keep developer details out of it.

## Code map

Everything is one `main` package without subpackages.

| File | Description |
|---|---|
| `main.go` | Subcommands, the command switch, `version` and `protocolVersion`, the `state` event |
| `serve.go` | The shared helper: socket, lock, `attach`, sending events to all clients |
| `glue.go` | Discovery loop, merging what the searches found into one entry per TV (Chromecast, AirPlay, DLNA), debug logging |
| `discovery.go` | Avahi over D-Bus, TXT records to devices |
| `castv2.go` | Cast v2 control channel (TLS, protobuf framing, JSON payloads) |
| `session.go`, `sender.go`, `source.go`, `vui.go` | Chromecast mirroring: portal, GStreamer pipelines, Cast Streaming RTP |
| `portal.go`, `audio.go` | ScreenCast portal, PipeWire sound routing |
| `hyprland.go` | Hyprland event socket: finds the shared window and reports when it closes |
| `airplay.go` | AirPlay mirroring through the control socket of doubletake |
| `queue.go`, `media.go`, `music.go` | Files, links and queues on the media player of the receiver |
| `upnp.go` | DLNA and Sonos: SSDP search, device descriptions, SOAP calls |
| `renderer.go` | Queues on a DLNA or Sonos device, with its own loop |
| `orders.go` | Commands waiting for a slow DLNA or Sonos device, merged |
| `sonos.go` | Sonos groups and their volume |
| `songs.go` | Songs converted for DLNA and Sonos devices |
| `relay.go` | Links passed on: all of them to DLNA and Sonos devices, those on this computer to a Chromecast. Limits where they may lead and keeps them out of the log |
| `encoder.go` | Encoder choice (VA-API, NVENC, CPU), the NVENC and CPU mirroring pipelines, the OpenGL and copy capture ways |
| `convert.go`, `remux.go`, `thumbs.go` | Video conversion, MKV remuxing, thumbnails |
| `youtube.go` | YouTube links through the YouTube app of the TV |
| `dmabuf.go` | Buffers of the screen that NVIDIA's driver would turn black in OpenGL |
| `mpris.go` | The cast as an MPRIS player |
| `gst.go` | GStreamer loaded at runtime through purego. Keeps back the demuxers that open addresses named in a file (`keepClosed`), except while the registry is updated |
| `deps.go` | The dependency table, distro detection, `check` and `install-missing` |
| `va.go` | Why no GPU encodes: GPU vendors, the Intel driver, NVIDIA's driver |
| `flake.nix`, `nix/` | The Nix flake: package, doubletake package, NixOS module |

## Rules

- No cgo: releases are static `CGO_ENABLED=0` builds, and GStreamer is loaded at runtime with purego. New native calls follow the pattern in `gst.go`.
- Protocol: only add commands, events and fields. Never rename, retype or remove one unless it was agreed in an issue first. Each addition raises `protocolVersion` in `main.go` and gets a row in the Versions table of PROTOCOL.md and a `// N:` marker next to it.
- Dependencies: nothing is required to start. Each feature checks its packages when it is used and fails with `missingDependency`. A new system package goes into `dependencies` in `deps.go`, with its name for arch, debian, fedora and opensuse checked against their package indexes, and into the install commands in the README.
- Network and files: the README section of that name lists every host contacted and every path written. A change to either updates it.
- Errors: each carries a stable `code`, which clients translate, and an English `detail` for logs. A new code goes into the list in PROTOCOL.md.
- Comments: say why, in a line or two. `sender.go`, `youtube.go`, `airplay.go`, `upnp.go` and `renderer.go` open with a comment explaining their mechanism. Keep those accurate when the code changes.

## Verifying

```bash
gofmt -l $(git ls-files '*.go') ; go vet ./... ; go test ./...
CGO_ENABLED=0 go build -o cast-helper .
echo '{"cmd": "check"}' | timeout 5 ./cast-helper
```

Tests can't replace a real cast.
For anything that reaches a device, build it through the dev script of the Cast plugin (`./dev reload Cast` in a dux-plugins checkout next to this one) and hand over the steps for a manual test on real hardware: what to cast, to which kind of device, and what the TV should show.
`-ldflags "-X main.fakeMissing=a,b"` makes a build report those dependency ids as missing, to test how a client handles it.
`-ldflags "-X main.fakeGPU=nvidia"` (or `intel`, `amd`, `intel,nvidia`) hides VA-API and NVENC, which leads to the CPU encoder, and fakes the GPUs.
The va plugin, Intel driver and NVIDIA driver checks stay real, so this needs `gst-plugin-va` installed, and `intel` gives `intelDriver` only where Intel's driver is not installed.
`-ldflags "-X main.fakeMissing=gst-plugins-ugly"` hides the CPU encoder.
`CAST_CAPTURE=gl` or `copy` limits NVENC and CPU mirroring to OpenGL or to the copy through memory.
Tests that run OpenGL pipelines do so in a child process (`inGLChild`), because an AMD video encoder once faulted in a process that used both OpenGL and VA-API encoding.

## Shipping

- Commits: Conventional Commits, `kind(area): summary`, for example `fix(photos): advance slideshows made of links`. The summary is one short plain phrase of about 50 characters, without the reason or a list of everything in it. Someone who has never seen the code should understand what changed.
  - A breaking change gets a `!` after `kind(area)` and is explained in a `BREAKING CHANGE:` footer.
  - Add a description only when something important doesn't fit in the subject, and keep it to a few plain sentences.
- Releases: `./release X.Y.Z` sets `const version`, runs the checks above, commits, tags and pushes `master` and the tag atomically. It refuses off `master`, with a dirty tree, behind or ahead of origin, or for an existing tag, and restores `main.go` when a check fails. The result is a `vX.Y.Z` tag that matches `const version` in `main.go`. CI then builds `cast-helper-x86_64`, `cast-helper-aarch64` and `SHA256SUMS` and publishes the release. The asset names follow `uname -m`, because the install commands and the updater of the Cast plugin download them by that name. `nix/package.nix` reads its version from `main.go`. After a `go.mod` change, update `vendorHash` in `nix/package.nix` too.
- AUR: after a release, `cast-helper` and `cast-helper-bin` are bumped to it. `cast-helper-git` builds `master` and needs nothing.
