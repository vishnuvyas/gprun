#!/bin/bash
# Tests for packaging/linux/{build-deb.sh,gpurun-install}: builds a synthetic .deb (fake gpurun
# executable) in a temp dir, verifies its Debian metadata/FHS payload, then exercises rootless
# install/upgrade/uninstall/--purge in an isolated temp HOME containing spaces and a literal ~.
# A fake systemctl records the binary hash at each command so upgrade ordering can be checked.
set -eu

SRC=$(cd "$(dirname "$0")" && pwd -P)
REPO_ROOT=$(cd "$SRC/../.." && pwd -P)
ROOT=$(mktemp -d "${TMPDIR:-/tmp}/gpurun-linux-install-test.XXXXXX")
trap 'rm -rf "$ROOT"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
assert_eq() { [ "$1" = "$2" ] || fail "$3: expected '$2', got '$1'"; }
assert_contains() { case $1 in *"$2"*) ;; *) fail "$3: missing '$2' in output:\n$1" ;; esac; }
assert_not_contains() { case $1 in *"$2"*) fail "$3: unexpected '$2' in output:\n$1" ;; esac; }
assert_file() { [ -e "$1" ] || fail "missing file: $1"; }
assert_no_file() { [ ! -e "$1" ] && [ ! -L "$1" ] || fail "unexpected file: $1"; }
sha() { sha256sum "$1" | cut -d' ' -f1; }

command -v dpkg-deb >/dev/null || fail "dpkg-deb is required for this test"
HOST_ARCH=$(dpkg --print-architecture)

run_ok() { # description command...
  local desc=$1
  shift
  local out rc
  set +e
  out=$("$@" 2>&1)
  rc=$?
  set -e
  [ "$rc" -eq 0 ] || { echo "$out" >&2; fail "$desc: exit $rc"; }
  RETURN_OUT=$out
}

expect_rc() { # want description command...
  local want=$1 desc=$2
  shift 2
  local out rc
  set +e
  out=$("$@" 2>&1)
  rc=$?
  set -e
  [ "$rc" -eq "$want" ] || { echo "$out" >&2; fail "$desc: expected exit $want, got $rc"; }
  RETURN_OUT=$out
}

expect_rc_stdin() { # want description input command...
  local want=$1 desc=$2 input=$3
  shift 3
  local out rc
  set +e
  out=$(printf '%s' "$input" | "$@" 2>&1)
  rc=$?
  set -e
  [ "$rc" -eq "$want" ] || { echo "$out" >&2; fail "$desc: expected exit $want, got $rc"; }
  RETURN_OUT=$out
}

make_fake_gpurun() { # FILE TAG
  cat >"$1" <<EOF
#!/bin/bash
echo "fake-gpurun $2 \$*"
EOF
  chmod 755 "$1"
}

build_deb() { # BIN OUT VERSION WORK
  local bin=$1 out=$2 version=$3 work=$4
  run_ok "build-deb $version" env \
    BIN="$bin" OUT="$out" VERSION="$version" PKG_ID=org.gpurun.client ARCH="$HOST_ARCH" WORK="$work" \
    bash "$SRC/build-deb.sh"
}

# ---- shell syntax --------------------------------------------------------------------------------
bash -n "$SRC/build-deb.sh"
bash -n "$SRC/gpurun-install"

# ---- build two .debs (upgrade uses a different binary and a v-prefixed version) ------------------
FAKE1="$ROOT/fake-gpurun-1"
FAKE2="$ROOT/fake-gpurun-2"
make_fake_gpurun "$FAKE1" one
make_fake_gpurun "$FAKE2" two
DEB1="$ROOT/out/gpurun_1.2.3-test_${HOST_ARCH}.deb"
DEB2="$ROOT/out/gpurun_v1.2.4-test_${HOST_ARCH}.deb"
build_deb "$FAKE1" "$DEB1" 1.2.3-test "$ROOT/work1"
assert_contains "$RETURN_OUT" "built $DEB1 (gpurun 1.2.3-test $HOST_ARCH" "build-deb output"
build_deb "$FAKE2" "$DEB2" v1.2.4-test "$ROOT/work2"
assert_contains "$RETURN_OUT" "built $DEB2 (gpurun 1.2.4-test $HOST_ARCH" "build-deb version sanitize"

# ---- reject shell metacharacters in PKG_ID / VERSION before substituting scripts ----------------
BAD_OUT="$ROOT/out/bad-inject.deb"
expect_rc 1 "reject unsafe PKG_ID" env \
  BIN="$FAKE1" OUT="$BAD_OUT" VERSION=1.0.0 PKG_ID='org.bad;touch /tmp/pwned' ARCH="$HOST_ARCH" WORK="$ROOT/workbadid" \
  bash "$SRC/build-deb.sh"
assert_contains "$RETURN_OUT" "PKG_ID must match" "unsafe PKG_ID message"
assert_no_file "$BAD_OUT"
expect_rc 1 "reject unsafe VERSION" env \
  BIN="$FAKE1" OUT="$BAD_OUT" VERSION='1.0.0;touch /tmp/pwned' PKG_ID=org.gpurun.client ARCH="$HOST_ARCH" WORK="$ROOT/workbadver" \
  bash "$SRC/build-deb.sh"
assert_contains "$RETURN_OUT" "VERSION must start" "unsafe VERSION message"
assert_no_file "$BAD_OUT"
expect_rc 1 "reject leading-shell VERSION" env \
  BIN="$FAKE1" OUT="$BAD_OUT" VERSION='$(touch /tmp/pwned)' PKG_ID=org.gpurun.client ARCH="$HOST_ARCH" WORK="$ROOT/workbadver2" \
  bash "$SRC/build-deb.sh"
assert_contains "$RETURN_OUT" "VERSION must start" "leading-shell VERSION message"
assert_no_file "$BAD_OUT"

# ---- dpkg-deb -I metadata and dpkg-deb -c FHS payload -------------------------------------------
info=$(dpkg-deb -I "$DEB1")
assert_contains "$info" "Package: gpurun" "control Package"
assert_contains "$info" "Version: 1.2.3-test" "control Version"
assert_contains "$info" "Architecture: $HOST_ARCH" "control Architecture"
assert_contains "$info" "Recommends:" "control Recommends"
assert_contains "$info" "libvulkan1" "control recommends libvulkan1"
depends=$(dpkg-deb -f "$DEB1" Depends)
case $depends in
  *libc6*) ;;
  *) fail "Depends must include libc6, got: $depends" ;;
esac
case $depends in
  *libgcc-s1*) ;;
  *) fail "Depends must include libgcc-s1, got: $depends" ;;
esac
case ", $depends," in
  *", passwd,"*) ;;
  *) fail "Depends must include passwd, got: $depends" ;;
esac
case $depends in
  *libvulkan1*) fail "libvulkan1 must be a recommendation, not a hard dependency: $depends" ;;
esac
[ "$(dpkg-deb -f "$DEB1" Package)" = gpurun ] || fail "wrong Package field"
[ "$(dpkg-deb -f "$DEB2" Version)" = 1.2.4-test ] || fail "v-prefixed version not sanitized"

