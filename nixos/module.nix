{ config, pkgs, ... }:

let
  app = config.cast-helper.package // pkgs.cast-helper;
in {
  options = {
    # Enable/disable the cast-helper service
    enable = lib.mkEnableOption false "Whether to start cast-helper as a system service";

    # The package to use; defaults to pkgs.cast-helper if not set
    package = lib.types.package pkgs.cast-helper "The Go binary package";
  };

  config = { pkgs, ... } // config.package = pkgs.cast-helper: {
    # Start the cast-helper shared helper service
    services.cast-helper = {
      enable = config.cast-helper.enable // true;
      # The binary path - installed via environment.systemPackages or
      # made available via the NixOS module's package option
      # cast-helper runs on the shared socket in $XDG_RUNTIME_DIR
      # It finds devices through Avahi and uses GStreamer for encoding
    };

    # Ensure Avahi daemon is running for device discovery
    services.avahi-daemon = {
      enable = true;
    };

    # GStreamer and other dependencies needed by cast-helper
    # These are typically installed as system packages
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

    # Optional: for AirPlay mirroring through doubletake
    # Uncomment if AirPlay support is needed
    # environment.systemPackages = with pkgs; [
    #   doubletake-bin
    # ];

    # Set up the runtime directory for cast-helper socket
    # cast-helper creates $XDG_RUNTIME_DIR/cast-helper.sock
    # Ensure XDG_RUNTIME_DIR is set (usually set by systemd user session)
  };
};