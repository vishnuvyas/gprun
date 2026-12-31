# Linux Debian package, rootless installer and systemd services

`make pkg-linux` (or `make pkg-linux-deb`) builds an unsigned Debian `.deb` for the host
architecture and copies the rootless installer `gpurun-install` next to it. The same package
supports these installation modes:

* **System install** with `sudo apt install ./dist/gpurun_<version>_<arch>.deb`: installs
  system-wide FHS files plus `gpurun-server.service` and `gpurun-worker.service`, creates a
  dedicated `gpurun` user, tokens and a local CPU worker config, and starts a server on all
  interfaces (`:7070` gRPC, `:8080` dashboard) with a local CPU worker.
* **Rootless install** with `./dist/gpurun-install dist/gpurun_<version>_<arch>.deb` (no root;
  everything is written under your `$HOME`, with a per-user `systemd --user` service).
* **Rootless server install** with `./dist/gpurun-install --server dist/gpurun_<version>_<arch>.deb`:
  the same rootless client plus a `systemd --user` server on all interfaces (`:7070` gRPC,
  `:8080` dashboard) and a local CPU worker using half the detected online cores.

All modes use the same `gpurun-service` commands as the macOS package: `configure`, `start`,
`stop [--disable]`, `restart`, `status`, `logs [-f] [-n N]`, `rotate`, `uninstall [--purge]
[--yes]`, and `version`. The system install additionally uses system units managed by
`systemctl`/`apt`.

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
substituted into shell assignments in `gpurun-service`. It stages the FHS payload, the system units
under `/usr/lib/systemd/system/`, and `DEBIAN/{postinst,prerm,postrm}` (mode 755), checks the
maintainer scripts with `sh -n`, computes `Installed-Size`, writes `DEBIAN/control` (with
`Depends: libc6 (>= ...), libgcc-s1, passwd`, the libc6 floor derived from the binary's newest
`GLIBC_x.y` symbol, and `libvulkan1`/`mesa-vulkan-drivers` in `Recommends`), builds with
`dpkg-deb --build --root-owner-group`, and verifies the result with `dpkg-deb -I`/`-c`, the
`passwd` dependency, and the control archive's executable maintainer scripts. The control
`Version` is sanitised for Debian (a leading `v` before a digit is dropped; anything else invalid
becomes a valid `0~...` version), while the `.deb` file name keeps `VERSION` verbatim.

Because the binary is dynamically linked to glibc, the `.deb`'s `libc6` dependency matches the
build host's glibc. To target an older Debian/Ubuntu release, build the binary in a matching
container (for example `GO_IMAGE=golang:1.27-bookworm`) and pass it as `BIN` to `build-deb.sh`.

## System install with apt

```sh
sudo apt install ./dist/gpurun_<version>_<arch>.deb
sudo systemctl status gpurun-server gpurun-worker
sudo cat /etc/gpurun/server-info.txt
```

`apt install ./file.deb` is the standard Debian way to install a local package: it resolves
dependencies (`libc6`, `libgcc-s1`, and `passwd` for `useradd`/`groupadd`), installs recommended
packages by default (`libvulkan1`, `mesa-vulkan-drivers`, `ca-certificates`; use
`--no-install-recommends` to skip Vulkan), and registers the package so
`sudo apt remove gpurun` / `sudo apt purge gpurun` works later. The package is unsigned; apt
prints a warning for a downloaded/unsigned local package and still installs it.

On `configure` the package's `postinst` sets up a server and a local CPU worker automatically:

* creates the system group/user `gpurun` if missing (home `/var/lib/gpurun`, nologin shell);
* creates `/etc/gpurun` and `/var/lib/gpurun/{server,worker}` owned by `gpurun`;
* generates `/etc/gpurun/{worker,submit,view}.token` only if absent (32 random bytes, base64,
  mode 0600, owner `gpurun`); existing tokens are preserved on upgrade (a permissive mode is
  repaired to 0600);