listing=$(dpkg-deb -c "$DEB1")
for p in \
  ./usr/bin/gpurun \
  ./usr/bin/gpurun-client-launcher \
  ./usr/bin/gpurun-service \
  ./usr/lib/systemd/system/gpurun-server.service \
  ./usr/lib/systemd/system/gpurun-worker.service \
  ./usr/share/gpurun/client.conf.example \
  ./usr/share/gpurun/README.txt \
  ./usr/share/gpurun/org.gpurun.client.service.in \
  ./usr/share/gpurun/org.gpurun.server.service.in \
  ./usr/share/doc/gpurun/copyright \
  ./usr/share/doc/gpurun/README.md; do
  printf '%s\n' "$listing" | grep -Fq -- "$p" || fail "dpkg-deb -c missing $p"
done
for p in usr/bin/gpurun usr/bin/gpurun-client-launcher usr/bin/gpurun-service; do
  printf '%s\n' "$listing" | grep -Eq "^-rwxr-xr-x[[:space:]].*[[:space:]]\./$p$" || fail "$p is not executable in the package"
done
CTRL_DEB1="$ROOT/control1"
dpkg-deb -e "$DEB1" "$CTRL_DEB1"
for s in postinst prerm postrm; do
  [ -x "$CTRL_DEB1/$s" ] || fail "maintainer script $s is missing or not executable in the package"
done
# Metadata placeholders are substituted in the packaged service script.
dpkg-deb -x "$DEB1" "$ROOT/extract1"
grep -Fq 'PKG_ID=org.gpurun.client' "$ROOT/extract1/usr/bin/gpurun-service" || fail "PKG_ID not substituted"
grep -Fq 'PKG_VERSION=${GPURUN_PKG_VERSION:-1.2.3-test}' "$ROOT/extract1/usr/bin/gpurun-service" || fail "VERSION not substituted"
bash -n "$ROOT/extract1/usr/bin/gpurun-service"
bash -n "$ROOT/extract1/usr/bin/gpurun-client-launcher"

# ---- fake systemctl for rootless service calls ---------------------------------------------------
FAKEBIN="$ROOT/fakebin"
mkdir -p "$FAKEBIN"
cat >"$FAKEBIN/systemctl" <<'EOS'
#!/bin/bash
if [ "${1:-}" = "--user" ]; then shift; fi
cmd=${1:-}
case $cmd in
  is-active)
    for a in "$@"; do
      case " ${FAKE_SYSTEMCTL_INACTIVE_UNITS:-} " in
        *" $a "*) exit 3 ;;
      esac
    done
    exit 0
    ;;
  stop | start | enable | disable | daemon-reload | restart)
    log=${FAKE_SYSTEMCTL_LOG:?FAKE_SYSTEMCTL_LOG not set}
    if [ -n "${FAKE_GPURUN_PATH:-}" ] && [ -x "$FAKE_GPURUN_PATH" ]; then
      h=$(sha256sum "$FAKE_GPURUN_PATH" | cut -d' ' -f1)
    else
      h=missing
    fi
    # Also record a marker of the installed launcher so ordering can be checked.
    echo "$cmd $h" >>"$log"
    if [ -n "${FAKE_SYSTEMCTL_UNITLOG:-}" ]; then
      shift
      echo "$cmd $*" >>"$FAKE_SYSTEMCTL_UNITLOG"
    fi
    exit 0
    ;;
  *) exit 0 ;;
esac
EOS
chmod 755 "$FAKEBIN/systemctl"

# ---- fresh rootless install in a HOME with spaces and a literal ~ -------------------------------
H="$ROOT/home with space~tilde"
mkdir -p "$H"
PREFIX="$H/.local/share/gpurun"
BINDIR="$PREFIX/bin"
SHAREDIR="$PREFIX/share"
SVC="$BINDIR/gpurun-service"
LAUNCHER="$BINDIR/gpurun-client-launcher"
CFG_BASE="$H/xdg config"
STATE_BASE="$H/xdg state"
CONF_DIR="$CFG_BASE/gpurun"
CONF="$CONF_DIR/client.conf"
TOKEN="$CONF_DIR/worker.token"
LOGDIR="$STATE_BASE/gpurun"
UNIT="$CFG_BASE/systemd/user/org.gpurun.client.service"
SERVER_UNIT="$CFG_BASE/systemd/user/org.gpurun.server.service"
SUBMIT_TOKEN="$CONF_DIR/submit.token"
VIEW_TOKEN="$CONF_DIR/view.token"
SERVER_INFO="$CONF_DIR/server-info.txt"
SERVER_DATA="$H/.local/share/gpurun/server"
WORKER="$H/.gpurun/worker/id"
SLOG="$ROOT/systemctl.log"

export HOME="$H"
export XDG_CONFIG_HOME="$CFG_BASE"
export XDG_STATE_HOME="$STATE_BASE"
export PATH="$FAKEBIN:$PATH"
export FAKE_SYSTEMCTL_LOG="$SLOG"
export FAKE_GPURUN_PATH="$BINDIR/gpurun"
unset GPURUN_SERVICE_DRYRUN GPURUN_CONF GPURUN_PKG_VERSION

: >"$SLOG"
OUTSIDE="$ROOT/outside-tmp"
mkdir -p "$OUTSIDE"
run_ok "fresh install" env TMPDIR="$OUTSIDE" "$SRC/gpurun-install" "$DEB1"
assert_eq "$(find "$OUTSIDE" -mindepth 1 | wc -l | tr -d ' ')" "0" "fresh install wrote outside HOME/TMPDIR"
assert_contains "$RETURN_OUT" "installed gpurun 1.2.3-test to $PREFIX" "fresh install message"
assert_contains "$RETURN_OUT" "not configured or started" "fresh install unconfigured"
assert_not_contains "$RETURN_OUT" "stopping the existing" "fresh install must not stop anything"
assert_eq "$(wc -l <"$SLOG" | tr -d ' ')" "0" "fresh install must not call systemctl"
for f in gpurun gpurun-client-launcher gpurun-service; do
  assert_file "$BINDIR/$f"
  [ -x "$BINDIR/$f" ] || fail "$BINDIR/$f is not executable"
done
for f in client.conf.example README.txt org.gpurun.client.service.in; do
  assert_file "$SHAREDIR/$f"
