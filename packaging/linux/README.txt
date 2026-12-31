gpurun client for Linux, installed for your user only (rootless install).

FILES (rootless install)
  ~/.local/share/gpurun/bin/gpurun                   the client (also: gpurun submit/jobs/workers ...)
  ~/.local/share/gpurun/bin/gpurun-client-launcher   what systemd --user runs: reads client.conf, execs gpurun client
  ~/.local/share/gpurun/bin/gpurun-service           start/stop/status/logs/configure/uninstall
  ~/.local/share/gpurun/share/                       systemd unit templates, client.conf.example, instructions
  ~/.config/gpurun/client.conf                       your settings (never overwritten by upgrades)
  ~/.config/gpurun/worker.token                      the worker token (mode 600), if you made one with configure
  ~/.config/gpurun/submit.token, view.token          rootless server tokens (mode 600, with --server)
  ~/.config/gpurun/server-info.txt                   server tokens/IPs/URLs/configure command (mode 600, with --server)
  ~/.config/systemd/user/org.gpurun.client.service   the client service definition (rendered with absolute paths)
  ~/.config/systemd/user/org.gpurun.server.service   the server service definition (with --server)
  ~/.local/state/gpurun/                             client.out.log, client.err.log, server.out.log, server.err.log
  ~/.local/share/gpurun/server                       rootless server data dir (or $XDG_DATA_HOME/gpurun/server)
  ~/.gpurun/worker                                   worker id, blob cache, job staging (kept on upgrade/uninstall)
  ~/.local/bin/gpurun, gpurun-service                symlinks (add ~/.local/bin to PATH to use them)

ROOTLESS SERVER (optional, no root)
  ./gpurun-install --server gpurun_<version>_<arch>.deb
  The server listens on all interfaces (:7070 gRPC, :8080 dashboard, plaintext with token auth)
  and a local CPU worker is configured for 127.0.0.1:7070 with half the online cores
  (minimum 1), GPU_SLOTS=none. Tokens, detected host address(es), dashboard URL and a
  `gpurun-service configure --server HOST:7070 --insecure --token-stdin` command for other
  machines are printed and saved to ~/.config/gpurun/server-info.txt (mode 600). Existing token
  values are kept on upgrade (mode repaired to 600 if needed). A valid existing client.conf is
  kept; an unset skeleton is replaced with the local CPU worker config; an invalid config is
  kept with a warning and the local worker is not started. Check the server with:
    systemctl --user status org.gpurun.server.service
    systemctl --user status org.gpurun.client.service

  SECURITY: the server is plaintext (no TLS). Tokens and traffic are exposed on the network;
  use only on a trusted LAN/VPN (or loopback), never on untrusted networks. Remote workers must
  explicitly opt in with `--insecure` (the printed command does).

FILES (system install with apt)
  /usr/bin/gpurun, gpurun-client-launcher, gpurun-service
  /usr/share/gpurun/                                 client.conf.example, README.txt, client/server unit templates
  /usr/share/doc/gpurun/                             copyright and README
  Per-user config, token, logs, unit and ~/.gpurun/worker live in the same home paths as above.

FIRST SETUP (a new install is NOT running until you configure it)
  gpurun-service configure --server HOST:PORT --token-stdin        # paste the token, Return, Ctrl-D
  gpurun-service start
  gpurun-service status

  Private CA:      add  --ca /path/ca.pem
  Plaintext server: add --insecure (loopback or trusted LAN/VPN only; tokens/traffic exposed)
  Test, loopback:  --server 127.0.0.1:7070 --insecure --no-token
  More settings:   edit client.conf (every key is documented in it), then: gpurun-service restart

DAY TO DAY
  gpurun-service status | start | stop | restart | logs -f | rotate
  systemctl --user status org.gpurun.client.service
  The service starts at login while you are logged in (it does not run before login; lingering needs root).

UPGRADE
  Rootless: run ./gpurun-install with the new .deb again, or replace the program files and run
  `gpurun-service _install-unit`. Program files and units are replaced, active configured
  client/server services are restarted (inactive server units stay stopped), and config/token/
  server data/worker data are kept.
  System:   sudo apt install ./gpurun_<version>_<arch>.deb (or sudo apt remove gpurun).

UNINSTALL
  gpurun-service uninstall            removes the client and server user units, symlinks and rootless
                                      program files; keeps config, tokens, server-info, logs and data
  gpurun-service uninstall --purge    also removes config, worker/submit/view tokens, server-info.txt,
                                      logs, server data and ~/.gpurun/worker (asks first; --yes skips prompt)
  System install: gpurun-service uninstall only removes your per-user unit; remove the package with:
  sudo apt remove gpurun (add --purge to also remove system config, though per-user data stays until
  `gpurun-service uninstall --purge`).
