# Linux Server-Mode Install Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make both the system `.deb` install and `gpurun-install --server` launch a server on all interfaces plus a local CPU-only worker with 50% of cores, and print tokens/connection details for configuring other machines.

**Architecture:** Extend `packaging/linux` scripts: rootless `gpurun-install --server` renders a systemd user server unit and configures tokens/local worker; the Debian package adds systemd system units and maintainer scripts that create a `gpurun` user, tokens, client config, and enabled services. Shared behavior is token generation, half-core CPU slot calculation, loopback client config, and connection-info printing.

**Tech Stack:** Bash, systemd system/user units, Debian maintainer scripts, `dpkg-deb`, Go/cgo gpurun binary.

**Spec:** `docs/superpowers/specs/2026-12-30-linux-server-install-design.md`

## Global Constraints

- Rootless mode writes only under `$HOME`; no root.
- Server listens on all interfaces: gRPC `:7070`, dashboard `:8080`, `--allow-plaintext` with token files.
- Local worker: `SERVER=127.0.0.1:7070`, `INSECURE=1`, `GPU_SLOTS=none`, `CPU_SLOTS=max(1, online_cores/2)`.
- Tokens: `/etc/gpurun/{worker,submit,view}.token` for system install owned `gpurun:gpurun` mode 0600; rootless under `$CONFIG_DIR/gpurun` mode 0600. Preserve existing tokens/config on upgrade.
- Print worker/submit/view tokens, detected host address(es), server/dashboard URLs, and `gpurun-service configure --server HOST:7070 --token-stdin`; also save `server-info.txt` mode 0600.
- Non-purge uninstall preserves tokens/config/data; `--purge` removes them (rootless) or apt purge removes system data/user.
- Existing client-only rootless `gpurun-install PATH.deb` remains unchanged.

## Review Focus

- Paths with spaces/literal `~` in `$HOME`: no unquoted expansions or sed delimiter bugs.
- System client launcher enforces token owner/mode: `/etc/gpurun/worker.token` must be owned by `gpurun` with mode 0600.
- Reinstall/upgrade must not regenerate tokens or overwrite client config; service stop/restart must leave systemd enabled.
- `postinst` must be safe in containers/chroots without systemd as well as normal Debian systems; `prerm`/`postrm` must not delete user data on remove.
- Default install must not hang apt if a port is in use; it should start what it can and report status clearly.

---

### Task 1: Rootless `--server` install and server/user-service plumbing

**Files:**
- Create: `packaging/linux/org.gpurun.server.service.in`
- Modify: `packaging/linux/gpurun-install`
- Modify: `packaging/linux/gpurun-service`
- Modify: `packaging/linux/test-install.sh`
- Modify: `packaging/linux/test-service.sh`
- Modify: `packaging/linux/README.md`, `README.txt` (rootless server docs)
- Reference: `packaging/linux/org.gpurun.client.service.in`, `packaging/linux/gpurun-client-launcher`

**Interfaces:**
- `gpurun-install [--server] PATH.deb`; `--server` can appear before or after the path; unknown flags exit 2 with usage.
- `gpurun-service _install-server-unit`: renders `$UNIT_DIR/org.gpurun.server.service` from `org.gpurun.server.service.in` with BINDIR, data dir (`$DTDIR/gpurun/server` where `DTDIR=${XDG_DATA_HOME:-$HOME/.local/share}`), config dir, log dir, HOME; verifies template exists.
- `gpurun-service uninstall [--purge]` stops/disables/removes `org.gpurun.server.service` too; `--purge` removes `submit.token`, `view.token`, `server-info.txt`, server data dir and server logs.
- Rootless server tokens: `$CONFIG_DIR/gpurun/worker.token` (existing default token), `submit.token`, `view.token`; generate missing only, mode 0600, 32 random bytes base64.
- Rootless `--server` creates `client.conf` only if absent with `SERVER=127.0.0.1:7070`, `INSECURE=1`, `NAME=local-cpu`, `CPU_SLOTS=<half>`, `GPU_SLOTS=none`; renders server & client units, runs systemctl --user daemon-reload/enable/start (honoring `GPURUN_SERVICE_DRYRUN=1`), stops/restarts active units on upgrade.
- `server-info.txt` at `$CONFIG_DIR/gpurun/server-info.txt` includes tokens, detected IP(s)/server:7070, dashboard URL, and remote configure command; print same to stdout.

- [ ] **Step 1:** Add server unit template with `:7070`, `:8080`, `--allow-plaintext`, token file paths, data dir, logs; `Restart=on-failure`, `RestartSec=20`.
- [ ] **Step 2:** Implement `_install-server-unit`, token/config/start/upgrade/info logic and `uninstall` server cleanup in `gpurun-install`/`gpurun-service`; preserve client-only behavior without `--server`.
- [ ] **Step 3:** Extend tests in isolated temp `HOME` (including spaces/literal `~`) with fake `systemctl` or `GPURUN_SERVICE_DRYRUN=1`: fresh `--server` install, tokens/modes/slots/unit paths, info output, upgrade preserving tokens/config and restarting, client-only path unchanged, uninstall removes server unit and purge removes server data/tokens.
- [ ] **Step 4:** Run `bash -n` and both test scripts; fix failures and commit.