done
assert_eq "$(sha "$BINDIR/gpurun")" "$(sha "$FAKE1")" "fresh installed binary"
assert_file "$UNIT"
grep -Fq "ExecStart=\"$BINDIR/gpurun-client-launcher\"" "$UNIT" || fail "unit ExecStart"
grep -Fq "WorkingDirectory=$PREFIX" "$UNIT" || fail "unit WorkingDirectory"
grep -Fq "Environment=\"HOME=$H\"" "$UNIT" || fail "unit HOME"
grep -Fq "Environment=\"GPURUN_CONF=$CONF\"" "$UNIT" || fail "unit config path"
grep -Fq "StandardOutput=append:$LOGDIR/client.out.log" "$UNIT" || fail "unit log path"
assert_file "$CONF"
assert_eq "$(stat -c %a "$CONF")" "600" "fresh config skeleton mode"
assert_no_file "$TOKEN"
assert_no_file "$SUBMIT_TOKEN"
assert_no_file "$VIEW_TOKEN"
assert_no_file "$SERVER_INFO"
assert_no_file "$SERVER_UNIT"
assert_no_file "$SERVER_DATA"
assert_file "$SHAREDIR/org.gpurun.server.service.in"
assert_file "$H/.local/bin/gpurun"
assert_file "$H/.local/bin/gpurun-service"
assert_eq "$(readlink "$H/.local/bin/gpurun")" "$BINDIR/gpurun" "gpurun symlink"
assert_eq "$(readlink "$H/.local/bin/gpurun-service")" "$BINDIR/gpurun-service" "gpurun-service symlink"
assert_file "$LOGDIR"
leftovers=$(find "$PREFIX" -maxdepth 1 -name '.install.*' -print)
[ -z "$leftovers" ] || fail "install temp dir left behind: $leftovers"

expect_rc 78 "launcher --check before configure" "$LAUNCHER" --check
assert_contains "$RETURN_OUT" "SERVER is not set" "unconfigured launcher message"
run_ok "symlinked status fresh" "$H/.local/bin/gpurun-service" status
assert_contains "$RETURN_OUT" "install:      rootless" "status fresh install mode"
assert_contains "$RETURN_OUT" "configured:   NO" "status fresh configured NO"
assert_contains "$RETURN_OUT" "unit:         $UNIT" "status fresh unit"
run_ok "version" "$BINDIR/gpurun-service" version
assert_contains "$RETURN_OUT" "org.gpurun.client 1.2.3-test" "service version"

# ---- configure, then upgrade an existing configured install ------------------------------------
expect_rc_stdin 0 "configure" $'secret-token\n' \
  "$SVC" configure --server 127.0.0.1:7070 --insecure --token-stdin --no-start
assert_file "$TOKEN"
assert_eq "$(stat -c %a "$CONF")" "600" "configured config mode"
assert_eq "$(stat -c %a "$TOKEN")" "600" "configured token mode"
mkdir -p "$H/.gpurun/worker" "$LOGDIR"
printf 'worker-id-123\n' >"$WORKER"
printf 'log line\n' >"$LOGDIR/client.out.log"
printf '# user marker stays across upgrades\n' >>"$CONF"
conf_before=$(sha "$CONF")
token_before=$(sha "$TOKEN")
worker_before=$(sha "$WORKER")
log_before=$(sha "$LOGDIR/client.out.log")
old_hash=$(sha "$BINDIR/gpurun")
new_hash=$(sha "$FAKE2")
[ "$old_hash" != "$new_hash" ] || fail "test binaries must differ"

: >"$SLOG"
run_ok "upgrade configured install" "$SRC/gpurun-install" "$DEB2"
assert_contains "$RETURN_OUT" "stopping the existing configured service for upgrade" "upgrade stop message"
assert_contains "$RETURN_OUT" "restarted the configured service" "upgrade restart message"
assert_eq "$(sha "$BINDIR/gpurun")" "$new_hash" "upgrade installed new binary"
grep -Fxq "stop $old_hash" "$SLOG" || fail "upgrade did not stop the service before replacing files"
grep -Fxq "start $new_hash" "$SLOG" || fail "upgrade did not start the service after replacing files"
stop_line=$(grep -n "^stop " "$SLOG" | head -n 1 | cut -d: -f1)
start_line=$(grep -n "^start " "$SLOG" | head -n 1 | cut -d: -f1)
[ "$stop_line" -lt "$start_line" ] || fail "upgrade stop was not before start"
assert_eq "$(sha "$CONF")" "$conf_before" "upgrade changed config"
assert_eq "$(sha "$TOKEN")" "$token_before" "upgrade changed token"
assert_eq "$(sha "$WORKER")" "$worker_before" "upgrade changed worker data"
assert_eq "$(sha "$LOGDIR/client.out.log")" "$log_before" "upgrade changed logs"
assert_eq "$(stat -c %a "$TOKEN")" "600" "upgrade changed token mode"
assert_file "$UNIT"
grep -Fq "ExecStart=\"$BINDIR/gpurun-client-launcher\"" "$UNIT" || fail "upgrade lost unit"
run_ok "version after upgrade" "$SVC" version
assert_contains "$RETURN_OUT" "org.gpurun.client v1.2.4-test" "upgraded service version"
run_ok "status after upgrade" "$SVC" status
assert_contains "$RETURN_OUT" "configured:   yes" "status configured after upgrade"

# ---- upgrade with an invalid config must not stop/start or touch config -------------------------
cp "$CONF" "$ROOT/valid-client.conf"
printf 'SERVER=not-a-host\n' >"$CONF"
chmod 600 "$CONF"
invalid_hash=$(sha "$CONF")
: >"$SLOG"
run_ok "upgrade invalid config" "$SRC/gpurun-install" "$DEB2"
assert_not_contains "$RETURN_OUT" "restarted the configured service" "invalid config must not be started"
assert_eq "$(wc -l <"$SLOG" | tr -d ' ')" "0" "invalid config upgrade must not call systemctl"
assert_eq "$(sha "$CONF")" "$invalid_hash" "invalid config changed by upgrade"
cp "$ROOT/valid-client.conf" "$CONF"
chmod 600 "$CONF"
assert_eq "$(sha "$CONF")" "$conf_before" "restored config hash"

# ---- non-purge uninstall removes program/unit/symlinks, keeps data -----------------------------
run_ok "uninstall" "$SVC" uninstall
assert_contains "$RETURN_OUT" "kept your data" "uninstall keep message"
assert_contains "$RETURN_OUT" "uninstalled org.gpurun.client.service" "uninstall message"
assert_no_file "$UNIT"
assert_no_file "$PREFIX"
assert_no_file "$H/.local/bin/gpurun"
assert_no_file "$H/.local/bin/gpurun-service"
assert_eq "$(sha "$CONF")" "$conf_before" "uninstall changed config"
assert_eq "$(sha "$TOKEN")" "$token_before" "uninstall changed token"
assert_eq "$(sha "$WORKER")" "$worker_before" "uninstall changed worker data"
assert_eq "$(sha "$LOGDIR/client.out.log")" "$log_before" "uninstall changed logs"

