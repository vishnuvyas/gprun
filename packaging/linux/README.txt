gpurun client for Linux, installed for your user only (rootless install).

FILES (rootless install)
  ~/.local/share/gpurun/bin/gpurun                   the client (also: gpurun submit/jobs/workers ...)
  ~/.local/share/gpurun/bin/gpurun-client-launcher   what systemd --user runs: reads client.conf, execs gpurun client
  ~/.local/share/gpurun/bin/gpurun-service           start/stop/status/logs/configure/uninstall
  ~/.local/share/gpurun/share/                       systemd unit template, client.conf.example, instructions
  ~/.config/gpurun/client.conf                       your settings (never overwritten by upgrades)
  ~/.config/gpurun/worker.token                      the worker token (mode 600), if you made one with configure
  ~/.config/systemd/user/org.gpurun.client.service   the service definition (rendered with absolute paths)
  ~/.local/state/gpurun/                             client.out.log, client.err.log (+ .1 .2 .3), install.log
  ~/.gpurun/worker                                   worker id, blob cache, job staging (kept on upgrade/uninstall)
  ~/.local/bin/gpurun, gpurun-service                symlinks (add ~/.local/bin to PATH to use them)

FILES (system install with apt)
  /usr/bin/gpurun, gpurun-client-launcher, gpurun-service
  /usr/share/gpurun/                                 client.conf.example, README.txt, unit template
  /usr/share/doc/gpurun/                             copyright and README
  Per-user config, token, logs, unit and ~/.gpurun/worker live in the same home paths as above.

FIRST SETUP (a new install is NOT running until you configure it)
  gpurun-service configure --server HOST:PORT --token-stdin        # paste the token, Return, Ctrl-D
  gpurun-service start
  gpurun-service status

  Private CA:      add  --ca /path/ca.pem
  Test, loopback:  --server 127.0.0.1:7070 --insecure --no-token   (plaintext is refused for non-loopback servers)
  More settings:   edit client.conf (every key is documented in it), then: gpurun-service restart

DAY TO DAY
  gpurun-service status | start | stop | restart | logs -f | rotate
  systemctl --user status org.gpurun.client.service
  The service starts at login while you are logged in (it does not run before login; lingering needs root).

UPGRADE
  Rootless: run ./gpurun-install with the new .deb again, or replace the program files and run
  `gpurun-service _install-unit`. Program files are replaced, a configured service is restarted,
  config/token/worker data are kept.
  System:   sudo apt install ./gpurun_<version>_<arch>.deb (or sudo apt remove gpurun).

UNINSTALL
  gpurun-service uninstall            removes the user service, symlinks and rootless program files;
                                      keeps config, token, logs, ~/.gpurun/worker
  gpurun-service uninstall --purge    removes those too (asks first; --yes skips the prompt)
  System install: gpurun-service uninstall only removes your per-user unit; remove the package with:
  sudo apt remove gpurun (add --purge to also remove system config, though per-user data stays until
  `gpurun-service uninstall --purge`).
