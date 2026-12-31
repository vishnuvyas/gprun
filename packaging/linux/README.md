# Linux Debian package, rootless installer and systemd user service

`make pkg-linux` (or `make pkg-linux-deb`) builds an unsigned Debian `.deb` for the host
architecture and copies the rootless installer `gpurun-install` next to it. The same package
supports two installation modes:

* **System install** with `sudo apt install ./dist/gpurun_<version>_<arch>.deb` (standard FHS
  paths under `/usr`, tracked by dpkg/apt).
* **Rootless install** with `./dist/gpurun-install dist/gpurun_<version>_<arch>.deb` (no root;
  everything is written under your `$HOME`, with a per-user `systemd --user` service).

Both modes use the same `gpurun-service` commands as the macOS package: `configure`, `start`,
`stop [--disable]`, `restart`, `status`, `logs [-f] [-n N]`, `rotate`, `uninstall [--purge]
[--yes]`, and `version`.

## Build

```sh
make pkg-linux-deb          # dist/gpurun_<version>_<arch>.deb + dist/gpurun-install
make pkg-linux              # alias for pkg-linux-deb
make clean-pkg-linux        # removes build/linux and the Linux dist outputs
```

The build runs natively on a Linux host and requires Go, `gcc` (cgo) and `dpkg-deb`. The client
is compiled with `CGO_ENABLED=1` and `-ldflags "-X main.version=$(VERSION)"`, so it is the
GPU-capable Vulkan build (`DIST.md` section 8.1) and `gpurun workers`/`gpurun-service version`
show the package version. `make generate` runs first; generated protobuf code is not committed.

| variable | default | meaning |
|---|---|---|
| `VERSION` | `git describe --tags --always --dirty` | file name, `gpurun` binary version, `gpurun-service version` |
| `PKG_ID` | `org.gpurun.client` | application identifier embedded in `gpurun-service` / unit description (the Debian `Package:` field is always `gpurun`) |
| `LINUX_ARCH` | `dpkg --print-architecture` | Debian architecture in the control file and `.deb` file name (`amd64`, `arm64`, ...); `pkg-linux-deb` builds natively and fails clearly if it differs from the host architecture |
| `LINUX_PKG_DIR` | `dist` | output directory for the `.deb` and `gpurun-install` |
| `LINUX_BUILD_DIR` | `build/linux` | scratch directory for the built binary and package root |
| `GO_IMAGE` | `golang:1.27-bookworm` | container image for the Docker Vulkan targets (`make build-linux-vulkan`); not used by the native `pkg-linux-deb` build |