# ---- reinstall over kept data preserves config/token/worker, then purge removes everything ------
: >"$SLOG"
run_ok "reinstall over kept data" "$SRC/gpurun-install" "$DEB2"
assert_eq "$(wc -l <"$SLOG" | tr -d ' ')" "0" "reinstall over kept config must not call systemctl"
assert_eq "$(sha "$CONF")" "$conf_before" "reinstall changed config"
assert_eq "$(sha "$TOKEN")" "$token_before" "reinstall changed token"
assert_eq "$(sha "$WORKER")" "$worker_before" "reinstall changed worker data"
assert_file "$UNIT"
assert_file "$BINDIR/gpurun-service"
run_ok "uninstall --purge --yes" "$BINDIR/gpurun-service" uninstall --purge --yes
assert_contains "$RETURN_OUT" "purged configuration, token, logs and ~/.gpurun/worker" "purge message"
assert_no_file "$CONF"
assert_no_file "$TOKEN"
assert_no_file "$CONF_DIR"
assert_no_file "$LOGDIR"
assert_no_file "$WORKER"
assert_no_file "$H/.gpurun/worker"
assert_no_file "$PREFIX"
assert_no_file "$UNIT"
assert_no_file "$H/.local/bin/gpurun"
assert_no_file "$H/.local/bin/gpurun-service"

# ---- DRYRUN=1 works with the installer too (fresh install + upgrade) ----------------------------
HD="$ROOT/home dryrun"
mkdir -p "$HD"
: >"$SLOG"
run_ok "dryrun fresh install" env HOME="$HD" XDG_CONFIG_HOME="$HD/.config" XDG_STATE_HOME="$HD/.local/state" \
  PATH="$FAKEBIN:$PATH" FAKE_SYSTEMCTL_LOG="$SLOG" GPURUN_SERVICE_DRYRUN=1 \
  "$SRC/gpurun-install" "$DEB1"
assert_file "$HD/.local/share/gpurun/bin/gpurun-service"
assert_file "$HD/.config/systemd/user/org.gpurun.client.service"
expect_rc_stdin 0 "dryrun configure" $'dry-token\n' \
  env HOME="$HD" XDG_CONFIG_HOME="$HD/.config" XDG_STATE_HOME="$HD/.local/state" \
  GPURUN_SERVICE_DRYRUN=1 "$HD/.local/share/gpurun/bin/gpurun-service" \
  configure --server 127.0.0.1:7070 --insecure --token-stdin --no-start
run_ok "dryrun upgrade" env HOME="$HD" XDG_CONFIG_HOME="$HD/.config" XDG_STATE_HOME="$HD/.local/state" \
  PATH="$FAKEBIN:$PATH" FAKE_SYSTEMCTL_LOG="$SLOG" GPURUN_SERVICE_DRYRUN=1 \
  "$SRC/gpurun-install" "$DEB2"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user stop org.gpurun.client.service" "dryrun upgrade stop"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user start org.gpurun.client.service" "dryrun upgrade start"

# ---- rootless server install (--server) in a HOME with spaces and a literal ~ --------------------
HS="$ROOT/home server~tilde"
mkdir -p "$HS"
S_PREFIX="$HS/.local/share/gpurun"
S_BINDIR="$S_PREFIX/bin"
S_SHAREDIR="$S_PREFIX/share"
S_SVC="$S_BINDIR/gpurun-service"
S_LAUNCHER="$S_BINDIR/gpurun-client-launcher"
S_CFG_BASE="$HS/xdg config"
S_STATE_BASE="$HS/xdg state"
S_DATA_BASE="$HS/xdg data"
S_CONF_DIR="$S_CFG_BASE/gpurun"
S_CONF="$S_CONF_DIR/client.conf"
S_WORKER_TOKEN="$S_CONF_DIR/worker.token"
S_SUBMIT_TOKEN="$S_CONF_DIR/submit.token"
S_VIEW_TOKEN="$S_CONF_DIR/view.token"
S_INFO="$S_CONF_DIR/server-info.txt"
S_LOGDIR="$S_STATE_BASE/gpurun"
S_CLIENT_UNIT="$S_CFG_BASE/systemd/user/org.gpurun.client.service"
S_SERVER_UNIT="$S_CFG_BASE/systemd/user/org.gpurun.server.service"
S_SERVER_DATA="$S_DATA_BASE/gpurun/server"
S_SLOG="$ROOT/server-systemctl.log"
S_UNITLOG="$ROOT/server-units.log"
S_WORKER="$HS/.gpurun/worker/id"

server_env() {
  env HOME="$HS" XDG_CONFIG_HOME="$S_CFG_BASE" XDG_STATE_HOME="$S_STATE_BASE" XDG_DATA_HOME="$S_DATA_BASE" \
    PATH="$FAKEBIN:$PATH" FAKE_SYSTEMCTL_LOG="$S_SLOG" FAKE_SYSTEMCTL_UNITLOG="$S_UNITLOG" \
    FAKE_GPURUN_PATH="$S_BINDIR/gpurun" "$@"
}

online=$(getconf _NPROCESSORS_ONLN 2>/dev/null || nproc 2>/dev/null || echo 1)
case $online in '' | *[!0-9]* | 0) online=1 ;; esac
EXPECTED_CPU=$((online / 2))
[ "$EXPECTED_CPU" -ge 1 ] || EXPECTED_CPU=1

: >"$S_SLOG"
: >"$S_UNITLOG"
run_ok "fresh --server install" server_env "$SRC/gpurun-install" --server "$DEB1"
fresh_server_out=$RETURN_OUT
assert_contains "$fresh_server_out" "installed gpurun 1.2.3-test to $S_PREFIX (server + local CPU worker)" "server fresh install message"
for f in "$S_WORKER_TOKEN" "$S_SUBMIT_TOKEN" "$S_VIEW_TOKEN"; do
  assert_file "$f"
  assert_eq "$(stat -c %a "$f")" "600" "server token mode $f"
  [ -s "$f" ] || fail "server token is empty: $f"
  case $(cat "$f") in
    *[!A-Za-z0-9+/=]* | '') fail "server token is not base64: $f" ;;
  esac
  [ "$(printf '%s' "$(cat "$f")" | wc -c | tr -d ' ')" = 44 ] || fail "server token is not 32 random bytes base64: $f"
  case $(cat "$f") in *'=') ;; *) fail "server token missing base64 padding: $f" ;; esac
done
S_WORKER_VAL=$(cat "$S_WORKER_TOKEN")
S_SUBMIT_VAL=$(cat "$S_SUBMIT_TOKEN")
S_VIEW_VAL=$(cat "$S_VIEW_TOKEN")
[ "$S_WORKER_VAL" != "$S_SUBMIT_VAL" ] && [ "$S_WORKER_VAL" != "$S_VIEW_VAL" ] && [ "$S_SUBMIT_VAL" != "$S_VIEW_VAL" ] ||
  fail "server tokens are not distinct"
