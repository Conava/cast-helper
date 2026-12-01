{
  config,
  pkgs,
  lib,
  ...
}:

let
  cfg = config.services.cast-helper;
in
{
  options = {
    services.cast-helper = {
      enable = lib.mkEnableOption "cast-helper shared helper service";

      package = lib.mkOption {
        type = lib.types.package;
        default = pkgs.cast-helper;
        defaultText = lib.literalExpression "pkgs.cast-helper";
        description = "The cast-helper package to run.";
      };

      user = lib.mkOption {
        type = lib.types.str;
        default = "cast-helper";
        description = "User account under which cast-helper runs.";
      };

      group = lib.mkOption {
        type = lib.types.str;
        default = "cast-helper";
        description = "Group associated with the cast-helper user.";
      };
    };
  };

  config = lib.mkIf cfg.enable {
    # Ensure Avahi daemon is running for device discovery.
    services.avahi.daemon.enable = true;

    # System packages so cast-helper's binaries are on PATH and libraries
    # like GStreamer and PipeWire are discoverable at runtime.
    environment.systemPackages = with pkgs; [
      cfg.package
      avahi
      gst-plugins-base
      gst-plugins-good
      gst-plugins-bad
      gst-libav
      pipewire
      libheif
    ];

    # Users and groups for the cast-helper socket ownership.
    users.groups.cast-helper = { };
    users.users.cast-helper = {
      isSystemUser = true;
      group = "cast-helper";
      description = "cast-helper shared helper";
    };

    systemd.services.cast-helper = {
      description = "cast-helper shared helper for Linux-to-Chromecast/AirPlay casting";
      wantedBy = [ "multi-user.target" ];
      after = [
        "network.target"
        "avahi-daemon.service"
      ];
      requires = [ "avahi-daemon.service" ];

      serviceConfig = {
        ExecStart = lib.getExe cfg.package + " serve";
        RuntimeDirectory = "cast-helper";
        StateDirectory = "cast-helper";
        CacheDirectory = "cast-helper";
        LogsDirectory = "cast-helper";
        User = cfg.user;
        Group = cfg.group;
        # Runtime directory is world-writable by default, which is what
        # $XDG_RUNTIME_DIR expects. Keep it accessible to all users.
        RuntimeDirectoryMode = "0777";
        # No network namespace — cast-helper talks to devices on the local net.
        PrivateNetwork = false;
      };
    };
  };
}
