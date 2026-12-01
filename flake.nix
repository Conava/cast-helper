{
  description = "cast-helper: cast Linux desktop to Chromecast and AirPlay devices";

  inputs = {
    nixpkgs.url = "nixpkgs/nixos-unstable";
    systems.url = "github:nix-systems/default";
    flake-parts.url = "github:hercules-ci/flake-parts";
    devshell.url = "github:numtide/devshell";
    treefmt-nix.url = "github:numtide/treefmt-nix";
  };

  outputs =
    inputs@{
      self,
      nixpkgs,
      systems,
      flake-parts,
      devshell,
      treefmt-nix,
      ...
    }:
    let
      inherit (nixpkgs) lib;
    in
    flake-parts.lib.mkFlake { inherit inputs; } {
      systems = import systems;
      imports = [
        treefmt-nix.flakeModule
        devshell.flakeModule
      ];
      perSystem =
        { config, pkgs, ... }:
        let
          pkg = pkgs.buildGoModule {
            pname = "cast-helper";
            version = "0.2.1";
            src = lib.cleanSource ./.;
            # Use go.mod directly, don't rely on vendor directory
            mod = "mod";
            vendorHash = "sha256-JdnJBwV2DHo/1EZ5v6bxC1JK/5PUIZeRmjroMnZrQoQ=";
            buildFlags = [ "-ldflags=-s -w" ];
            nativeBuildInputs = [ pkgs.git ];
            # CGO_ENABLED=0 is set via the shell env when building
          };
          # GStreamer packages are under gst_all_1 in nixpkgs
          gst = pkgs.gst_all_1;
          tests = pkgs.writeShellApplication {
            name = "go-tests";
            text = ''
              export PATH=${pkgs.go}/bin:$PATH
              cd ${pkg.src}
              CGO_ENABLED=0 go test ./...
            '';
          };
        in
        {
          packages = {
            default = pkg;
            cast-helper = pkg;
          };

          checks = {
            inherit pkg;
            tests = tests;
            fmt = config.treefmt.build.wrapper;
          };

          devShells.default = pkgs.mkShell {
            name = "cast-helper";
            nativeBuildInputs = with pkgs; [
              go
              git
            ];
            buildInputs = with pkgs; [
              avahi
              gst.gst-plugins-base
              gst.gst-plugins-good
              gst.gst-plugins-bad
              gst.gst-libav
              pipewire
              libheif
            ];
            shellHook = ''
              echo "{bold}{14}🚀 Entering cast-helper dev shell{reset}"
              echo "Run {bold}menu{reset} to list available commands."
            '';
          };

          treefmt = {
            projectRootFile = "flake.nix";
            programs.nixfmt.enable = true;
            programs.gofmt.enable = true;
            programs.shfmt.enable = true;
          };
        };
    };
}
