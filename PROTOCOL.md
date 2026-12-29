# cast-helper protocol

This describes how an app casts through cast-helper.
The Cast plugin and Dux Player both use it, and any app that can start a process and read its output line by line can do the same.

Each direction carries one JSON object per line. Clients send commands and the helper sends events.
The helper pushes the full state on every change, so a client never has to poll or keep its own state.

## Trying it

```console
$ cast-helper attach
{"devices":[],"event":"state","noCast":null,"session":null}
{"cmd": "discover", "on": true}
{"devices":[{"id":"6f3c…","name":"Living Room TV","model":"Chromecast","protocol":"chromecast","protocols":["chromecast"]}],"event":"state","noCast":null,"session":null}
{"cmd": "play", "device": "6f3c…", "path": "/home/me/Videos/holiday.mp4"}
```

Every following `state` event shows the session moving from `starting` to `casting`, including the position.
`{"cmd": "stop"}` ends the cast.

## Writing a client

1. Find the binary: `cast-helper` on `PATH`, otherwise `~/.local/share/dms/cast/bin/cast-helper`. If neither exists, point the user to the [installation guide](README.md#installation).
2. Run `cast-helper attach` and keep it running while your app is open.
3. Send `hello` with the id and name of your app, so other clients can show who started a cast.
4. Send `check`. Compare its `protocol` with the version your client needs (see [Versions](#versions)) and show `missing` to the user, because without those packages mirroring doesn't work or no Chromecast and AirPlay devices are found. DLNA and Sonos devices work without them, except for conversions.
5. Build your UI from the latest `state` event only. It always contains everything.
6. Turn `discover` on while a device list is shown, and off again when it closes.
7. Show your own text for each error `code`. `detail` is meant for logs.

## Connecting

- `cast-helper attach`: what a client runs. It connects its stdin and stdout to the shared helper on `$XDG_RUNTIME_DIR/cast-helper.sock` and starts `cast-helper serve` first if none is running. It exits with 0 when its stdin closes and with 1 when the helper is gone. Clients can also connect to the socket directly.
- Shared helper: sends every client a `state` event right after it connects, then one on every change, and also when a device refuses a `pause`, `resume` or `seek`. A cast keeps running when the client that started it disconnects. The helper exits a few seconds after the last client is gone and nothing is casting.
- Plain `cast-helper`: speaks the same protocol on its own stdin and stdout for a single client, and stops its cast when stdin closes.
- A command line can be up to 16 MiB. A longer one ends the connection.
- Replies to `check`, `thumbnail` and `playlist`, and errors about the command itself (`busy`, `unsupportedLink`), only go to the client that sent the command. Everything else goes to all clients.

## Versions

`check` reports the `protocol` version.
Changes are additive: commands and fields get added, but never changed or removed.
A client works with any helper whose `protocol` is at least the version it was written for, and should suggest an update otherwise.
Helpers that don't report a version speak protocol 1.

| Protocol | Added |
|---|---|
| 1 | Everything below not marked otherwise |
| 2 | `serve` and `attach`, `hello`, `session.owner`, `title`/`artist`/`album`/`art` on items, `version` in `check` |
| 3 | `edit`, `repeat` and `times` for a running queue |
| 4 | `noCast` in `state`, `debug` |
| 5 | `nixos` as a `distro` in `check` |
| 6 | `installed`, `reason` and `driver` for a package in `check`, `deps` in `missingDependency` errors and queue entries, `check` sees packages and drivers installed while the helper runs |
| 7 | `pipewire` in `error` |
| 8 | `encoder` in `check`, the reasons `nvidiaDriver` and `nvidiaEncoder` instead of `nvidiaOnly`, `gst-plugins-ugly` and `gst-plugins-base-gl` in `check`, `gst-plugin-va` can be missing without being required |
| 9 | Devices with the `protocol` `dlna` or `sonos`, their `speakers`, and `dlna` next to `airplay` in `protocols` (see [DLNA and Sonos](#dlna-and-sonos)). Links on this computer also play on a Chromecast. Without a `port`, a cast serves on 47830. A cast can be started while the last one is still ending, and moved while it is still starting. Commands sent before a cast begins are kept, and a moved cast shows its queue while it waits. `playerState` is `BUFFERING` while an item is prepared and `IDLE` when it can't be played. The AirPlay and DLNA ids of a TV work in commands too. `since` also for files and links |

## Other subcommands

```bash
cast-helper version
cast-helper install-missing [all|required]   # default all
```

`install-missing` installs everything `check` reports as missing through the distribution's package manager, or through an AUR helper for AUR packages.
On NixOS and other distributions without a known package manager it installs nothing and prints the package names to add to the system configuration.
A `gst-plugin-va` that is installed but has no encoder is not installed again: with a `driver` it installs that instead, otherwise it only says what is wrong.
It never installs NVIDIA's driver.
It is meant to run in a terminal, so it can ask for the password and for confirmation.
A client that offers an install button should open a terminal with it.

## Commands

```jsonc
{"cmd": "hello", "client": "dplayer", "name": "Dux Player"}   // 2: names this client for session.owner
{"cmd": "check"}
{"cmd": "discover", "on": true}                                // while a device list is on screen
{"cmd": "start", "device": "<id>", "audio": "tv|both|local", "width": 1920, "height": 1080 /* box the picture fits in; a monitor cast shrinks to the screen's aspect, a window or region is letterboxed into the whole box */, "fps": 30,
 "kbps": 0 /* auto */, "codec": "auto|h264|hevc", "delay": 200, "restoreToken": "…",
 "protocol": "chromecast|airplay" /* where a device has both */, "airplayPorts": "47840-47849"}
{"cmd": "pair", "pin": "1234"}                                 // AirPlay PIN or password
{"cmd": "play", "device": "<id>", "path": "/abs/movie.mkv" | "url": "https://…",
 "port"?: 47830 /* 9: this one is tried first when left out */,
 "title"?, "artist"?, "album"?, "art"?}
{"cmd": "queue", "device": "<id>", "items": [{"path": "…"} | {"url": "…"}, …], "index": 0,
 "interval": 8, "loop": false, "shrinkPhotos": true, "convertVideos": true, "port": 47830,
 "repeat"?: "show|item", "times"?: 1 /* 3: 0 until stopped */}
{"cmd": "pause"} {"cmd": "resume"} {"cmd": "seek", "position": 30} {"cmd": "subtitles", "on": false}
{"cmd": "next"} {"cmd": "previous"} {"cmd": "jump", "index": 3} {"cmd": "slideshow", "interval": 0}
{"cmd": "edit", "items": [{"path": "…"} | {"url": "…"}, …], "index": 0}  // 3: replaces the running queue
{"cmd": "repeat", "repeat": "show|item|", "times": 0}           // 3: for the running queue
{"cmd": "move", "device": "<id>"}                              // the same cast on another device
{"cmd": "thumbnail", "path": "/abs/video.mp4", "size": 256}    // a song's thumbnail is its cover
{"cmd": "playlist", "path": "/abs/list.m3u8"}                  // .m3u, .m3u8, .pls
{"cmd": "stop"}
{"cmd": "debug", "on": true}                                   // 4: detailed logging in serve.log
{"cmd": "volume", "level": 0.4}                                // receiver volume, where supported
```

Queue items and `play` take optional metadata (protocol 2): `title`, `artist`, `album`, and `art`, which is an http(s) link or the absolute path of a cover image.
The device shows it, and the session reports it instead of the file name or link.
The tags of a song file fill in whatever isn't given.
A playlist file in `items` is expanded in place.

`edit` (protocol 3) replaces the queue of a running cast, for example when a show is edited while it plays.
Items that were already in the queue keep what was prepared for them.
If the item at `index` is the one playing, it keeps playing. Otherwise the device switches to the item at `index`.

`repeat` (protocol 3) sets what plays again when it ends on its own: the whole queue (`show`) or the current item (`item`), either `times` more times or until stopped with `times` 0.
An empty `repeat` turns it off.
`loop: true` is the same as `show` until stopped.
Next and previous always move on.

## Events

```jsonc
{"event": "state", "devices": [{"id", "name", "model", "protocol": "chromecast|airplay|dlna|sonos" /* 9: the last two */, "protocols": […],
   "speakers"?: 2 /* 9: in a Sonos group, a stereo pair counts as one */}],
 "noCast": ["Smart TV"],  // 4: Android TVs on the network with Cast turned off or missing
 "session": null | {"kind": "mirror|media", "device", "name",
   "phase": "starting|authorizing|pairing|converting|casting", "since", "volume", "canVolume",
   "owner"?: {"id": "dplayer", "name": "Dux Player"},   // 2: the client that started it, after its hello
   "protocol"?: "airplay", "credential"?: "pin|password" /* while pairing */,
   // media only:
   "title", "progress", "playerState", "position", "positionAt", "duration", "rate",
   "subtitles", "subtitlesOn", "index", "interval", "paused", "loop", "repeat", "times" /* 3 */,
   "queue": [{"source" /* 3: path or link */, "title", "artist", "album", "art"? /* links only */, "kind": "image|video|audio|link|youtube",
              "status": "waiting|preparing|ready|failed", "progress", "error"?, "feature"?, "missing"?, "deps"? /* 6 */}]}}
{"event": "check", "protocol": 9, "version": "0.2.0", "distro": "arch|debian|fedora|opensuse|nixos|other" /* 5: nixos */,
 "encoder"?: "vaapi|nvenc|cpu" /* 8: what mirroring encodes with, left out when nothing works */,
 "missing": [required ids], "deps": [{"id", "package", "required", "present", "features": […], "manual"?, "hint"?,
   "installed"?: true, "reason"?: "intelDriver|nvidiaDriver|nvidiaEncoder|noEncoder" /* 8: the NVIDIA ones */, "driver"? /* 6: see below */}]}
{"event": "restoreToken", "token": "…"}                      // keep it for the next mirroring start
{"event": "thumbnail", "path": "…", "file": "~/.cache/dms/cast/thumbs/<hash>.jpg" | ""}
{"event": "playlist", "path": "…", "items": [{"path"?, "url"?, "title"?}]}
{"event": "error", "code": "…", "detail": "…", "feature"?: "mirroring", "missing"?: ["gst-plugin-va"],
 "deps"?: [{"id": "gst-plugin-va", "installed": true, "reason": "…", "driver"?: "…"}] /* 6 */,
 "pipewire"?: "1.0.5" /* 7: a running screen cast failed on a PipeWire older than 1.6 */}
{"event": "warning", "code": "soundOnBoth", "feature": "tvOnlySound", "missing": ["pipewire"]}
{"event": "warning", "code": "airplaySound"}                 // AirPlay sound stays on this computer
```

`detail` is English text for logs. Clients show their own text for each `code`: `airplayFailed`, `airplayNoMedia`, `authorizationTimeout`, `avahi`, `busy`, `deviceLost`, `deviceNotFound`, `encoderMissing`, `launchRefused`, `loadFailed`, `missingDependency`, `pipelineFailed`, `portalDenied`, `portInUse`, `receiverStopped`, `serverUnreachable`, `unsupportedFile`, `unsupportedLink`, `youtubeFailed`, `youtubeInQueue`.

## Encoders

Mirroring to a Chromecast encodes with VA-API, else with NVENC on NVIDIA GPUs, else on the CPU.
`encoder` in `check` (protocol 8) says which of them a cast with the codec `auto` uses.
Converting a video can use another one, for example where VA-API has no HEVC encoder.
NVENC is not started for `check`, so `nvenc` can still turn into `cpu` after the first cast.
After a failed test, `check` reports the failure until a cast or conversion tests NVENC again.

Two packages in `check` stand for the encoders:

- `gst-plugin-va`: encoding on the GPU, with VA-API or NVENC.
- `gst-plugins-ugly`: encoding on the CPU. Its `package` can have another name, because OpenH264 works too. It is only listed when no GPU encodes and no package would change that, or when the CPU is what encodes.

| Situation | `encoder` | `gst-plugin-va` | `gst-plugins-ugly` |
|---|---|---|---|
| A GPU encodes | `vaapi` or `nvenc` | present | not listed |
| The CPU encodes, and installing `gst-plugin-va` or its `driver` would enable the GPU | `cpu` | not present, not required | present |
| The CPU encodes, and no package enables the GPU | `cpu` | present, with a `reason` | present |
| Nothing encodes, and installing `gst-plugin-va` or its `driver` would enable the GPU | left out | not present, required | not listed |
| Nothing encodes, and no package enables the GPU | left out | not present, not required, with a `reason` | not present, required |

`gst-plugins-base-gl` stands for the OpenGL elements of GStreamer.
It is only listed when they are missing and NVENC or the CPU encodes or would have to, and it is never required.
Without them mirroring needs more CPU time, and on niri it does not work.

## Installed but not usable

GStreamer only offers a GPU encoder when the driver of the GPU can encode, so `gst-plugin-va` can be installed and still be of no use.
It then carries `installed: true` and a `reason` in `check`, even where it counts as present because the CPU encodes.
The `deps` of a `missingDependency` error or queue entry have both too when `gst-plugin-va` is in `missing`:

| `reason` | Meaning |
|---|---|
| `intelDriver` | There is an Intel GPU and Intel's VA-API driver is not installed. `driver` is its package name, and is left out where the distribution's own repositories have no driver that encodes (Fedora). The `hint` then has the fix |
| `nvidiaDriver` | 8: NVIDIA's driver is not running, or one of its libraries `libcuda.so.1` and `libnvidia-encode.so.1` is missing. The log names which. There is no `driver`, because the package name depends on the distribution and its version |
| `nvidiaEncoder` | 8: NVIDIA's driver is there, but GStreamer offers no NVENC encoder or the encoder failed its test. The GPU can lack NVENC, or the driver was updated without a restart |
| `noEncoder` | No VA-API driver offers an H.264 or HEVC encoder. A `hint` can still name a fuller driver |
| `nvidiaOnly` | Only sent by protocols 6 and 7, which did not support NVIDIA GPUs |

Later versions can add reasons, so treat an unknown one like `noEncoder`.
A missing package has none of these fields.
With only NVIDIA GPUs, `installed` is about the GStreamer plugin for NVENC, because `gst-plugin-va` does not help them.
Without any GPU it is always sent, with the reason `noEncoder`, because no package helps there.
The `packmanVA` hint is only sent with an AMD GPU, or when the vendor of the GPU could not be determined.
`check` looks again for packages and drivers installed while the helper runs, and a feature looks again before it fails with `missingDependency`.
A removed one is noticed after a restart.
Neither can look while the helper is using GStreamer, such as during a cast, and once the helper has used the va plugin, a driver installed after that is also only noticed after a restart.

## Behavior

- Dependencies: none are needed to start. Each feature checks its packages when it is used and fails with `missingDependency`, naming the missing ones. The features are `discovery`, `mirroring`, `sound`, `tvOnlySound`, `files`, `mkv`, `convert`, `photos`, `heic`, `thumbnails` and `airplay`. Without Avahi, every search sends `missingDependency` for `discovery`, but still finds DLNA and Sonos devices.
- Sound: `audio` in `start` is `tv` when left out. `tv` plays it on the cast device only, `both` there and on this computer, `local` on this computer only. Over AirPlay the sound always stays on this computer, and `tv` or `both` get the `airplaySound` warning.
- Queue: a single `play` is a queue with one item. The current item and the next video or next two photos are prepared ahead (served, remuxed, converted, shrunk). Photos advance on the interval, everything else when it ends. A YouTube link plays on its own, in the YouTube app of the device.
- Starting: `start`, `play` and `queue` are accepted while the last cast is still ending, and wait for it (protocol 9). If it hasn't ended after about 6 seconds, `busy` comes then, and `session` shows the last cast again until it is over. A cast that was stopped or replaced sends no more errors.
- Waiting: until its device is found and the last cast is over, a cast has only `device`, `phase`, `since` and `owner` in `session`. A moved one has the fields of its `kind` instead, with its queue and `index`. Commands for the queue are kept until the cast begins, `volume` is not (protocol 9).
- Moving: `move` also works while a cast is still starting, and keeps AirPlay if `start` asked for it (protocol 9). A paused item or slideshow stays paused on the new device, at its position (protocol 9). The dialog to pick what to share can come up again after a move, if the portal gave no restore token.
- Devices: `start` needs `chromecast` or `airplay` in the `protocols` of a device, `play` and `queue` need `chromecast`, `dlna` or `sonos`. The device of a cast stays listed until the cast ends, also with `discover` off.
- TVs with Chromecast: a TV with Chromecast and AirPlay is one device and keeps its Chromecast id. On such a TV, mirroring uses Chromecast unless `protocol` asks for AirPlay, and files, links and shows always use Chromecast. DLNA on such a TV is not listed. The AirPlay and DLNA ids of the TV work in commands too while both are found (protocol 9).
- Links: a Chromecast opens links itself, except those on this computer (`localhost`, `127.0.0.0/8`, `::1`), which the helper passes on (protocol 9). Such a link fails with `unsupportedLink` if it is a playlist or a segmented stream (HLS, DASH). A link without a `title` is named after its file, or else its server, because the rest can hold a login.
- Ports: without a `port`, a cast serves on 47830, or on a random port if that is taken (protocol 9, always random before). A `port` that is taken fails with `portInUse`, unless only covers need it.
- Preparing: once the media app runs, `playerState` is `BUFFERING` while an item is prepared or loaded, also if the one before is paused or over. `paused` still says whether playback is paused. If it can't be played, the video or song before it is stopped and `playerState` is `IDLE` until the next one is prepared or loaded (protocol 9). A `pause` in that time is for the next one.
- Pausing: `paused` also changes when somebody pauses or resumes on the device (protocol 9).
- Position: the receiver only reports it when it changes. While playing, count on from `positionAt`.
- MPRIS: a cast shows up as `org.mpris.MediaPlayer2.cast`. File playback supports play, pause, next, previous and seek. For mirroring, pause and stop end the cast.
- Debugging: `CAST_DEBUG=1` logs every Cast message, every command to a DLNA or Sonos device and every HTTP request, without the links in them. The shared helper logs to `~/.cache/dms/cast/serve.log`.

## DLNA and Sonos

These devices came with protocol 9.
They take `play`, `queue` and every command for a running queue except `subtitles`.

Devices:

- Mirroring: `start` fails with `launchRefused`, unless the device also has AirPlay. Moving a mirroring cast to such a device fails the same way, and the cast keeps running where it is.
- Sonos: a group of speakers is one device with the names of its rooms, and its volume is that of the group. A speaker on its own has `speakers` 1. The field is missing if a speaker doesn't tell its group.
- Search: the answers come in on UDP port 47831, or on a random port if that is taken, which a firewall may block.

A TV with AirPlay and DLNA, but no Chromecast, is one device:

- It keeps its AirPlay id, its `protocol` is `dlna` and its `protocols` are `["airplay", "dlna"]`. Mirroring goes over AirPlay, files, links and queues go over DLNA.
- While only one of the two is found, `protocol` and `protocols` name only that one. The id stays the same, unless the TV has a new address and only DLNA is found there. Then it is `dlna:…` until AirPlay is found too.
- Commands take either id. `session.device` is the id that was asked for until the cast begins, and can then change to the other id of the same TV. During a cast, the device in the list has the id of the session.
- A cast waits up to 6 seconds for the one it needs. It doesn't wait if the TV was listed that long and never with both.
- Mirroring that is moved to it while only DLNA is found goes on until AirPlay is found too. Without AirPlay the move fails with `launchRefused`. A later `move` or `stop` replaces a move that still waits.
- The two are matched by their address. If they have different ones, such as for cable and Wi-Fi, the TV is listed twice.

Links:

- The device never gets the link itself. The helper fetches it and serves it to the device, so the computer has to stay awake for the whole cast. When the cast ends, nothing is served any more.
- `loadFailed`: the server of the link can't be reached, refuses, or doesn't answer within 30 seconds. SHOUTcast 1 stations fail this way too.
- `unsupportedLink`: a YouTube link, a segmented stream (HLS, DASH) or a playlist, such as PLS or XSPF, whatever type it is sent as.
- A radio station with `icy-` headers starts at once. If the device doesn't play its format, it fails with `unsupportedLink`.
- Any other song without a stated length is downloaded before it plays. If it isn't complete after 30 seconds, it is taken for a live stream and passed on. That can take up to 3 minutes if a lot arrives. If the device doesn't play the format of such a stream, it fails with `loadFailed` after about 3 minutes.

Formats:

- A song in a format the device doesn't list is converted to FLAC, MP3 or WAV before it plays, and downloaded first if it is a link. A Sonos speaker also gets songs above 48 kHz or with more than two channels converted.
- A song that the device lists but doesn't play is converted once and tried again. The `status` of its queue entry goes back to `waiting` for that.
- A song that is too long to convert into the free space fails with `unsupportedFile`. A link that is too large to download fails with `loadFailed`.
- Video files are converted like for a Chromecast, but MKV stays as it is if the device lists it. Videos and photos in a format the device doesn't list fail with `unsupportedFile`.
- A device that doesn't say what it plays gets everything a Chromecast would get.

Playback:

- While an item is prepared, `phase` is `converting` and `playerState` is `BUFFERING`. `duration` is 0, and so is `position`, unless the item starts later than at its beginning.
- A photo is `PLAYING`, or `PAUSED` while the slideshow is held.
- A device has 30 seconds to start an item, or 60 while it says that it is loading. After that a song is converted, if it wasn't yet, and anything else fails with `loadFailed`.
- A slow device can take seconds to follow a command. Commands sent meanwhile are merged, so several `next` become one step. `index` shows the item they lead to at once, with `playerState` `BUFFERING`. `stop` and `volume` don't wait.
- A `pause` or `seek` that the device can't follow yet, because an item is loading or the network is gone, is carried out later.
- If somebody stops the playback on the device or plays something else there, the cast ends with `receiverStopped`. If the device doesn't answer for 30 to 36 seconds, it ends with `deviceLost`, and sooner if nothing has played yet.
