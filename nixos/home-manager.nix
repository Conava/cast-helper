{ config, pkgs, ... }:

let
  app = config.cast-helper.package // pkgs.cast-helper;
in {
  options = {
    enable = lib.mkEnableOption false "Whether to configure cast-helper for home-manager";

    package = lib.types.package pkgs.cast-helper "The Go binary package";
  };

  config = { pkgs, ... } // config.package = pkgs.cast-helper: {
    # User-level configuration for cast-helper
    # This module provides home-manager integration

    # Environment variables used by cast-helper
    home.sessionVariables = {
      # Add any env vars cast-helper needs here
    };

    # User service for cast-helper (runs in user session)
    # The shared helper socket is in $XDG_RUNTIME_DIR
    # cast-helper serve runs on a socket in user's XDG_RUNTIME_DIR
    # User can attach to it with `cast-helper attach`
    users.user.<username>.services.cast-helper = {
      enable = true;
      # The binary is available in the user's environment
      # cast-helper attach connects stdin/stdout to the shared helper
    };

    # Ensure pulseaudio or pipewire is available for sound
    # This depends on whether sound-on-TV or sound-on-computer is desired
    # audio.services = ...;
  };
};