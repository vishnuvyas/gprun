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
  ./usr/share/gpurun/client.conf.example \
  ./usr/share/gpurun/README.txt \
  ./usr/share/gpurun/org.gpurun.client.service.in \
  ./usr/share/doc/gpurun/copyright \
  ./usr/share/doc/gpurun/README.md; do
  printf '%s\n' "$listing" | grep -Fq -- "$p" || fail "dpkg-deb -c missing $p"
done
for p in usr/bin/gpurun usr/bin/gpurun-client-launcher usr/bin/gpurun-service; do
  printf '%s\n' "$listing" | grep -Eq "^-rwxr-xr-x[[:space:]].*[[:space:]]\./$p$" || fail "$p is not executable in the package"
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
  is-active) exit 0 ;;
  stop | start | enable | disable | daemon-reload | restart)
    log=${FAKE_SYSTEMCTL_LOG:?FAKE_SYSTEMCTL_LOG not set}
    if [ -n "${FAKE_GPURUN_PATH:-}" ] && [ -x "$FAKE_GPURUN_PATH" ]; then
      h=$(sha256sum "$FAKE_GPURUN_PATH" | cut -d' ' -f1)
    else
      h=missing
    fi
    # Also record a marker of the installed launcher so ordering can be checked.
    echo "$cmd $h" >>"$log"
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

# ---- error handling: not a deb, bad args, unresolvable HOME -------------------------------------
expect_rc 2 "missing argument" "$SRC/gpurun-install"
assert_contains "$RETURN_OUT" "usage:" "missing argument usage"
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
