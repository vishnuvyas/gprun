# macOS package and per-user launchd service

`make pkg-macos` builds a `.pkg` that installs the gpurun client **for the current user only** (no root, no
admin password) and runs it as a launchd **LaunchAgent**. Everything below was exercised on macOS 26.7 / Apple
silicon with `installer -pkg ... -target CurrentUserHomeDirectory`.

## Build

```sh
make pkg-macos              # dist/gpurun-<version>-<arch>.pkg for this Mac (arm64 or x86_64), Metal GPU build (cgo)
make pkg-macos-universal    # dist/gpurun-<version>-universal.pkg: arm64 + x86_64 slices joined with lipo
make clean-pkg-macos        # removes build/macos and dist
```

The binary is built exactly like `make build` (cgo, so the wgpu-native/Metal backend is linked in) plus
`-ldflags "-X main.version=<version>"`, so `gpurun workers` shows the package version. The universal build
cross-compiles each slice with `CC="clang -arch X"` (cogentcore/webgpu ships the wgpu-native library for both
darwin architectures); only the arm64 slice was run with a GPU, the x86_64 slice was checked to start under Rosetta.

| variable | default | meaning |
|---|---|---|
| `VERSION` | `git describe --tags --always --dirty` | in the file name, receipt, scripts, `gpurun workers` |
| `PKG_ID` | `org.gpurun.client` | package identifier (receipt name) |
| `LAUNCHD_LABEL` | `org.gpurun.client` | launchd label and plist file name |
| `MACOS_PKG_DIR` / `MACOS_BUILD_DIR` | `dist` / `build/macos` | output / scratch directories |
| `CODESIGN_IDENTITY` | ad-hoc (`-`) | `codesign` identity for the binary (see Signing) |
| `SIGN_IDENTITY_INSTALLER` | unset (unsigned pkg) | `productsign` identity ("Developer ID Installer: ...") |
| `NOTARIZE=1`, `NOTARY_PROFILE` | unset | `xcrun notarytool submit --wait` + `stapler staple` (needs a signed pkg) |

Files here: `build-pkg.sh` (called by make), `distribution.xml.in`, `org.gpurun.client.plist.in`,
`gpurun-client-launcher`, `gpurun-service`, `client.conf.example`, `scripts/{preinstall,postinstall}`,
`resources/*.html`, `README.txt` (installed copy of the user instructions). `@LAUNCHD_LABEL@`, `@PKG_ID@`,
`@VERSION@` are substituted at build time.

## What is installed where

| path (all under your home) | what |
|---|---|
| `~/Library/Application Support/gpurun/bin/gpurun` | the client and CLI |
| `.../bin/gpurun-client-launcher` | what launchd runs: parses `client.conf`, `exec`s `gpurun client` |
| `.../bin/gpurun-service` | `status start stop restart logs rotate configure uninstall version` |
| `.../client.conf` | settings; created by postinstall only if absent, never overwritten |
| `.../worker.token` | worker token, mode 0600, written by `gpurun-service configure --token-stdin` |
| `.../share/`, `.../README.txt` | plist template, `client.conf.example`, instructions |
| `~/Library/LaunchAgents/org.gpurun.client.plist` | the service, rendered with absolute paths by postinstall |
| `~/Library/Logs/gpurun/` | `client.out.log`, `client.err.log` (+`.1 .2 .3`), `install.log` |
| `~/.local/bin/gpurun`, `gpurun-service` | symlinks, created only where the name is free |
| `~/.gpurun/worker` | worker id, blob cache, spool: created by the client, kept on upgrade and uninstall |
| `~/Library/Receipts/org.gpurun.client.{plist,bom}` | the installer receipt (user domain) |

Why `~/Library/Application Support/gpurun/bin` and not `~/.local/bin`: it is the conventional per-user program
location on macOS, it is the home of the package's other files, and an installer receipt/uninstall can own it as
a unit. The cost is a space in the path (everything is quoted; launchd takes `ProgramArguments` as an array).
`~/.local/bin` is not on a default macOS PATH, hence only symlinks there; add `export PATH="$HOME/.local/bin:$PATH"`
to your shell profile to type `gpurun` and `gpurun-service`.

### How the "no root" part works

`distribution.xml` has `<domains enable_anywhere="false" enable_currentUserHome="true" enable_localSystem="false"/>`
(these attributes are the ones in Apple's distribution XML reference; the installer accepted the package with
`-target CurrentUserHomeDirectory`. The GUI installer's "Install for me only" screen and the refusal of
`-target /` follow from them but were not exercised), the component payload is rooted at `Library/Application Support/gpurun/...`
with `--install-location /` (in a home-domain install `/` is your home), and the component's `PackageInfo` is
patched from `auth="root"` to `auth="none"` (pkgbuild always writes `root`, which makes Installer ask for an
administrator). Scripts run as **you** (uid 503, `HOME` correct, `TMPDIR=/private/tmp/PKInstallSandbox.*/tmp`
as seen in `install.log`); the scripts still resolve the home via `dscl` if `$HOME` is not a directory you own,
and re-exec as the console user in `launchctl asuser` if they are ever run as root.