assert_file "$S_CONF"
assert_eq "$(stat -c %a "$S_CONF")" "600" "server client.conf mode"
grep -Fqx 'SERVER="127.0.0.1:7070"' "$S_CONF" || fail "server client.conf SERVER"
grep -Fqx 'INSECURE="1"' "$S_CONF" || fail "server client.conf INSECURE"
grep -Fqx 'NAME="local-cpu"' "$S_CONF" || fail "server client.conf NAME"
grep -Fqx "CPU_SLOTS=\"$EXPECTED_CPU\"" "$S_CONF" || fail "server client.conf CPU_SLOTS (wanted $EXPECTED_CPU)"
grep -Fqx 'GPU_SLOTS="none"' "$S_CONF" || fail "server client.conf GPU_SLOTS"
run_ok "server local launcher check" server_env "$S_LAUNCHER" --check
assert_contains "$RETURN_OUT" "client --server 127.0.0.1:7070" "server local launcher server"
assert_contains "$RETURN_OUT" "--insecure" "server local launcher insecure"
assert_contains "$RETURN_OUT" "--gpu-slots none" "server local launcher gpu none"
assert_file "$S_CLIENT_UNIT"
assert_file "$S_SERVER_UNIT"
assert_file "$S_SERVER_DATA"
for needle in \
  "ExecStart=\"$S_BINDIR/gpurun\" serve --data-dir \"$S_SERVER_DATA\" --listen :7070 --http-addr :8080 --allow-plaintext --worker-token-file \"$S_CONF_DIR/worker.token\" --submit-token-file \"$S_CONF_DIR/submit.token\" --view-token-file \"$S_CONF_DIR/view.token\"" \
  "Environment=\"HOME=$HS\"" \
  "Environment=\"XDG_CONFIG_HOME=$S_CFG_BASE\"" \
  "Environment=\"XDG_STATE_HOME=$S_STATE_BASE\"" \
  "Restart=on-failure" \
  "RestartSec=20" \
  "StandardOutput=append:$S_LOGDIR/server.out.log" \
  "StandardError=append:$S_LOGDIR/server.err.log" \
  "WantedBy=default.target"; do
  grep -Fq -- "$needle" "$S_SERVER_UNIT" || fail "server unit missing: $needle"
done
assert_file "$S_INFO"
assert_eq "$(stat -c %a "$S_INFO")" "600" "server-info mode"
assert_contains "$(cat "$S_INFO")" "$S_WORKER_VAL" "server-info worker token"
assert_contains "$(cat "$S_INFO")" "$S_SUBMIT_VAL" "server-info submit token"
assert_contains "$(cat "$S_INFO")" "$S_VIEW_VAL" "server-info view token"
assert_contains "$(cat "$S_INFO")" ":7070" "server-info gRPC port"
assert_contains "$(cat "$S_INFO")" "http://" "server-info dashboard URL"
assert_contains "$(cat "$S_INFO")" ":8080" "server-info dashboard port"
assert_contains "$(cat "$S_INFO")" "gpurun-service configure --server " "server-info configure command"
assert_contains "$(cat "$S_INFO")" ":7070 --insecure --token-stdin" "server-info configure insecure token stdin"
assert_contains "$fresh_server_out" "$S_WORKER_VAL" "fresh server stdout worker token"
assert_contains "$fresh_server_out" "$S_SUBMIT_VAL" "fresh server stdout submit token"
assert_contains "$fresh_server_out" "$S_VIEW_VAL" "fresh server stdout view token"
assert_contains "$fresh_server_out" "gpurun-service configure --server " "fresh server stdout configure command"
assert_contains "$fresh_server_out" ":7070 --insecure --token-stdin" "fresh server stdout insecure configure"
assert_contains "$fresh_server_out" "http://" "fresh server stdout dashboard URL"
while IFS= read -r info_line || [ -n "$info_line" ]; do
  [ -z "$info_line" ] && continue
  assert_contains "$fresh_server_out" "$info_line" "server-info line printed to stdout"
done <"$S_INFO"
grep -Fq "start org.gpurun.server.service" "$S_UNITLOG" || fail "fresh --server did not start server unit"
grep -Fq "start org.gpurun.client.service" "$S_UNITLOG" || fail "fresh --server did not start client unit"
grep -Fq "daemon-reload" "$S_UNITLOG" || fail "fresh --server did not daemon-reload"
assert_not_contains "$(cat "$S_UNITLOG")" "stop " "fresh --server must not stop units"
srv_start_line=$(grep -n '^start org.gpurun.server.service$' "$S_UNITLOG" | head -n 1 | cut -d: -f1)
cli_start_line=$(grep -n '^start org.gpurun.client.service$' "$S_UNITLOG" | head -n 1 | cut -d: -f1)
[ -n "$srv_start_line" ] && [ -n "$cli_start_line" ] && [ "$srv_start_line" -lt "$cli_start_line" ] ||
  fail "server unit was not started before client unit"

# Mark user data and verify upgrade preserves every token/config/data file.
printf '# user marker stays across server upgrades\n' >>"$S_CONF"
mkdir -p "$S_SERVER_DATA" "$S_LOGDIR" "$HS/.gpurun/worker"
printf 'server-data-marker\n' >"$S_SERVER_DATA/marker"
printf 'server-log-line\n' >"$S_LOGDIR/server.out.log"
printf 'server-err-line\n' >"$S_LOGDIR/server.err.log"
printf 'worker-id-123\n' >"$S_WORKER"
s_conf_before=$(sha "$S_CONF")
s_worker_before=$(sha "$S_WORKER_TOKEN")
s_submit_before=$(sha "$S_SUBMIT_TOKEN")
s_view_before=$(sha "$S_VIEW_TOKEN")
s_data_before=$(sha "$S_SERVER_DATA/marker")
s_log_before=$(sha "$S_LOGDIR/server.out.log")
s_worker_data_before=$(sha "$S_WORKER")
s_old_hash=$(sha "$S_BINDIR/gpurun")
s_new_hash=$(sha "$FAKE2")

: >"$S_SLOG"
: >"$S_UNITLOG"
run_ok "upgrade --server (flag after path)" server_env "$SRC/gpurun-install" "$DEB2" --server
assert_contains "$RETURN_OUT" "stopping the existing configured service for upgrade" "server upgrade client stop message"
assert_contains "$RETURN_OUT" "stopping the existing server service for upgrade" "server upgrade server stop message"
assert_contains "$RETURN_OUT" "started the server service" "server upgrade server start message"
assert_contains "$RETURN_OUT" "restarted the configured service" "server upgrade client start message"
assert_contains "$RETURN_OUT" "$S_WORKER_VAL" "server upgrade prints preserved worker token"
assert_eq "$(sha "$S_BINDIR/gpurun")" "$s_new_hash" "server upgrade installed new binary"
assert_eq "$(sha "$S_CONF")" "$s_conf_before" "server upgrade changed config"
assert_eq "$(sha "$S_WORKER_TOKEN")" "$s_worker_before" "server upgrade changed worker token"
assert_eq "$(sha "$S_SUBMIT_TOKEN")" "$s_submit_before" "server upgrade changed submit token"
assert_eq "$(sha "$S_VIEW_TOKEN")" "$s_view_before" "server upgrade changed view token"
assert_eq "$(sha "$S_SERVER_DATA/marker")" "$s_data_before" "server upgrade changed server data"
assert_eq "$(sha "$S_LOGDIR/server.out.log")" "$s_log_before" "server upgrade changed server logs"
assert_eq "$(sha "$S_WORKER")" "$s_worker_data_before" "server upgrade changed worker data"
for f in "$S_WORKER_TOKEN" "$S_SUBMIT_TOKEN" "$S_VIEW_TOKEN"; do
  assert_eq "$(stat -c %a "$f")" "600" "server upgrade token mode $f"
