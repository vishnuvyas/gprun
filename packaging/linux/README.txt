gpurun client and server for Linux (system .deb or rootless install).

SYSTEM INSTALL WITH APT (server + local CPU worker by default)
  sudo apt install ./gpurun_<version>_<arch>.deb
  The package creates the gpurun system user/group, /etc/gpurun and /var/lib/gpurun, and
  automatically sets up a server plus a local CPU-only worker:
    /etc/gpurun/worker.token, submit.token, view.token   mode 600, owner gpurun (kept on upgrade)
    /etc/gpurun/client.conf                              local CPU worker config (mode 600)
    /etc/gpurun/server-info.txt                          tokens/addresses/URLs/commands (mode 600)
    /var/lib/gpurun/{server,worker}                      server and worker data (kept on remove)
  Local worker config: SERVER=127.0.0.1:7070, INSECURE=1, NAME=local-cpu,
  TOKEN_FILE=/etc/gpurun/worker.token, GPU_SLOTS=none, CPU_SLOTS=<half online cores, min 1>,
  WORK_DIR=/var/lib/gpurun/worker, LOG_LEVEL=info. Existing tokens, client.conf and data are
  preserved on upgrades (a permissive token mode is repaired to 600).
  The package enables and starts gpurun-server.service and gpurun-worker.service when systemd
  is running; in containers/chroots without systemd it prints how to enable them later and does
  not fail apt. It prints the worker/submit/view tokens, detected host address(es),
  server/dashboard URLs and a ready-to-copy command for other machines:
    gpurun-service configure --server HOST:7070 --insecure --token-stdin
  The same summary is saved to /etc/gpurun/server-info.txt (read it with sudo).

  The server listens on all interfaces: gRPC :7070, dashboard :8080, plaintext with token auth
  (--allow-plaintext). SECURITY: there is no TLS; tokens and traffic are exposed on the network.
  Use only on a trusted LAN/VPN/Tailscale network, never on untrusted networks. Remote workers
  must explicitly opt in with --insecure. No firewall rules are installed.

  Manage the system services:
    systemctl status gpurun-server gpurun-worker
    journalctl -u gpurun-server -u gpurun-worker
    sudo systemctl restart gpurun-server gpurun-worker

FILES (system install with apt)
  /usr/bin/gpurun, gpurun-client-launcher, gpurun-service
  /usr/lib/systemd/system/gpurun-server.service, gpurun-worker.service
  /usr/share/gpurun/                                 client.conf.example, README.txt, unit templates
  /usr/share/doc/gpurun/                             copyright and README
  /etc/gpurun/{client.conf,worker.token,submit.token,view.token,server-info.txt}
  /var/lib/gpurun/                                   server/ and worker/ data, owned gpurun

UPGRADE / REMOVE (system)
  sudo apt install ./gpurun_<newversion>_<arch>.deb    tokens/config/data kept, units restarted
  sudo apt remove gpurun                               stop/disable units, remove /usr files;
                                                       keep /etc/gpurun, /var/lib/gpurun, user/group
  sudo apt purge gpurun                                also remove /etc/gpurun, /var/lib/gpurun,
                                                       and the gpurun user/group (per-user $HOME stays)
  Per-user config/token/logs/unit and ~/.gpurun/worker are untouched by apt. If you also use the
  per-user client service, remove it with `gpurun-service uninstall [--purge --yes]`.

ROOTLESS INSTALL (no root)
  ./gpurun-install gpurun_<version>_<arch>.deb
  export PATH="$HOME/.local/bin:$PATH"      # optional: symlinks live here
  gpurun-service configure --server HOST:PORT --token-stdin        # paste token, Return, Ctrl-D
  gpurun-service start
  gpurun-service status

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

FIRST SETUP
  System apt install already configured and started the server + local CPU worker; see
  /etc/gpurun/server-info.txt for tokens and remote commands.
  Rootless/per-user client (a new rootless install is NOT running until you configure it):
    gpurun-service configure --server HOST:PORT --token-stdin        # paste the token, Return, Ctrl-D
    gpurun-service start
    gpurun-service status

  Private CA:      add  --ca /path/ca.pem
  Plaintext server: add --insecure (loopback or trusted LAN/VPN only; tokens/traffic exposed)
  Test, loopback:  --server 127.0.0.1:7070 --insecure --no-token
  More settings:   edit client.conf (every key is documented in it), then: gpurun-service restart

DAY TO DAY
  gpurun-service status | start | stop | restart | logs -f | rotate
  systemctl --user status org.gpurun.client.service          (rootless/per-user unit)
  systemctl status gpurun-server gpurun-worker               (system .deb units)
  The rootless/per-user client starts at login while you are logged in (it does not run before
  login; lingering needs root).

UPGRADE
  Rootless: run ./gpurun-install with the new .deb again, or replace the program files and run
  `gpurun-service _install-unit`. Program files and units are replaced, active configured
  client/server services are restarted (inactive server units stay stopped), and config/token/
  server data/worker data are kept.
  System:   sudo apt install ./gpurun_<version>_<arch>.deb (tokens/config/data kept, units restarted).

UNINSTALL
  gpurun-service uninstall            removes the client and server user units, symlinks and rootless
                                      program files; keeps config, tokens, server-info, logs and data
  gpurun-service uninstall --purge    also removes config, worker/submit/view tokens, server-info.txt,
                                      logs, server data and ~/.gpurun/worker (asks first; --yes skips prompt)
  System install:
    sudo apt remove gpurun            stops/disables system units, keeps /etc/gpurun, /var/lib/gpurun
                                      and gpurun user/group, removes package files under /usr
    sudo apt purge gpurun             also removes /etc/gpurun, /var/lib/gpurun and gpurun user/group
                                      (per-user data under $HOME stays until `gpurun-service uninstall --purge`)