### Task 2: System `.deb` auto server+client, maintainer scripts, tests and docs

**Files:**
- Create: `packaging/linux/gpurun-server.service`
- Create: `packaging/linux/gpurun-worker.service`
- Create: `packaging/linux/postinst`
- Create: `packaging/linux/prerm`
- Create: `packaging/linux/postrm`
- Create: `packaging/linux/test-system.sh`
- Modify: `packaging/linux/build-deb.sh`
- Modify: `packaging/linux/README.md`, `README.txt`, `DIST.md`
- Modify: `packaging/linux/test-install.sh` (package payload expectations if needed)

**Interfaces:**
- System units shipped at `/usr/lib/systemd/system/gpurun-server.service` and `gpurun-worker.service`.
- `gpurun-server.service`: `User=gpurun`, `Group=gpurun`, `StateDirectory=gpurun`, `ExecStart=/usr/bin/gpurun serve --data-dir /var/lib/gpurun/server --listen :7070 --http-addr :8080 --allow-plaintext --worker-token-file /etc/gpurun/worker.token --submit-token-file /etc/gpurun/submit.token --view-token-file /etc/gpurun/view.token`, `Restart=on-failure`, `RestartSec=20`, `After=network-online.target`, `Wants=network-online.target`, `[Install] WantedBy=multi-user.target`.
- `gpurun-worker.service`: `User=gpurun`, `Group=gpurun`, `ExecStart=/usr/bin/gpurun-client-launcher`, `Environment=HOME=/var/lib/gpurun`, `Environment=GPURUN_CONF=/etc/gpurun/client.conf`, `Environment=XDG_CONFIG_HOME=/var/lib/gpurun/.config` (or equivalent consistent with launcher), `After=gpurun-server.service`, `Wants=gpurun-server.service`, `Restart=on-failure`, `RestartSec=20`, `RestartPreventExitStatus=78`, `TimeoutStopSec=90`, `[Install] WantedBy=multi-user.target`.
- `postinst` creates `gpurun` system user/group, `/etc/gpurun` and `/var/lib/gpurun/{server,worker}` owned `gpurun`, tokens (worker/submit/view 0600 gpurun), `/etc/gpurun/client.conf` if absent with half cores/GPU none/loopback localhost, reloads/enables/restarts units when systemd works, writes `/etc/gpurun/server-info.txt` (0600) and prints connection info + tokens + remote configure command. Make it testable via a fake-root/dry-run mechanism without affecting host dirs.
- `prerm` stops/disables on remove/deconfigure; `postrm` daemon-reloads and on purge removes `/etc/gpurun`, `/var/lib/gpurun`, and `gpurun` user/group.
- `build-deb.sh` stages units under `usr/lib/systemd/system/`, maintainer scripts under `DEBIAN/` mode 755, template `org.gpurun.server.service.in` under `usr/share/gpurun/`, verifies listing; control `Depends` includes `passwd` if useradd/groupadd used; version substitution where needed.
- `test-system.sh`: test postinst/prerm/postrm in an isolated temp root with fake `useradd`/`groupadd`/`userdel`/`groupdel`/`systemctl`/`nproc` to verify tokens/config/slots/info/printing, preservation on rerun, disable/stop on prerm, purge cleanup; plus shell syntax and package metadata/payload checks.

- [ ] **Step 1:** Add system units and maintainer scripts with fake-root test hooks limited to test env (no effect in normal apt run).
- [ ] **Step 2:** Update `build-deb.sh` to stage/verify new files and metadata; ensure `test-install.sh` still passes with updated package contents.
- [ ] **Step 3:** Add/run `test-system.sh` covering fresh configure, upgrade preservation, no-systemd path, prerm stop/disable, postrm purge cleanup, and info/token output.
- [ ] **Step 4:** Update `packaging/linux/README.md`, `README.txt`, `DIST.md` with apt-install default behavior, paths, tokens/info, service management (`systemctl status gpurun-server gpurun-worker`), rootless `--server`, ports/plaintext caveat, upgrade/uninstall/purge.
- [ ] **Step 5:** Run `bash -n`, `test-service.sh`, `test-install.sh`, `test-system.sh`, `make pkg-linux-deb`, `dpkg-deb -I/-c`; inspect that package includes units/scripts. Commit.

## Final Verification

- `git diff --check`; `bash -n` all packaging/linux scripts and maintainer scripts.
- Run all Linux packaging test scripts.
- Build real `.deb`; verify payload includes units/postinst/prerm/postrm and control metadata.
- Optionally smoke-test rootless `--server` in temp HOME against a loopback server on alternate ports only if test hooks allow; avoid disturbing any real server/ports.
