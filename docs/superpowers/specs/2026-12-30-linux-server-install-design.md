# Linux server-mode install (apt system service and rootless `--server`)

## Intent

Make a default Debian package install (and an explicit rootless server install) immediately usable as a gpurun server with a local CPU worker, and print the tokens/connection details needed to configure workers on other machines.

## Goals

- `sudo apt install ./gpurun_*.deb` creates a dedicated `gpurun` system user, generates worker/submit/view tokens, installs and starts `gpurun-server.service` and `gpurun-worker.service`.
- The server listens on all interfaces: gRPC on `:7070`, dashboard on `:8080`, plaintext with token auth (`--allow-plaintext`).
- The local worker connects to `127.0.0.1:7070`, is CPU-only (`GPU_SLOTS=none`), and gets `CPU_SLOTS` equal to half the detected online cores (rounded down, minimum 1).
- `gpurun-install --server PATH.deb` provides the same server + local CPU worker behavior rootlessly using `systemd --user` units and per-user paths.
- Installation prints tokens and connection information, including a ready-to-copy `gpurun-service configure --server HOST:7070 --token-stdin` command for another machine.
- Existing client-only rootless `gpurun-install PATH.deb` behavior is unchanged.
- Upgrade preserves tokens/config/data; non-purge uninstall keeps data, purge removes it.

## Non-goals

- No TLS or certificate management; server is plaintext with token auth on trusted LAN/Tailscale networks.
- No firewall configuration or dynamic DNS.
- No UI changes.

## Constraints

- Rootless `--server` must not require root and writes only under `$HOME`.
- System apt paths use FHS; system service runs as dedicated `gpurun` user.
- Token files: mode 0600; system tokens owned by `gpurun` so the client launcher's owner/mode validation passes.
- Ports are fixed defaults `7070` (gRPC) and `8080` (dashboard).
- Keep same `gpurun-service` command surface and shell-free config validation.

## Approaches

Chosen: extend the existing packaging/linux scripts and add Debian maintainer scripts + systemd system units, while reusing the rootless installer with `--server` rendering an extra systemd user server unit. Alternatives (separate server package, container/debconf UI, TCP TLS setup) add packaging complexity outside the requested no-root/default-install behavior.

## Design

### System apt install

Package adds:

- `/usr/lib/systemd/system/gpurun-server.service`: runs as `gpurun`, `ExecStart=/usr/bin/gpurun serve --data-dir /var/lib/gpurun/server --listen :7070 --http-addr :8080 --allow-plaintext --worker-token-file /etc/gpurun/worker.token --submit-token-file /etc/gpurun/submit.token --view-token-file /etc/gpurun/view.token`, `Restart=on-failure`, `WantedBy=multi-user.target`.
- `/usr/lib/systemd/system/gpurun-worker.service`: runs as `gpurun`, `ExecStart=/usr/bin/gpurun-client-launcher` with `GPURUN_CONF=/etc/gpurun/client.conf`, `HOME=/var/lib/gpurun`, `After/Wants=gpurun-server.service`, `Restart=on-failure`, `RestartPreventExitStatus=78`, `TimeoutStopSec=90`, `WantedBy=multi-user.target`.
- `/usr/share/gpurun/org.gpurun.server.service.in` for rootless rendering.
- Maintainer scripts `postinst`, `prerm`, `postrm`.

`postinst` on `configure`:
1. Creates system group/user `gpurun` if missing (home `/var/lib/gpurun`, nologin).
2. Creates `/etc/gpurun`, `/var/lib/gpurun/server`, `/var/lib/gpurun/worker` owned by `gpurun`.
3. Generates `/etc/gpurun/{worker,submit,view}.token` if absent (32 random bytes, base64, mode 0600, owner `gpurun`); preserves existing tokens.
4. Writes `/etc/gpurun/client.conf` if absent: `SERVER=127.0.0.1:7070`, `TOKEN_FILE=/etc/gpurun/worker.token`, `INSECURE=1`, `NAME=local-cpu`, `CPU_SLOTS=<max(1,nproc/2)>`, `GPU_SLOTS=none`, `WORK_DIR=/var/lib/gpurun/worker`, `LOG_LEVEL=info`; preserved on upgrade.
5. Enables/restarts both services when systemd is running; otherwise skips with a message.
6. Writes `/etc/gpurun/server-info.txt` (0600 root) and prints the same summary: tokens, detected address(es), server/dashboard URLs, remote configure command.

`prerm` stops/disables on remove/deconfigure; `postrm` daemon-reloads, and on `purge` removes `/etc/gpurun`, `/var/lib/gpurun`, and the `gpurun` user/group.

### Rootless `gpurun-install --server`

- Usage `gpurun-install [--server] PATH.deb`; default remains client-only.
- With `--server`: after existing rootless file install, generate missing worker/submit/view tokens under `$CONFIG_DIR/gpurun` (default `~/.config/gpurun`), mode 0600, preserving existing.
- Render `~/.config/systemd/user/org.gpurun.server.service` from the template (gRPC `:7070`, dashboard `:8080`, data `~/.local/share/gpurun/server`, tokens under config dir, logs under state dir).
- If client config absent, write `SERVER=127.0.0.1:7070`, `INSECURE=1`, `NAME=local-cpu`, `CPU_SLOTS=<half cores min 1>`, `GPU_SLOTS=none`; preserve existing config.
- On upgrade stop running server/client units before replacing binaries and restart them afterwards; enable/start server then client.
- Print/write `server-info.txt` with tokens, address, URLs and remote configure command.
- `gpurun-service uninstall` also stops/removes `org.gpurun.server.service`; `--purge` removes submit/view tokens, server-info and server data.

### Build/tests/docs

- `build-deb.sh` stages new units/scripts/template, adds `DEBIAN/{postinst,prerm,postrm}` mode 755 and `Depends: passwd` if needed; verifies payload/scripts.
- Makefile `pkg-linux-deb` unchanged except rebuild includes new files.
- `test-install.sh` covers `--server` rootless flow/token preservation/printing/info file/uninstall.
- Add a system-script test harness where practical (temp root/fake commands or container) for postinst/prerm/postrm; at minimum shell syntax and package metadata/payload checks.
- Update `packaging/linux/README.md`, `README.txt`, `DIST.md`.