* writes `/etc/gpurun/client.conf` only if absent (mode 0600, owner `gpurun`):
  `SERVER=127.0.0.1:7070`, `TOKEN_FILE=/etc/gpurun/worker.token`, `INSECURE=1`,
  `NAME=local-cpu`, `CPU_SLOTS=<half the detected online cores, minimum 1>`, `GPU_SLOTS=none`,
  `WORK_DIR=/var/lib/gpurun/worker`, `LOG_LEVEL=info`; existing config is preserved on upgrade;
* reloads/enables/restarts `gpurun-server.service` and `gpurun-worker.service` (server first)
  when systemd is running, and reports each unit's status. In containers/chroots without systemd
  it skips service start with a clear message instead of failing apt; a unit that fails to
  start is reported as a warning and installation still succeeds;
* writes `/etc/gpurun/server-info.txt` (mode 0600, root-owned) and prints the same summary:
  worker/submit/view tokens, detected non-loopback host address(es), server/dashboard URLs and a
  ready-to-copy `gpurun-service configure --server HOST:7070 --insecure --token-stdin` command
  for another machine.

The server listens on all interfaces: gRPC `:7070`, dashboard `:8080`, plaintext with token
authentication (`--allow-plaintext`). **Security caveat:** there is no TLS; plaintext exposes the
worker/submit/view tokens and job traffic on the network. Use it only on a trusted LAN/VPN/Tailscale
network, never on an untrusted network. Remote workers must explicitly opt in with `--insecure`
(the printed command does). No firewall configuration is performed.

Manage the system services directly:

```sh
systemctl status gpurun-server gpurun-worker
journalctl -u gpurun-server -u gpurun-worker
sudo systemctl restart gpurun-server gpurun-worker
```

| path | what |
|---|---|
| `/usr/bin/gpurun` | client and CLI |
| `/usr/bin/gpurun-client-launcher` | validates `client.conf` and `exec`s `gpurun client` |
| `/usr/bin/gpurun-service` | `configure`, `start`, `stop`, `restart`, `status`, `logs`, `rotate`, `uninstall`, `version` |
| `/usr/lib/systemd/system/gpurun-server.service` | system server unit (runs as `gpurun`, listens on `:7070`/`:8080`) |
| `/usr/lib/systemd/system/gpurun-worker.service` | local CPU worker unit (runs `gpurun-client-launcher` with `/etc/gpurun/client.conf`) |
| `/usr/share/gpurun/` | `client.conf.example`, `README.txt`, systemd user unit templates `org.gpurun.client.service.in` and `org.gpurun.server.service.in` |
| `/usr/share/doc/gpurun/` | `copyright`, `README.md` |
| `/etc/gpurun/` | system config, tokens and `server-info.txt` (owned `gpurun`, except `server-info.txt` mode 0600 root) |
| `/etc/gpurun/client.conf` | local CPU worker config, mode 0600 |
| `/etc/gpurun/{worker,submit,view}.token` | server/worker tokens, mode 0600 owned `gpurun` |
| `/etc/gpurun/server-info.txt` | tokens, addresses, URLs and remote configure command, mode 0600 |
| `/var/lib/gpurun/` | server/worker data (`server/`, `worker/`), owned `gpurun` |

The cgo binary's dynamic dependencies are recorded as `Depends: libc6 (>= ...), libgcc-s1, passwd`;
`libvulkan1` is dlopened at run time and stays in `Recommends`.

The package also ships `gpurun-service` for per-user client use: `gpurun-service configure` (or
`gpurun-service _install-unit`) renders `~/.config/systemd/user/org.gpurun.client.service` for the
invoking user. Per-user config, token, logs, unit and `~/.gpurun/worker` live under the same home
paths as a rootless install (see below). Under a system install, `gpurun-service uninstall` removes
only the user unit (and `--purge` also removes per-user config/token/logs/worker data) and tells
you to remove the package with `sudo apt remove gpurun`; it never deletes `/usr`, `/etc/gpurun` or
`/var/lib/gpurun`.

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

### Rootless server install (`--server`)

```sh
./dist/gpurun-install --server dist/gpurun_<version>_<arch>.deb
# or: ./dist/gpurun-install dist/gpurun_<version>_<arch>.deb --server
```