done
assert_eq "$(stat -c %a "$S_INFO")" "600" "server upgrade server-info mode"
assert_contains "$(cat "$S_INFO")" "$S_WORKER_VAL" "server upgrade info preserved worker token"
assert_contains "$(cat "$S_INFO")" "$S_SUBMIT_VAL" "server upgrade info preserved submit token"
assert_contains "$(cat "$S_INFO")" "$S_VIEW_VAL" "server upgrade info preserved view token"
grep -Fxq "stop $s_old_hash" "$S_SLOG" || fail "server upgrade did not stop old units before replacing files"
grep -Fxq "start $s_new_hash" "$S_SLOG" || fail "server upgrade did not start new units after replacing files"
last_stop_line=$(grep -n '^stop ' "$S_SLOG" | tail -n 1 | cut -d: -f1)
first_start_line=$(grep -n "^start $s_new_hash\$" "$S_SLOG" | head -n 1 | cut -d: -f1)
[ -n "$last_stop_line" ] && [ -n "$first_start_line" ] && [ "$last_stop_line" -lt "$first_start_line" ] ||
  fail "server upgrade stop was not before start"
[ "$(grep -c "^stop $s_old_hash\$" "$S_SLOG")" -ge 2 ] || fail "server upgrade did not stop both client and server"
[ "$(grep -c "^start $s_new_hash\$" "$S_SLOG")" -ge 2 ] || fail "server upgrade did not start both server and client"
grep -Fxq "stop org.gpurun.server.service" "$S_UNITLOG" || fail "server upgrade did not stop server unit"
grep -Fxq "start org.gpurun.server.service" "$S_UNITLOG" || fail "server upgrade did not start server unit"
grep -Fxq "stop org.gpurun.client.service" "$S_UNITLOG" || fail "server upgrade did not stop client unit"
grep -Fxq "start org.gpurun.client.service" "$S_UNITLOG" || fail "server upgrade did not start client unit"
u_srv_start=$(grep -n '^start org.gpurun.server.service$' "$S_UNITLOG" | head -n 1 | cut -d: -f1)
u_cli_start=$(grep -n '^start org.gpurun.client.service$' "$S_UNITLOG" | head -n 1 | cut -d: -f1)
[ "$u_srv_start" -lt "$u_cli_start" ] || fail "server upgrade did not start server before client"

# ---- rootless server uninstall removes units/program; --purge removes server data/tokens too ----
: >"$S_UNITLOG"
run_ok "server uninstall" server_env "$S_SVC" uninstall
assert_contains "$RETURN_OUT" "uninstalled org.gpurun.server.service" "server uninstall message"
assert_contains "$RETURN_OUT" "kept your data" "server uninstall keep message"
assert_no_file "$S_SERVER_UNIT"
assert_no_file "$S_CLIENT_UNIT"
assert_no_file "$S_PREFIX"
assert_file "$S_CONF"
assert_file "$S_WORKER_TOKEN"
assert_file "$S_SUBMIT_TOKEN"
assert_file "$S_VIEW_TOKEN"
assert_file "$S_INFO"
assert_file "$S_SERVER_DATA/marker"
assert_file "$S_LOGDIR/server.out.log"
assert_file "$S_WORKER"
grep -Fxq "stop org.gpurun.server.service" "$S_UNITLOG" || fail "server uninstall did not stop server unit"
grep -Fxq "disable org.gpurun.server.service" "$S_UNITLOG" || fail "server uninstall did not disable server unit"

# Reinstall over kept data preserves tokens/config/data, then purge removes server files too.
: >"$S_SLOG"
: >"$S_UNITLOG"
run_ok "server reinstall over kept data" server_env "$SRC/gpurun-install" --server "$DEB2"
assert_eq "$(sha "$S_CONF")" "$s_conf_before" "server reinstall changed config"
assert_eq "$(sha "$S_WORKER_TOKEN")" "$s_worker_before" "server reinstall changed worker token"
assert_eq "$(sha "$S_SUBMIT_TOKEN")" "$s_submit_before" "server reinstall changed submit token"
assert_eq "$(sha "$S_VIEW_TOKEN")" "$s_view_before" "server reinstall changed view token"
assert_eq "$(sha "$S_SERVER_DATA/marker")" "$s_data_before" "server reinstall changed server data"
assert_file "$S_SERVER_UNIT"
run_ok "server uninstall --purge --yes" server_env "$S_BINDIR/gpurun-service" uninstall --purge --yes
assert_contains "$RETURN_OUT" "purged configuration, token, logs and ~/.gpurun/worker" "server purge message"
assert_no_file "$S_CONF"
assert_no_file "$S_WORKER_TOKEN"
assert_no_file "$S_SUBMIT_TOKEN"
assert_no_file "$S_VIEW_TOKEN"
assert_no_file "$S_INFO"
assert_no_file "$S_CONF_DIR"
assert_no_file "$S_LOGDIR"
assert_no_file "$S_SERVER_DATA"
assert_no_file "$S_DATA_BASE/gpurun"
assert_no_file "$S_PREFIX"
assert_no_file "$S_CLIENT_UNIT"
assert_no_file "$S_SERVER_UNIT"
assert_no_file "$S_WORKER"
assert_no_file "$S_BINDIR"

# ---- DRYRUN=1 with --server installs files/tokens/units and only prints systemctl ---------------
HDS="$ROOT/home dryrun server~"
mkdir -p "$HDS"
S_DRYLOG="$ROOT/dryrun-server-systemctl.log"
: >"$S_DRYLOG"
run_ok "dryrun fresh --server install" env \
  HOME="$HDS" XDG_CONFIG_HOME="$HDS/.config" XDG_STATE_HOME="$HDS/.local/state" XDG_DATA_HOME="$HDS/.local/share" \
  PATH="$FAKEBIN:$PATH" FAKE_SYSTEMCTL_LOG="$S_DRYLOG" GPURUN_SERVICE_DRYRUN=1 \
  "$SRC/gpurun-install" "$DEB1" --server
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user enable org.gpurun.server.service" "dryrun server enable"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user start org.gpurun.server.service" "dryrun server start"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user start org.gpurun.client.service" "dryrun server client start"
assert_file "$HDS/.local/share/gpurun/bin/gpurun-service"
assert_file "$HDS/.config/systemd/user/org.gpurun.server.service"
assert_file "$HDS/.config/systemd/user/org.gpurun.client.service"
assert_file "$HDS/.config/gpurun/worker.token"
assert_file "$HDS/.config/gpurun/submit.token"
assert_file "$HDS/.config/gpurun/view.token"
assert_file "$HDS/.config/gpurun/server-info.txt"
assert_eq "$(wc -l <"$S_DRYLOG" | tr -d ' ')" "0" "dryrun --server must not invoke systemctl"
dry_worker_before=$(sha "$HDS/.config/gpurun/worker.token")
dry_submit_before=$(sha "$HDS/.config/gpurun/submit.token")
dry_view_before=$(sha "$HDS/.config/gpurun/view.token")
dry_conf_before=$(sha "$HDS/.config/gpurun/client.conf")
run_ok "dryrun --server upgrade" env \
  HOME="$HDS" XDG_CONFIG_HOME="$HDS/.config" XDG_STATE_HOME="$HDS/.local/state" XDG_DATA_HOME="$HDS/.local/share" \
  PATH="$FAKEBIN:$PATH" FAKE_SYSTEMCTL_LOG="$S_DRYLOG" GPURUN_SERVICE_DRYRUN=1 \
  "$SRC/gpurun-install" "$DEB2" --server
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user stop org.gpurun.server.service" "dryrun server upgrade stop"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user stop org.gpurun.client.service" "dryrun server upgrade client stop"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user start org.gpurun.server.service" "dryrun server upgrade start"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user start org.gpurun.client.service" "dryrun server upgrade client start"
assert_eq "$(sha "$HDS/.config/gpurun/worker.token")" "$dry_worker_before" "dryrun server upgrade changed worker token"
assert_eq "$(sha "$HDS/.config/gpurun/submit.token")" "$dry_submit_before" "dryrun server upgrade changed submit token"
assert_eq "$(sha "$HDS/.config/gpurun/view.token")" "$dry_view_before" "dryrun server upgrade changed view token"
assert_eq "$(sha "$HDS/.config/gpurun/client.conf")" "$dry_conf_before" "dryrun server upgrade changed config"
assert_eq "$(wc -l <"$S_DRYLOG" | tr -d ' ')" "0" "dryrun server upgrade must not invoke systemctl"