## First setup

A fresh install is **not running**: it has no server address. Starting it would only crash-loop.

```sh
gpurun-service configure --server HOST:PORT --token-stdin     # paste the worker token, Return, Ctrl-D
# private CA:  --ca /path/ca.pem        loopback test server:  --server 127.0.0.1:7070 --insecure --no-token
gpurun-service start        # (configure offers to start it when run on a terminal; --start/--no-start)
gpurun-service status
```

`configure` validates the whole result (it runs the launcher in `--check` mode on a temp copy) before replacing
`client.conf`, writes the token with `umask 077` (never on a command line), and only changes the keys you pass.

### client.conf

`KEY=VALUE`, one per line, `#` comments. **No shell is involved**: the launcher reads the file line by line,
accepts only whitelisted keys, validates each value against a strict pattern, and passes the result to
`gpurun client` as separate `argv` words, so `$(...)`, backticks, `;`, newlines and quotes in a value are rejected
or inert (tested). Invalid file: the launcher logs why, **unloads its own job** and exits 78, so there is no restart
loop; `gpurun-service status` shows the message.

`SERVER` (required, `HOST:PORT`), `TOKEN_FILE` (default `worker.token` next to the config; must be yours, mode
0600, non-empty), `NO_TOKEN=1` (server started with `--insecure-no-auth`), `CA_FILE`, `TLS_SERVER_NAME`, `INSECURE=1`
(plaintext; **only accepted for a loopback SERVER**), `NAME`, `CPU_SLOTS` (`auto`|1..1024), `RESERVE_CORES`,
`GPU_SLOTS` (`auto`|`none`|`0,1`), `WORK_DIR`, `LOG_LEVEL`, `ALLOW_SLEEP=1`, `EXTRA_ARGS` (space-separated
words of `A-Za-z0-9_.=:/,@+%-` only, e.g. `--label rack=desk --cache-size 10GiB`). `client.conf.example` documents each.

## The LaunchAgent

| key | value | why |
|---|---|---|
| `RunAtLoad` | true | start at login / bootstrap |
| `KeepAlive` | `SuccessfulExit=false` | restart after a crash, `kill -9` or non-zero exit; not after exit 0 |
| `ThrottleInterval` | 20 | launchd waits until 20 s after a start before restarting; a job that ran longer is restarted at once (observed: `kill -9` of a long-running client was back in ~5 s) |
| `ProcessType` | `Interactive` | no launchd CPU/IO throttling. `Background` and `Adaptive` let launchd demote a compute worker (and GPU work with it); the client's `caffeinate` only prevents idle sleep, not scheduler throttling. Switch to `Adaptive` in the plist if the worker should yield to your foreground work |
| `Nice` | 0 | |
| `ExitTimeOut` | 60 | see below |
| `AbandonProcessGroup` | false (default) | when the client exits launchd kills the rest of its process group, so `caffeinate -w` cannot outlive it |
| `LimitLoadToSessionType` | `Aqua` | needs the user's GUI session (`gui/<uid>`) |
| `EnvironmentVariables` | `HOME`, `PATH=/usr/bin:/bin:/usr/sbin:/sbin` | launchd does not expand `~` or `$HOME` in any plist key; all paths are absolute |

**Shutdown.** `gpurun client` drains on SIGTERM: checkpoint-capable jobs get 3/4 of its 2 min shutdown grace
(90 s) to stop and be re-queued with their checkpoint, the others are cancelled (DIST.md 16.3). launchd's default
`ExitTimeOut` is 20 s and **launchd silently caps it at 60 s** (measured: 45 -> 45, 100 -> 60, 150 -> 60), so
60 is the most this plist can ask for. A job that needs more than 60 s to stop is killed with the client and the
server re-queues it from its last (periodic) checkpoint. For a clean hand-over drain first:
`gpurun workers drain NAME --migrate`, then `gpurun-service stop`. A `--shutdown-grace` client flag matched to
60 s would remove the mismatch; that is a Go change and was not made.

**Honest limits.** A LaunchAgent runs only while you are **logged in** at the console (or the session still
exists after fast user switching). It does not run at the login window, after logout, or after a reboot until
someone logs in (turn on automatic login if the Mac should start working unattended). Over plain SSH there is
no `gui/<uid>` domain to bootstrap into. A root `LaunchDaemon` (runs at boot, no login) needs root to install
and is out of scope. The client's `caffeinate` assertion stops idle sleep, not lid-close sleep on a laptop.

## Upgrade