`--server` adds a server and a local CPU worker to the rootless client install, with no root:

* Generates missing token files under `$XDG_CONFIG_HOME/gpurun` (default `~/.config/gpurun`),
  mode 0600: `worker.token` (also the local client token), `submit.token` and `view.token`.
  Existing token values are preserved on upgrade (a mode other than 0600 is repaired to 0600 with a
  warning so the launcher does not fail obscurely); generated tokens are 32 random bytes, base64.
* Local worker `client.conf`: if absent, or if it is an unconfigured skeleton (`SERVER` unset),
  writes/replaces it with `SERVER=127.0.0.1:7070`, `INSECURE=1`, `NAME=local-cpu`,
  `CPU_SLOTS=<half of detected online cores, minimum 1>`, `GPU_SLOTS=none` (mode 0600). A valid
  existing config (`ok`) is preserved; an invalid config is preserved with a clear warning and the
  local worker is not configured/started.
* Renders `~/.config/systemd/user/org.gpurun.server.service` from
  `org.gpurun.server.service.in`: `gpurun serve --data-dir
  "$XDG_DATA_HOME/gpurun/server" --listen :7070 --http-addr :8080 --allow-plaintext` with the
  three token files, server logs in `$XDG_STATE_HOME/gpurun/server.{out,err}.log`,
  `Restart=on-failure`, `RestartSec=20`.
* Runs `systemctl --user daemon-reload`, then enables/starts `org.gpurun.server.service` before
  `org.gpurun.client.service` on a fresh install. On upgrade it stops active client/server units
  before replacing binaries and restarts them (server first) afterwards, keeping tokens, config and
  data; an existing inactive server unit is refreshed but left stopped. A valid local worker config
  (including one converted from an unset skeleton) starts the client.
* Prints the worker/submit/view tokens, detected non-loopback host address(es), server/dashboard
  URLs and a ready-to-copy
  `gpurun-service configure --server HOST:7070 --insecure --token-stdin` command for another
  machine. The same summary is saved to `$XDG_CONFIG_HOME/gpurun/server-info.txt` (0600).

The server listens on all interfaces with plaintext gRPC/dashboard and token authentication; use
it only on a trusted LAN, VPN or Tailscale network (no TLS or firewall setup is done). **Plaintext
(`INSECURE=1`) exposes the worker/submit/view tokens and job traffic on the network**; anyone who
can sniff or log the network can capture the tokens and impersonate workers/submitters/viewers.
Remote workers must explicitly opt in with `--insecure` (the printed command does). Inspect the
server with `systemctl --user status org.gpurun.server.service` and
`journalctl --user -u org.gpurun.server.service` (or `gpurun-service logs` for client logs).

Per-user paths (both modes):

| path | what |
|---|---|
| `~/.local/share/gpurun/bin/{gpurun,gpurun-client-launcher,gpurun-service}` | rootless program files |
| `~/.local/share/gpurun/share/` | rootless copy of `client.conf.example`, `README.txt`, client and server unit templates |
| `~/.local/bin/gpurun`, `~/.local/bin/gpurun-service` | convenience symlinks (rootless) |
| `~/.config/gpurun/client.conf` | settings, mode 0600 (or `$XDG_CONFIG_HOME/gpurun/client.conf`) |
| `~/.config/gpurun/worker.token` | default worker token, mode 0600 (written by `configure --token-stdin` or `--server`) |
| `~/.config/gpurun/submit.token`, `view.token` | rootless server submit/view tokens, mode 0600 (`--server`) |
| `~/.config/gpurun/server-info.txt` | rootless server tokens/addresses/URLs/configure command, mode 0600 (`--server`) |
| `~/.config/systemd/user/org.gpurun.client.service` | rendered client user unit with absolute paths |
| `~/.config/systemd/user/org.gpurun.server.service` | rendered server user unit with absolute paths (`--server`) |
| `~/.local/state/gpurun/` | `client.{out,err}.log` and `server.{out,err}.log` (+ rotations), or `$XDG_STATE_HOME/gpurun` |
| `~/.local/share/gpurun/server` | rootless server data dir (or `$XDG_DATA_HOME/gpurun/server`) |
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
`--tls-server-name NAME`, `--insecure` (explicit plaintext opt-in, accepted for loopback and remote
servers; **tokens/traffic are exposed on the network, use only on a trusted LAN/VPN**),
`--name NAME`, `--cpu-slots N`, `--gpu-slots ...`, `--reserve-cores N`, `--start`/`--no-start`.
`--insecure` cannot be combined with `--ca`/TLS. The same shell-free `KEY=VALUE` parser as macOS
rejects unknown keys, control characters and invalid values (exit 78 = `EX_CONFIG` for a bad
config). A freshly installed rootless/per-user client service is unconfigured and not started;
the system package instead starts `gpurun-server.service` and `gpurun-worker.service` with the
generated `/etc/gpurun/client.conf` during `postinst`.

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