# ---- client-only-to---server conversion and inactive-server upgrade ------------------------------
HC="$ROOT/home convert server~tilde"
mkdir -p "$HC"
C_PREFIX="$HC/.local/share/gpurun"
C_BINDIR="$C_PREFIX/bin"
C_SVC="$C_BINDIR/gpurun-service"
C_LAUNCHER="$C_BINDIR/gpurun-client-launcher"
C_CFG_BASE="$HC/xdg config"
C_STATE_BASE="$HC/xdg state"
C_DATA_BASE="$HC/xdg data"
C_CONF_DIR="$C_CFG_BASE/gpurun"
C_CONF="$C_CONF_DIR/client.conf"
C_WORKER_TOKEN="$C_CONF_DIR/worker.token"
C_SUBMIT_TOKEN="$C_CONF_DIR/submit.token"
C_VIEW_TOKEN="$C_CONF_DIR/view.token"
C_INFO="$C_CONF_DIR/server-info.txt"
C_LOGDIR="$C_STATE_BASE/gpurun"
C_CLIENT_UNIT="$C_CFG_BASE/systemd/user/org.gpurun.client.service"
C_SERVER_UNIT="$C_CFG_BASE/systemd/user/org.gpurun.server.service"
C_SERVER_DATA="$C_DATA_BASE/gpurun/server"
C_SLOG="$ROOT/convert-systemctl.log"
C_UNITLOG="$ROOT/convert-units.log"
conv_env() {
  env HOME="$HC" XDG_CONFIG_HOME="$C_CFG_BASE" XDG_STATE_HOME="$C_STATE_BASE" XDG_DATA_HOME="$C_DATA_BASE" \
    PATH="$FAKEBIN:$PATH" FAKE_SYSTEMCTL_LOG="$C_SLOG" FAKE_SYSTEMCTL_UNITLOG="$C_UNITLOG" \
    FAKE_GPURUN_PATH="$C_BINDIR/gpurun" "$@"
}

: >"$C_SLOG"
: >"$C_UNITLOG"
run_ok "client-only install before conversion" conv_env "$SRC/gpurun-install" "$DEB1"
assert_file "$C_CONF"
assert_no_file "$C_SERVER_UNIT"
assert_no_file "$C_SERVER_DATA"
expect_rc 78 "conversion skeleton unconfigured" conv_env "$C_LAUNCHER" --check
assert_contains "$RETURN_OUT" "SERVER is not set" "conversion skeleton message"

: >"$C_SLOG"
: >"$C_UNITLOG"
run_ok "client-only to --server conversion" conv_env "$SRC/gpurun-install" --server "$DEB1"
assert_contains "$RETURN_OUT" "replacing unconfigured $C_CONF with the local CPU worker configuration" "conversion noticed unset config"
assert_contains "$RETURN_OUT" "replaced $C_CONF with local CPU worker config (CPU_SLOTS=$EXPECTED_CPU, GPU_SLOTS=none)" "conversion replaced config"
assert_contains "$RETURN_OUT" "started the local worker client service" "conversion client start message"
grep -Fqx 'SERVER="127.0.0.1:7070"' "$C_CONF" || fail "converted client.conf SERVER"
grep -Fqx 'INSECURE="1"' "$C_CONF" || fail "converted client.conf INSECURE"
grep -Fqx 'NAME="local-cpu"' "$C_CONF" || fail "converted client.conf NAME"
grep -Fqx "CPU_SLOTS=\"$EXPECTED_CPU\"" "$C_CONF" || fail "converted client.conf CPU_SLOTS"
grep -Fqx 'GPU_SLOTS="none"' "$C_CONF" || fail "converted client.conf GPU_SLOTS"
assert_eq "$(stat -c %a "$C_CONF")" "600" "converted client.conf mode"
for f in "$C_WORKER_TOKEN" "$C_SUBMIT_TOKEN" "$C_VIEW_TOKEN"; do
  assert_file "$f"
  assert_eq "$(stat -c %a "$f")" "600" "conversion token mode $f"
done
assert_file "$C_SERVER_UNIT"
assert_file "$C_CLIENT_UNIT"
assert_file "$C_INFO"
assert_file "$C_SERVER_DATA"
assert_eq "$(stat -c %a "$C_INFO")" "600" "conversion server-info mode"
run_ok "conversion launcher check" conv_env "$C_LAUNCHER" --check
assert_contains "$RETURN_OUT" "OK: " "conversion launcher check output"
grep -Fxq "start org.gpurun.server.service" "$C_UNITLOG" || fail "conversion did not start server unit"
grep -Fxq "start org.gpurun.client.service" "$C_UNITLOG" || fail "conversion did not start client unit"
c_srv_start=$(grep -n '^start org.gpurun.server.service$' "$C_UNITLOG" | head -n 1 | cut -d: -f1)
c_cli_start=$(grep -n '^start org.gpurun.client.service$' "$C_UNITLOG" | head -n 1 | cut -d: -f1)
[ -n "$c_srv_start" ] && [ -n "$c_cli_start" ] && [ "$c_srv_start" -lt "$c_cli_start" ] ||
  fail "conversion did not start server before client"
assert_not_contains "$(cat "$C_UNITLOG")" "stop " "conversion must not stop unconfigured client"