Install the new package again (double-click, or `installer -pkg X.pkg -target CurrentUserHomeDirectory`).
`preinstall` boots out a loaded service (remembering that it ran); the installer replaces the program files;
`postinstall` re-renders the plist (picks up new template changes), leaves `client.conf`, `worker.token` and
`~/.gpurun/worker` alone, and, if `client.conf` is valid, boots the service out/in again. An unconfigured
install stays unloaded. The worker id is unchanged across upgrades (verified). The installer replaces files in
place after the service is stopped; it does not do a rename-swap of the binary.

## Logs

launchd writes the client's stdout/stderr to `~/Library/Logs/gpurun/client.{out,err}.log` (the client logs to
stderr). `gpurun-service logs [-f] [-n N]` tails both. There is no per-user newsyslog, and the client does not rotate
its own output, so: the launcher **copy-truncates at every start** when a file exceeds 10 MiB (3 generations), and
`gpurun-service rotate` does the same on demand (copy-truncate is safe because launchd opens with `O_APPEND`).
A client that runs for months at `info` level can grow the file in between; `status` flags files over 50 MiB.
Set `LOG_LEVEL=warn` to log much less. `install.log` records what each install script saw (uid, HOME).

## Uninstall

macOS packages have no uninstaller; `gpurun-service uninstall` is the supported way.

```sh
gpurun-service uninstall             # stop, remove plist, program, symlinks; KEEPS client.conf, worker.token, logs, ~/.gpurun/worker
gpurun-service uninstall --purge     # also deletes those (types "yes" to confirm; --yes skips the prompt)
```

Receipts: a user-domain install records its receipt under the volume `$HOME`, not `/`, so
`pkgutil --pkgs` (volume `/`) does not list it. Use `pkgutil --pkg-info org.gpurun.client --volume ~`,
`pkgutil --files org.gpurun.client --volume ~` and `pkgutil --forget org.gpurun.client --volume ~` (uninstall does
the last one). The receipt is `~/Library/Receipts/org.gpurun.client.{plist,bom}`.
launchd keeps a per-user override record once a service has been enabled/disabled
(`launchctl print-disabled gui/$(id -u) | grep gpurun` may show `"org.gpurun.client" => enabled` after an
uninstall); it is harmless and not removable with launchctl.

## Signing, Gatekeeper, quarantine

* **Binary.** `go build` on arm64 produces a linker-signed ad-hoc Mach-O; `lipo` output and x86_64 slices are
  unsigned. `build-pkg.sh` always re-signs the packaged binary (`codesign --force --sign -`), which is enough for
  launchd and for running it locally (verified). A downloaded binary still needs the quarantine rules below.
  With `CODESIGN_IDENTITY` set it signs with `--options runtime --timestamp` (needed for notarization).
* **Package.** The default is unsigned. `SIGN_IDENTITY_INSTALLER` runs `productsign`; `NOTARIZE=1 NOTARY_PROFILE=...`
  then runs `notarytool submit --wait` and `stapler staple`. **This signing and notarization path is wired but was
  not run** (no certificates available; the keychain was not touched).
* **Quarantine.** A `.pkg` downloaded with a browser carries `com.apple.quarantine`; an unsigned one is blocked by
  Gatekeeper on double-click ("cannot be opened because it is from an unidentified developer"). Either right-click
  > Open (then Open again), allow it in System Settings > Privacy & Security, or `xattr -d com.apple.quarantine
  gpurun-*.pkg`. `installer` on the command line does not check quarantine. Files copied over `scp`/`rsync` are not
  quarantined.

## Troubleshooting

* `gpurun-service status` first: configured? loaded? last log lines.
* `launchctl print gui/$(id -u)/org.gpurun.client` shows `state`, `runs`, `last exit code`, `exit timeout`. "Could
  not find service ... in domain" means not loaded (stopped, never started, or unloaded by the launcher after a
  configuration error: read `client.err.log`).
* `Bootstrap failed: 5: Input/output error`: a stale or half-loaded job or a bad plist. `gpurun-service stop`
  (bootout), `plutil -lint ~/Library/LaunchAgents/org.gpurun.client.plist`, `gpurun-service start`.
* `service already loaded` (launchctl error 37 on some versions; not reproduced here): it is loaded; `gpurun-service restart`.
* `Bootstrap failed: 125` / `Domain does not support specified action` (expected from the documented behaviour, not reproduced): no GUI session for your uid (SSH only,
  or logged out). Log in at the console.
* `Boot-out failed: 3: No such process`: it was not loaded; harmless.
* "token file ... has mode 644": `chmod 600 ~/Library/"Application Support"/gpurun/worker.token`.
* "INSECURE=1 ... only allowed for a loopback SERVER": plaintext to a remote server is refused; give `CA_FILE`.
* `Permission denied` running the launcher: files must be executable and owned by you (reinstall the pkg).
* Nothing happens after `installer`: it is installed but unconfigured on purpose; see First setup.
* The service does not come back after a reboot until you log in (see limits).
* Wrong or empty `HOME` inside an install script: see `install.log` (the scripts resolve it through `dscl`).