`packaging/linux/build-deb.sh` can also be run by hand:
`BIN=path/to/gpurun OUT=out.deb VERSION=1.2.3 PKG_ID=org.gpurun.client ARCH=amd64 bash packaging/linux/build-deb.sh`
(optional `WORK`, `MAINTAINER`). `PKG_ID` must match `[A-Za-z0-9][A-Za-z0-9._-]*` and `VERSION` must start with a
letter or digit and contain only `A-Za-z0-9 . _ + ~ : -`; other values are rejected before staging because they are
substituted into shell assignments in `gpurun-service`. It stages the FHS payload, computes `Installed-Size`, writes
`DEBIAN/control` (with `Depends: libc6 (>= ...), libgcc-s1`, the libc6 floor derived from the
binary's newest `GLIBC_x.y` symbol, and `libvulkan1`/`mesa-vulkan-drivers` in `Recommends`), builds with
`dpkg-deb --build --root-owner-group`, and verifies the result with `dpkg-deb -I` and
`dpkg-deb -c`. The control `Version` is sanitised for Debian (a leading `v` before a digit is
dropped; anything else invalid becomes a valid `0~...` version), while the `.deb` file name keeps
`VERSION` verbatim.

Because the binary is dynamically linked to glibc, the `.deb`'s `libc6` dependency matches the
build host's glibc. To target an older Debian/Ubuntu release, build the binary in a matching
container (for example `GO_IMAGE=golang:1.27-bookworm`) and pass it as `BIN` to `build-deb.sh`.

## System install with apt

```sh
sudo apt install ./dist/gpurun_<version>_<arch>.deb
gpurun-service configure --server HOST:PORT --token-stdin
gpurun-service start
gpurun-service status
```

`apt install ./file.deb` is the standard Debian way to install a local package: it resolves
dependencies (`libc6`), installs recommended packages by default (`libvulkan1`,
`mesa-vulkan-drivers`, `ca-certificates`; use `--no-install-recommends` to skip Vulkan), and
registers the package so `sudo apt remove gpurun` / `sudo apt purge gpurun` works later. The
package is unsigned; apt prints a warning for a downloaded/unsigned local package and still
installs it.

| path | what |
|---|---|
| `/usr/bin/gpurun` | client and CLI |
| `/usr/bin/gpurun-client-launcher` | validates `client.conf` and `exec`s `gpurun client` |
| `/usr/bin/gpurun-service` | `configure`, `start`, `stop`, `restart`, `status`, `logs`, `rotate`, `uninstall`, `version` |
| `/usr/share/gpurun/` | `client.conf.example`, `README.txt`, systemd unit template `org.gpurun.client.service.in` |
| `/usr/share/doc/gpurun/` | `copyright`, `README.md` |

The cgo binary's dynamic dependencies are recorded as `Depends: libc6 (>= ...), libgcc-s1`;
`libvulkan1` is dlopened at run time and stays in `Recommends`.

System installs are system-wide files, but the service is still **per user**:
`gpurun-service configure` (or `gpurun-service _install-unit`) renders
`~/.config/systemd/user/org.gpurun.client.service` for the invoking user. Per-user config,
token, logs, unit and `~/.gpurun/worker` live under the same home paths as a rootless install
(see below). Under a system install, `gpurun-service uninstall` removes only the user unit (and
`--purge` also removes per-user config/token/logs/worker data) and tells you to remove the
package with `sudo apt remove gpurun`; it never deletes `/usr`.

## Rootless install (no root)

```sh
./dist/gpurun-install dist/gpurun_<version>_<arch>.deb
export PATH="$HOME/.local/bin:$PATH"      # optional: symlinks live here
gpurun-service configure --server HOST:PORT --token-stdin
gpurun-service start
gpurun-service status
```

`gpurun-install` requires `dpkg-deb` but never root and writes only under your home (its
extraction temp directory is under `~/.local/share/gpurun` and is removed on exit):

1. extracts the `.deb` and checks its package name/architecture;
2. stops an existing configured service **before** replacing binaries;
3. copies binaries to `~/.local/share/gpurun/bin/` and share files to
   `~/.local/share/gpurun/share/`;
4. renders the systemd user unit with the extracted `gpurun-service _install-unit` (also creates
   `~/.config/systemd/user/` and the log directory);
5. creates `~/.local/bin/gpurun` and `~/.local/bin/gpurun-service` symlinks (never replacing a
   real file);
6. creates `~/.config/gpurun/client.conf` from `client.conf.example` (mode 0600) only if it does
   not exist; existing config, `worker.token`, logs and `~/.gpurun/worker` are never overwritten;
7. on an upgrade of a configured install (valid `client.conf`), starts the service again after
   the new files and unit are in place. An unconfigured or invalid configuration is left
   stopped, so systemd cannot crash-loop it.

`GPURUN_SERVICE_DRYRUN=1` makes the invoked `gpurun-service` print its `systemctl --user`
commands instead of running them (used by tests).

Per-user paths (both modes):

| path | what |
|---|---|
| `~/.local/share/gpurun/bin/{gpurun,gpurun-client-launcher,gpurun-service}` | rootless program files |
| `~/.local/share/gpurun/share/` | rootless copy of `client.conf.example`, `README.txt`, unit template |
| `~/.local/bin/gpurun`, `~/.local/bin/gpurun-service` | convenience symlinks (rootless) |
| `~/.config/gpurun/client.conf` | settings, mode 0600 (or `$XDG_CONFIG_HOME/gpurun/client.conf`) |
| `~/.config/gpurun/worker.token` | default worker token, mode 0600 (written by `configure --token-stdin`) |
| `~/.config/systemd/user/org.gpurun.client.service` | rendered user unit with absolute paths |
| `~/.local/state/gpurun/` | `client.out.log`, `client.err.log` (+ `.1 .2 .3`), or `$XDG_STATE_HOME/gpurun` |
| `~/.gpurun/worker` | worker id, blob cache, job staging; kept on upgrade and non-purge uninstall |

## Configuration and day-to-day use

```sh
gpurun-service configure --server HOST:PORT --token-stdin        # paste token, Return, Ctrl-D
gpurun-service start
gpurun-service status
```

`configure` writes the token with `umask 077` (never on a command line), validates the whole
configuration through `gpurun-client-launcher --check` before replacing files, and only changes
the keys passed. Other options: `--token-file F`, `--no-token`, `--ca FILE`,
`--tls-server-name NAME`, `--insecure` (loopback servers only), `--name NAME`, `--cpu-slots N`,
`--gpu-slots ...`, `--reserve-cores N`, `--start`/`--no-start`. The same shell-free `KEY=VALUE`
parser as macOS rejects unknown keys, control characters and invalid values (exit 78 = `EX_CONFIG`
for a bad config). A freshly installed service is unconfigured and not started.

```sh
gpurun-service status | start | stop | stop --disable | restart | logs -f | rotate
systemctl --user status org.gpurun.client.service
```

The service runs `gpurun-client-launcher` under `systemd --user`:

* `Restart=on-failure`, `RestartSec=20`: restarts after crashes or non-zero exits, not after a
  clean exit 0.
* `RestartPreventExitStatus=78`: an invalid configuration stops the unit instead of crash-looping
  every 20 s; `gpurun-service status` shows the launcher's message.
* `TimeoutStopSec=90`: matches the client's 90 s drain grace for checkpoint-capable jobs on
  SIGTERM (DIST.md section 16.3).
* `StandardOutput`/`StandardError` append to `~/.local/state/gpurun/client.{out,err}.log`;
  `gpurun-service rotate` copy-truncates with 3 generations (and the launcher does the same at
  start above 10 MiB). `status` flags logs over 50 MiB.
* `WantedBy=default.target`: enabled at login for the logged-in user. It does **not** run before
  login or after logout; boot-before-login needs a root system service/linger
  (`loginctl enable-linger USER`, out of scope and not done by the installer).

## GPU and Vulkan runtime

The packaged `gpurun` is the native cgo/Vulkan build (`CGO_ENABLED=1`, wgpu-native) and works on
CPU-only machines as well as with a real GPU. It is dynamically linked against glibc and dlopens
`libvulkan.so.1` at run time, using whatever Vulkan ICD is installed:

* `libvulkan1` and a Vulkan driver (`mesa-vulkan-drivers` for AMD/Intel or Mesa's lavapipe/llvmpipe
  software fallback) are in `Recommends`, not `Depends`; install them for GPU jobs:
  `sudo apt install libvulkan1 mesa-vulkan-drivers`. Without them the binary still runs CPU-only
  jobs, but GPU initialization fails.
* `GPU_SLOTS=auto` (the default) gives real GPU adapters slots and skips software adapters
  (device type `cpu`, e.g. llvmpipe). On a llvmpipe-only machine, set `GPU_SLOTS=0` in
  `client.conf` (adapter 0 as shown by `gpurun client --list-gpus`) if you want software-Vulkan
  jobs to run; `GPU_SLOTS=none` or `--no-gpu` is CPU-only.
* Real GPUs need the user to be able to open the device nodes (for example membership in the
  `video`/`render` groups). No root is needed for a rootless install.

## Upgrade and uninstall

**Rootless upgrade:** run `./dist/gpurun-install` with the new `.deb` again. A configured service
is stopped before files are replaced and restarted after; existing `client.conf`,
`worker.token`, logs and `~/.gpurun/worker` are preserved (verified by
`packaging/linux/test-install.sh`). An unconfigured/invalid config is not started.

**System upgrade:** `sudo apt install ./dist/gpurun_<newversion>_<arch>.deb`, then re-render the
unit with `gpurun-service _install-unit` (or `gpurun-service configure`), or simply run
`gpurun-service restart` (which re-renders `_install-unit` only when the unit is missing; use
`_install-unit` to pick up template changes). Per-user config/token/worker data is untouched by
apt.

**Uninstall:**

```sh
gpurun-service uninstall                 # remove unit, symlinks and rootless program files;
                                         # keeps client.conf, worker.token, logs, ~/.gpurun/worker
gpurun-service uninstall --purge         # also delete config, token, logs, ~/.gpurun/worker
                                         # (prompts; --yes skips the prompt)
sudo apt remove gpurun                   # system install: remove package files from /usr
```

For a system install, run `gpurun-service uninstall` first (removes the user unit; `--purge`
also removes per-user config/token/logs/worker data), then `sudo apt remove gpurun` (or
`sudo apt purge gpurun`; apt purge does not touch per-user data under `$HOME`). For a rootless
install, `gpurun-service uninstall` removes the user unit, symlinks and program files under
`~/.local/share/gpurun` while keeping config, token, logs and `~/.gpurun/worker`; use
`gpurun-service uninstall --purge --yes` to remove those user data too. Neither mode removes
the downloaded `.deb` or `gpurun-install` files.

## Tests

* `packaging/linux/test-service.sh` — launcher/service behavior in temp HOME(s) with
  `GPURUN_SERVICE_DRYRUN=1` (including a system-install overlay test when unprivileged user
  namespaces/overlayfs are available).
* `packaging/linux/test-install.sh` — builds synthetic `.deb`s with `build-deb.sh`, verifies
  `dpkg-deb -I` metadata and `dpkg-deb -c` FHS payload, then tests rootless install, configured
  upgrade ordering (fake `systemctl` records the binary hash at stop/start), config/token/worker
  preservation, invalid-config upgrade, non-purge uninstall, reinstall, `--purge`, dry-run and
  error handling in a temp HOME containing spaces and a literal `~`.

## Troubleshooting

* Start with `gpurun-service status`: install mode, config validity, unit path, systemd state
  and the last log lines.
* `gpurun-service: unrecognized install location ...`: run the installed copy from
  `/usr/bin`, `~/.local/share/gpurun/bin`, or the `~/.local/bin` symlink (not a source checkout).
* `gpurun-service start` fails with `systemctl` errors: ensure a `systemd --user` session exists
  (`systemctl --user status`); over SSH without a user bus, services cannot be started.
* "token file ... has mode 644": `chmod 600 ~/.config/gpurun/worker.token`.
* "INSECURE=1 ... only allowed for a loopback SERVER": plaintext is refused for remote servers;
  configure `CA_FILE` for a private CA instead.
* Logs: `gpurun-service logs` / `logs -f`; the unit's stderr also contains launcher configuration
  errors.
* `status` shows `configured: INVALID`: fix `client.conf` (or re-run `gpurun-service configure`);
  the invalid value is reported by the launcher check.
* GPU jobs fail or no GPU is listed: install `libvulkan1` and a Vulkan ICD
  (`mesa-vulkan-drivers`), check `gpurun client --list-gpus`, and check device permissions.
* The service does not start after reboot until you log in: expected for a user service (see
  systemd limits above).
