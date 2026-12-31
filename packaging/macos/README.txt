gpurun client for macOS (@PKG_ID@ @VERSION@), installed for your user only.

FILES
  ~/Library/Application Support/gpurun/bin/gpurun                  the client (also: gpurun submit/jobs/workers ...)
  ~/Library/Application Support/gpurun/bin/gpurun-client-launcher  what launchd runs: reads client.conf, execs gpurun client
  ~/Library/Application Support/gpurun/bin/gpurun-service          start/stop/status/logs/configure/uninstall
  ~/Library/Application Support/gpurun/client.conf                 your settings (never overwritten by upgrades)
  ~/Library/Application Support/gpurun/worker.token                the worker token (mode 600), if you made one with configure
  ~/Library/LaunchAgents/@LAUNCHD_LABEL@.plist                     the service definition
  ~/Library/Logs/gpurun/                                           client.out.log, client.err.log (+ .1 .2 .3), install.log
  ~/.gpurun/worker                                                 worker id, blob cache, job staging (kept on upgrade/uninstall)
  ~/.local/bin/gpurun, gpurun-service                              symlinks (add ~/.local/bin to PATH to use them)

FIRST SETUP (a new install is NOT running until you configure it)
  gpurun-service configure --server HOST:PORT --token-stdin        # paste the token, Return, Ctrl-D
  gpurun-service start
  gpurun-service status

  Private CA:      add  --ca /path/ca.pem
  Test, loopback:  --server 127.0.0.1:7070 --insecure --no-token   (plaintext is refused for non-loopback servers)
  More settings:   edit client.conf (every key is documented in it), then: gpurun-service restart

DAY TO DAY
  gpurun-service status | start | stop | restart | logs -f | rotate
  The service starts at login (while you are logged in; it does not run at the login window or after logout).

UPGRADE
  Install the new .pkg again (double-click, or: installer -pkg X.pkg -target CurrentUserHomeDirectory).
  Program files are replaced, a configured service is restarted, config/token/worker data are kept.

UNINSTALL
  gpurun-service uninstall            removes the service and program, keeps config, token, logs, ~/.gpurun/worker
  gpurun-service uninstall --purge    removes those too (asks first)
  macOS packages have no uninstaller of their own; the script also forgets the receipt (pkgutil --forget).