**Rootless upgrade:** run `./dist/gpurun-install` (or `--server`) with the new `.deb` again. A
configured client and active server unit are stopped before files are replaced and restarted
after (server first, then client); existing valid `client.conf`, `worker.token`, `submit.token`,
`view.token`, logs, server data and `~/.gpurun/worker` are preserved (verified by
`packaging/linux/test-install.sh`). An existing inactive server unit is updated but not started. An
unconfigured/invalid client config is not started; with `--server`, an unset skeleton is converted
to the local CPU worker config and started, while an invalid config is kept with a warning and the
local worker is not started. `--server` also refreshes `server-info.txt`.

**System upgrade:** `sudo apt install ./dist/gpurun_<newversion>_<arch>.deb`. The new package's
`postinst` runs again: `/etc/gpurun/{worker,submit,view}.token`, `/etc/gpurun/client.conf` and
`/var/lib/gpurun` data are preserved, the unit files are updated, `server-info.txt` is refreshed,
and both system units are enabled/restarted. Per-user config/token/worker data is untouched by
apt. A rootless/per-user service can still be re-rendered with `gpurun-service _install-unit` or
`gpurun-service configure` if you use one alongside the system services.

**Uninstall:**

```sh
gpurun-service uninstall                 # remove client and server user units, symlinks and rootless
                                         # program files; keeps config, tokens, logs and data
gpurun-service uninstall --purge         # also delete config, worker/submit/view tokens,
                                         # server-info.txt, logs, server data, ~/.gpurun/worker
                                         # (prompts; --yes skips the prompt)
sudo apt remove gpurun                   # system install: stop/disable units, remove package files,
                                         # keep /etc/gpurun, /var/lib/gpurun and gpurun user/group
sudo apt purge gpurun                    # also remove /etc/gpurun, /var/lib/gpurun and gpurun user/group
```

For a system install, `prerm` stops/disables `gpurun-server.service` and `gpurun-worker.service`
on remove/deconfigure. Plain `apt remove` keeps `/etc/gpurun` (tokens/config/server-info),
`/var/lib/gpurun` (server/worker data) and the `gpurun` user/group, so a reinstall reuses them.
`apt purge` additionally removes `/etc/gpurun`, `/var/lib/gpurun` and the `gpurun` user/group;
neither touches per-user data under `$HOME`. If you also created per-user units under a system
install, run `gpurun-service uninstall --purge --yes` for those. For a rootless install (client or
`--server`), `gpurun-service uninstall` stops/removes the client and server user units, symlinks
and program files under `~/.local/share/gpurun` while keeping config, tokens, `server-info.txt`,
logs, server data and `~/.gpurun/worker`; use `gpurun-service uninstall --purge --yes` to remove
those user data and server tokens/data/logs too. Neither mode removes the downloaded `.deb` or
`gpurun-install` files.

## Tests

* `packaging/linux/test-service.sh` — launcher/service behavior in temp HOME(s) with
  `GPURUN_SERVICE_DRYRUN=1`, including server unit rendering, token/config/info generation,
  remote plaintext `--insecure` configure, server token preservation/mode repair, invalid config
  preservation warning, uninstall/`--purge` cleanup, XDG data fallback, and a system-install
  overlay test when unprivileged user namespaces/overlayfs are available.
