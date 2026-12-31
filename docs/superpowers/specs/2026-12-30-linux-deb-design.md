# Linux .deb package with rootless installer and per-user systemd service

## Intent

Give Linux users the same per-user experience as the macOS `.pkg`: install a GPU-capable
gpurun worker without root, manage it with `gpurun-service` (configure/start/stop/status/logs/
rotate/uninstall), and run it as a background service that starts at login.

## Goals

- Build a valid Debian package (`make pkg-linux` / `make pkg-linux-deb`) for the host
  architecture, installable system-wide with normal `apt install ./gpurun_*.deb` into FHS
  locations.
- Also support rootless installation from the same `.deb` via a small `gpurun-install` helper
  that extracts the package into the user's home and sets up a per-user `systemd --user`
  service.
- Reuse the existing `client.conf` syntax/validation and `gpurun-service` command surface from
  the macOS package, adapted to systemd user units and Linux paths.
- Keep `~/.gpurun/worker` (worker id, blob cache, staging) untouched across upgrades and
  non-purge uninstall.
- Ship a GPU-capable cgo/Vulkan binary with `libvulkan1` as a recommendation, not a hard
  dependency.

## Non-goals

- No rootless `dpkg -i --force-not-root` support.
- No system-wide service or boot-before-login (lingering requires root); service runs while the
  user is logged in, matching the macOS LaunchAgent limit.
- No RPM, AppImage, Flatpak, or non-Debian packaging in this change.
- No signing/key management beyond building an unsigned `.deb`.

## Constraints

- The `.deb` payload must use standard FHS paths so system apt installation is correct:
  `/usr/bin/gpurun`, `/usr/bin/gpurun-client-launcher`, `/usr/bin/gpurun-service`,
  `/usr/share/gpurun/`, `/usr/share/doc/gpurun/`.
- Debian metadata: `Package: gpurun`, host architecture, dependency on libc, optional
  Vulkan runtime.
- Rootless helper must require no root and write only under the user's home.

## Approaches considered

1. **Standard FHS `.deb` plus rootless extraction helper (chosen).** System install is a valid
   Debian package; rootless install reuses the same package by extracting its payload and
   installing under `~/.local/share/gpurun` with symlinks in `~/.local/bin`.
2. `dpkg --force-not-root` with home-local dpkg database. Fragile maintainer-script/database
   handling; rejected.
3. Manual `dpkg-deb -x` with long paths. Transparent but worse UX; helper wraps it.
4. Self-extracting/AppImage or Flatpak. Rootless but not Debian-native; rejected.

## Design

### Package layout

- `/usr/bin/gpurun` — GPU-capable binary built with cgo/Vulkan and `-X main.version=<version>`.
- `/usr/bin/gpurun-client-launcher` — same config parser/validator as macOS, Linux paths.
- `/usr/bin/gpurun-service` — same commands as macOS: `configure`, `start`, `stop
  [--disable]`, `restart`, `status`, `logs [-f] [-n N]`, `rotate`, `uninstall [--purge]`,
  `version`, plus internal setup commands.
- `/usr/share/gpurun/` — `client.conf.example`, `README.txt`, systemd user unit template.
- `/usr/share/doc/gpurun/` — copyright and README.
- Debian control metadata under `DEBIAN/` in the package build.

### Per-user paths and service

- Config: `~/.config/gpurun/client.conf` (mode 0600), token default
  `~/.config/gpurun/worker.token` (mode 0600).
- Logs: `~/.local/state/gpurun/` (or `~/.local/share/gpurun/logs` if simpler); support
  `gpurun-service logs` and `rotate` with the same 3-generation copy-truncate behavior.
- systemd unit: rendered per user at `~/.config/systemd/user/org.gpurun.client.service` with
  absolute paths to the launcher; `Restart=on-failure`, `RestartSec=20`, `TimeoutStopSec=90`
  (matches client drain grace), starts at login. `gpurun-service` wraps `systemctl --user`.
- A fresh install is unconfigured and not started. `configure` validates via the launcher's
  `--check`, writes config/token, renders the unit, and optionally offers to start.
- System install (`apt`) places binaries in `/usr/bin`; `gpurun-service` detects whether it is
  running from the system path or `~/.local/share/gpurun/bin` and uses the matching support
  directory (/usr/share/gpurun vs ~/.local/share/gpurun).

### Rootless installer

- Ship `gpurun-install` alongside the `.deb` in `dist/` (and in `packaging/linux/`).
- Run as `./gpurun-install gpurun_<version>_<arch>.deb`:
  - `dpkg-deb -x` to a temp directory.
  - Copy binaries to `~/.local/share/gpurun/bin/` and share files to
    `~/.local/share/gpurun/share/`.
  - Invoke the installed `gpurun-service _install` to create the systemd user unit and
    `~/.local/bin` symlinks; do not overwrite existing config/token.
  - On upgrade, stop/restart a configured service like the macOS postinstall.
- No root; no writes outside home.

### Build integration

- Add Makefile targets `pkg-linux` / `pkg-linux-deb` (and clean target) mirroring
  `pkg-macos`; build `gpurun` with cgo/Vulkan, then call `packaging/linux/build-deb.sh`.
- Production of the `.deb` uses `dpkg-deb` (available on Debian/Ubuntu); document that
  `rpmbuild` is not needed.
- `gpurun-service uninstall` removes unit, symlinks, and program files; `--purge` also removes
  config/token/logs/`~/.gpurun/worker` after confirmation. For rootless installs, also remove
  the installed tree under `~/.local/share/gpurun`; for system installs tell the user to run
  `sudo apt remove gpurun`.

## Verification

- Shell syntax checks for scripts and launcher.
- Build `.deb`, inspect payload with `dpkg-deb -c` and metadata with `dpkg-deb -I`.
- Test rootless install in a temporary HOME: verify files, config parsing, unit rendering,
  `gpurun-service --check/status`, configure/start/stop against a loopback server, logs,
  upgrade preserving config/token, and uninstall/--purge.
- Test the same script paths under dry-run/system mode where systemd user is available.
- Run `go test ./...` if product code outside packaging is touched (expected: none).
