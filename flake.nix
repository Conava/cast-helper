{
  description = "cast-helper: cast Linux desktop to Chromecast and AirPlay devices";

  inputs = {
    nixpkgs.url = "nixpkgs-unstable";
    gonix.url = "github.com/Conava/gonix";
    gonix.inputs.nixpkgs = "nixpkgs-unstable";
  };

  outputs = { nixpkgs, gonix }@ inputs: let
    system = "x86_64-linux";
  in {
    nixosConfigurations = {}; // populated per-host

    devShells = {
      default = gonix.devShell {
        inherit nixpkgs;
        # Use the project's go.mod/go.sum for dependency resolution
        # and add tools needed for development
        buildInputs = with nixpkgs.devShells.default; [
          go
        ];
        # Add any dev-only tools here
      };
    };

    packages = {
      cast-helper = gonix.package {
        inherit nixpkgs;
        # The Go project's entrypoint is `cast-helper` binary
        # gonix will read go.mod/go.sum and produce a derivation
        # that builds the binary
        modPath = ./;
        # gonix will determine the binary name from the module path
        # and produce a derivation that builds `cast-helper`
      };
    };

    checks = {
      cast-helper = gonix.checks {
        inherit nixpkgs;
        # Headless test suite - gonix will figure out how to run tests
        # from the Go test suite
        # We specify the go test command
        tests = [ "go_test" ];
        # gonix will use `go test ./...` to run tests
      };
    };

    # NixOS module for declarative service configuration
    nixosModules = {
      cast-helper = gonix.nixosModule {
        inherit nixpkgs;
        # The service binary will be installed via environment.systemPackages
        # Configuration can be customized per-option
        package = self;
        # Default options - users can override in configuration.nix
        options = {
          enable = lib.mkEnableOption false "Whether to start cast-helper as a system service";
          # The package to use (defaults to pkgs.cast-helper)
          package = lib.types.package self "The Go binary package";
        };
        config = { pkgs, ...}: {
          # Start the cast-helper shared helper service
          services.cast-helper = {
            enable = config.cast-helper.enable // true;
            # The binary is installed as a system package
            # It runs as a shared helper on a socket in $XDG_RUNTIME_DIR
            # Configuration via environment variables
            # Environment variables can be set here if needed
          };
          # Ensure Avahi daemon is running for device discovery
          services.avahi-daemon = {
            enable = true;
          };
          # GStreamer and other dependencies needed by cast-helper
          environment.systemPackages = with pkgs; [
            # Core dependencies
            avahi
            # GStreamer base
            gst-plugins-base
            gst-plugins-good
            # Additional plugins
            gst-plugins-bad
            gst-libav
            # Pipewire for sound
            pipewire
            # HEIC support
            libheif
          ];
        };
      };
    };

    # Home-manager module for user-level configuration
    homeManagerModules = {
      cast-helper = gonix.homeManagerModule {
        inherit nixpkgs;
        # Home-manager module for cast-helper user settings
        # Can configure environment variables, user services, etc.
        options = {
          enable = lib.mkEnableOption false "Whether to configure cast-helper for home-manager";
          package = lib.types.package self "The Go binary package";
        };
        config = { pkgs, ...}: {
          # User-level configuration goes here
          # e.g., session variables, user services
          home.sessionVariables = {
            # Add any env vars cast-helper needs here
          };
          # User service for cast-helper (runs in user session)
          # The shared helper socket is in $XDG_RUNTIME_DIR
          users.user.default.services.cast-helper = {
            enable = true;
            # cast-helper attach connects stdin/stdout to the shared helper
          };
        };
      };
    };
  };
}