* `packaging/linux/test-install.sh` — builds synthetic `.deb`s with `build-deb.sh`, verifies
  `dpkg-deb -I` metadata and `dpkg-deb -c` FHS payload, then tests rootless client install,
  configured upgrade ordering (fake `systemctl` records the binary hash at stop/start), config/token/worker
  preservation, invalid-config upgrade, non-purge uninstall, reinstall, `--purge`, dry-run,
  rootless `--server` install/upgrade/uninstall/`--purge`/dry-run, client-only-to-`--server`
  skeleton conversion, inactive-server upgrade, argument parsing and error handling in temp HOMEs
  containing spaces and a literal `~`.
* `packaging/linux/test-system.sh` — checks system unit files, package `Depends: ... passwd`,
  units and executable maintainer scripts in the `.deb` payload/control archive, then runs
  `postinst`/`prerm`/`postrm` in isolated temp roots with fake `useradd`/`groupadd`/`userdel`/
  `groupdel`/`getent`/`chown`/`nproc`/`hostname`/`systemctl`: fresh configure (tokens, client.conf,
  half-core slots, server-info, printed tokens/addresses/URLs/remote command), upgrade preservation
  (tokens/config/data, token mode repair, service enable/restart), no-systemd container/chroot path,
  service restart/status failures, `prerm` remove/deconfigure/upgrade, `postrm` remove vs purge
  cleanup (files and user/group), and purge idempotency.

## Troubleshooting

* Start with `gpurun-service status`: install mode, config validity, unit path, systemd state
  and the last log lines.
* `gpurun-service: unrecognized install location ...`: run the installed copy from
  `/usr/bin`, `~/.local/share/gpurun/bin`, or the `~/.local/bin` symlink (not a source checkout).
* `gpurun-service start` fails with `systemctl` errors: ensure a `systemd --user` session exists
  (`systemctl --user status`); over SSH without a user bus, services cannot be started.
* System server: `systemctl status gpurun-server gpurun-worker` (logs:
  `journalctl -u gpurun-server -u gpurun-worker`); tokens and the remote-worker configure command
  are printed by `apt install` and kept in `/etc/gpurun/server-info.txt` (mode 0600, read with
  `sudo`). In a container/chroot without systemd, `postinst` prints how to enable the units later.
  If a port is already in use the unit restarts after `RestartSec=20`; check `journalctl` and stop
  the conflicting service, or change the listen flags in a unit override.
* Rootless server: `systemctl --user status org.gpurun.server.service` (logs:
  `systemctl --user status` / `journalctl --user -u org.gpurun.server.service`, or
  `~/.local/state/gpurun/server.{out,err}.log`); tokens and the remote-worker configure command
  are reprinted to stdout and stored in `~/.config/gpurun/server-info.txt` (mode 0600).
* "token file ... has mode 644": `chmod 600 ~/.config/gpurun/worker.token` (or
  `sudo chmod 600 /etc/gpurun/worker.token` for a system install; a `--server` re-run or package
  upgrade also repairs permissive token modes with a warning).
* `INSECURE=1` / `--insecure`: explicit plaintext opt-in, accepted for remote servers but **tokens
  and traffic are exposed on the network**; use only on a trusted LAN/VPN, or configure TLS with
  `CA_FILE` instead.
* Logs: `gpurun-service logs` / `logs -f`; the unit's stderr also contains launcher configuration
  errors.
* `status` shows `configured: INVALID`: fix `client.conf` (or re-run `gpurun-service configure`);
  the invalid value is reported by the launcher check.
* GPU jobs fail or no GPU is listed: install `libvulkan1` and a Vulkan ICD
  (`mesa-vulkan-drivers`), check `gpurun client --list-gpus`, and check device permissions.
* The rootless/per-user service does not start after reboot until you log in: expected for a
  user service (see systemd limits above). System `gpurun-server.service` and
  `gpurun-worker.service` are enabled under `multi-user.target` and start at boot.
