# doubletake: the AirPlay sender cast-helper mirrors through. GPL, not in
# nixpkgs, so this uses the prebuilt release tarball.
{
  lib,
  stdenv,
  fetchurl,
  makeWrapper,
  gst_all_1,
  pulseaudio,
}:

let
  version = "0.7.0";
  arch =
    if stdenv.hostPlatform.isx86_64 then
      "x86_64"
    else if stdenv.hostPlatform.isAarch64 then
      "arm64"
    else
      throw "doubletake: unsupported architecture ${stdenv.hostPlatform.system}";
  hashes = {
    x86_64 = "sha256-xjfRaChFWiEUaRFN4668DDLQdAA492U0j4EjEC1NSbw=";
    # Build once on aarch64 and replace with the hash Nix reports.
    arm64 = lib.fakeHash;
  };
in
stdenv.mkDerivation {
  pname = "doubletake";
  inherit version;

  src = fetchurl {
    url = "https://github.com/omarroth/doubletake/releases/download/v${version}/doubletake-v${version}-linux-${arch}.tar.gz";
    hash = hashes.${arch};
  };
  sourceRoot = ".";

  nativeBuildInputs = [ makeWrapper ];

  # autoPatchelf and patchelf's rpath shrinking corrupt this binary, so it
  # is left alone and wrapped with the libraries it loads at run time.
  dontPatchELF = true;
  dontStrip = true;

  installPhase = ''
    install -Dm755 usr/bin/doubletake $out/libexec/doubletake
    makeWrapper $out/libexec/doubletake $out/bin/doubletake \
      --prefix LD_LIBRARY_PATH : ${
        lib.makeLibraryPath [
          gst_all_1.gstreamer
          gst_all_1.gst-plugins-base
        ]
      } \
      --prefix PATH : ${
        lib.makeBinPath [
          gst_all_1.gstreamer # gst-launch-1.0
          pulseaudio # pactl
        ]
      }
  '';

  meta = {
    description = "AirPlay 2 screen sender";
    homepage = "https://github.com/omarroth/doubletake";
    license = lib.licenses.gpl3Plus;
    platforms = [
      "x86_64-linux"
      "aarch64-linux"
    ];
    mainProgram = "doubletake";
  };
}
