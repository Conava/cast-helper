{
  lib,
  buildGoModule,
  makeWrapper,
  callPackage,
  gst_all_1,
  pipewire,
  pulseaudio,
  libheif,
  withAirPlay ? true,
  doubletake ? callPackage ./doubletake.nix { },
}:

let
  gst = gst_all_1;
  plugins = [
    gst.gstreamer
    gst.gst-plugins-base
    gst.gst-plugins-good
    gst.gst-plugins-bad
    gst.gst-libav
    pipewire
  ];
in
buildGoModule {
  pname = "cast-helper";
  version = builtins.head (
    builtins.match ".*\nconst version = \"([^\"]+)\"\n.*" (builtins.readFile ../main.go)
  );

  src = lib.cleanSource ./..;
  vendorHash = "sha256-JdnJBwV2DHo/1EZ5v6bxC1JK/5PUIZeRmjroMnZrQoQ=";

  env.CGO_ENABLED = "0";
  ldflags = [
    "-s"
    "-w"
  ];
  # The tests need GStreamer and a network.
  doCheck = false;

  nativeBuildInputs = [ makeWrapper ];

  # GStreamer is loaded at run time (purego), so the binary needs to find its
  # libraries and plugins, and the tools it calls, without help from the system.
  # NVIDIA's libraries come with the system's driver, so they are searched last.
  postInstall = ''
    wrapProgram $out/bin/cast-helper \
      --prefix LD_LIBRARY_PATH : ${
        lib.makeLibraryPath [
          gst.gstreamer
          gst.gst-plugins-base
        ]
      } \
      --suffix LD_LIBRARY_PATH : /run/opengl-driver/lib \
      --prefix GST_PLUGIN_SYSTEM_PATH_1_0 : ${lib.makeSearchPathOutput "lib" "lib/gstreamer-1.0" plugins} \
      --prefix PATH : ${
        lib.makeBinPath (
          [
            gst.gstreamer
            pipewire
            pulseaudio
            libheif
          ]
          ++ lib.optional withAirPlay doubletake
        )
      }
  '';

  meta = {
    description = "Cast a Linux desktop to Chromecast and AirPlay devices, and media to DLNA and Sonos devices";
    homepage = "https://github.com/Conava/cast-helper";
    license = lib.licenses.mit;
    platforms = [
      "x86_64-linux"
      "aarch64-linux"
    ];
    mainProgram = "cast-helper";
  };
}