c_conf_before=$(sha "$C_CONF")
c_worker_before=$(sha "$C_WORKER_TOKEN")
c_submit_before=$(sha "$C_SUBMIT_TOKEN")
c_view_before=$(sha "$C_VIEW_TOKEN")
c_old_hash=$(sha "$C_BINDIR/gpurun")
c_new_hash=$(sha "$FAKE2")
: >"$C_SLOG"
: >"$C_UNITLOG"
run_ok "inactive server upgrade" conv_env FAKE_SYSTEMCTL_INACTIVE_UNITS=org.gpurun.server.service \
  "$SRC/gpurun-install" "$DEB2" --server
assert_contains "$RETURN_OUT" "restarted the configured service" "inactive server upgrade restarts client"
assert_not_contains "$RETURN_OUT" "stopping the existing server service for upgrade" "inactive server upgrade must not stop server"
assert_not_contains "$RETURN_OUT" "started the server service" "inactive server upgrade must not start server"
assert_eq "$(sha "$C_BINDIR/gpurun")" "$c_new_hash" "inactive server upgrade installed new binary"
assert_eq "$(sha "$C_CONF")" "$c_conf_before" "inactive server upgrade changed config"
assert_eq "$(sha "$C_WORKER_TOKEN")" "$c_worker_before" "inactive server upgrade changed worker token"
assert_eq "$(sha "$C_SUBMIT_TOKEN")" "$c_submit_before" "inactive server upgrade changed submit token"
assert_eq "$(sha "$C_VIEW_TOKEN")" "$c_view_before" "inactive server upgrade changed view token"
assert_file "$C_SERVER_UNIT"
assert_file "$C_INFO"
assert_eq "$(stat -c %a "$C_INFO")" "600" "inactive server upgrade server-info mode"
assert_not_contains "$(cat "$C_UNITLOG")" "org.gpurun.server.service" "inactive server upgrade must not call systemctl for server"
grep -Fxq "stop org.gpurun.client.service" "$C_UNITLOG" || fail "inactive server upgrade did not stop client"
grep -Fxq "start org.gpurun.client.service" "$C_UNITLOG" || fail "inactive server upgrade did not start client"
grep -Fxq "stop $c_old_hash" "$C_SLOG" || fail "inactive server upgrade did not stop old client"
grep -Fxq "start $c_new_hash" "$C_SLOG" || fail "inactive server upgrade did not start new client"

# Invalid client.conf with --server is kept, warned about, and the local worker is not started.
printf 'SERVER=not-a-host\n' >"$C_CONF"
chmod 600 "$C_CONF"
c_invalid_before=$(sha "$C_CONF")
: >"$C_SLOG"
: >"$C_UNITLOG"
run_ok "--server upgrade with invalid client.conf" conv_env "$SRC/gpurun-install" "$DEB2" --server
assert_contains "$RETURN_OUT" "WARNING: kept existing invalid $C_CONF" "invalid server config warning"
assert_contains "$RETURN_OUT" "local worker was not configured or started" "invalid server local worker warning"
assert_eq "$(sha "$C_CONF")" "$c_invalid_before" "--server changed invalid client.conf"
assert_not_contains "$(cat "$C_UNITLOG")" "start org.gpurun.client.service" "invalid server config must not start client"
assert_not_contains "$(cat "$C_UNITLOG")" "stop org.gpurun.client.service" "invalid server config must not stop client"

# ---- error handling: not a deb, bad args, unresolvable HOME -------------------------------------
expect_rc 2 "missing argument" "$SRC/gpurun-install"
assert_contains "$RETURN_OUT" "usage:" "missing argument usage"
expect_rc 2 "--server without path" "$SRC/gpurun-install" --server
assert_contains "$RETURN_OUT" "usage:" "--server missing path usage"
expect_rc 2 "unknown flag" "$SRC/gpurun-install" --bogus "$DEB1"
assert_contains "$RETURN_OUT" "usage:" "unknown flag usage"
assert_contains "$RETURN_OUT" "unknown option" "unknown flag message"
expect_rc 2 "two package paths" "$SRC/gpurun-install" "$DEB1" "$DEB2"
assert_contains "$RETURN_OUT" "usage:" "two package paths usage"
run_ok "help" "$SRC/gpurun-install" --help
assert_contains "$RETURN_OUT" "usage: gpurun-install [--server] PATH.deb" "help usage with --server"
printf 'not a deb\n' >"$ROOT/bad.deb"
expect_rc 1 "invalid deb" "$SRC/gpurun-install" "$ROOT/bad.deb"
assert_contains "$RETURN_OUT" "not a Debian package" "invalid deb message"
if [ "$HOST_ARCH" != arm64 ]; then
  DEBBAD="$ROOT/out/gpurun_bad_arm64.deb"
  run_ok "build wrong-arch deb" env \
    BIN="$FAKE1" OUT="$DEBBAD" VERSION=1.0.0 PKG_ID=org.gpurun.client ARCH=arm64 WORK="$ROOT/workbad" \
    bash "$SRC/build-deb.sh"
  expect_rc 1 "wrong architecture" "$SRC/gpurun-install" "$DEBBAD"
  assert_contains "$RETURN_OUT" "does not match this host" "wrong architecture message"
fi

# ---- failed HOME resolution must abort, not continue with empty HOME_DIR ------------------------
NOGETENT="$ROOT/nogetent"
mkdir -p "$NOGETENT"
cat >"$NOGETENT/getent" <<'EOS'
#!/bin/bash
exit 1
EOS
chmod 755 "$NOGETENT/getent"
expect_rc 1 "gpurun-service HOME failure" \
  env -u HOME -u XDG_CONFIG_HOME -u XDG_STATE_HOME PATH="$NOGETENT:$PATH" "$SRC/gpurun-service" version
assert_contains "$RETURN_OUT" "cannot determine your home directory" "service HOME failure message"
expect_rc 1 "gpurun-install HOME failure" \
  env -u HOME -u XDG_CONFIG_HOME -u XDG_STATE_HOME PATH="$NOGETENT:$PATH" "$SRC/gpurun-install" "$DEB1"
assert_contains "$RETURN_OUT" "cannot determine your home directory" "installer HOME failure message"

# ---- Makefile LINUX_ARCH guard and GOARCH wiring ------------------------------------------------
run_ok "make linux-check host arch" make -s -C "$REPO_ROOT" linux-check LINUX_ARCH="$HOST_ARCH"
WRONG_ARCH=arm64
[ "$HOST_ARCH" = arm64 ] && WRONG_ARCH=amd64
expect_rc 2 "make pkg-linux-deb wrong arch" make -s -C "$REPO_ROOT" pkg-linux-deb LINUX_ARCH="$WRONG_ARCH"
assert_contains "$RETURN_OUT" "does not match host architecture" "Makefile wrong-arch message"
assert_no_file "$REPO_ROOT/dist/gpurun_$(git -C "$REPO_ROOT" describe --tags --always --dirty 2>/dev/null || echo dev)_${WRONG_ARCH}.deb"
run_ok "make dry-run GOARCH" make -s -n -C "$REPO_ROOT" pkg-linux-deb LINUX_ARCH="$HOST_ARCH"
assert_contains "$RETURN_OUT" "GOARCH=$HOST_ARCH go build" "Makefile GOARCH wiring"

echo "PASS: linux deb build and rootless install tests"
