{
  description = "cast-helper: cast Linux desktop to Chromecast and AirPlay devices, and media to DLNA and Sonos devices";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      nixosModules.default = ./nix/module.nix;

      overlays.default = final: _prev: {
        cast-helper = final.callPackage ./nix/package.nix { };
        doubletake = final.callPackage ./nix/doubletake.nix { };
      };

      packages = forAllSystems (pkgs: rec {
        default = cast-helper;
        cast-helper = pkgs.callPackage ./nix/package.nix { };
        doubletake = pkgs.callPackage ./nix/doubletake.nix { };
      });

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          inputsFrom = [ self.packages.${pkgs.stdenv.hostPlatform.system}.default ];
          packages = [ pkgs.go ];
        };
      });

      formatter = forAllSystems (pkgs: pkgs.nixfmt);
    };
}
