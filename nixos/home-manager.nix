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
      enable = lib.mkEnableOption "cast-helper shared helper";

      package = lib.mkOption {
        type = lib.types.package;
        default = pkgs.cast-helper;
        defaultText = lib.literalExpression "pkgs.cast-helper";
        description = "The cast-helper package to run.";
      };
    };
  };

  config = lib.mkIf cfg.enable {
    # Ensure the binaries and GStreamer/PipeWire plugins are discoverable at runtime.
    environment.systemPackages = [ cfg.package ];

    # The helper owns a socket in $XDG_RUNTIME_DIR; run it from a private
    # systemd transient scope so every session picks it up without extra setup.
    systemd.user.services.cast-helper = {
      description = "cast-helper shared helper";
      wantedBy = [ "default.target" ];
      after = [ "graphical-session.target" ];
      wants = [ "graphical-session.target" ];

      serviceConfig = {
        ExecStart = "${lib.getExe cfg.package} serve";
        RuntimeDirectory = "cast-helper";
        User = "%u";
        # Inherit display variables set by the session manager.
      };
    };
  };
}
