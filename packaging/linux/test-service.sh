#!/bin/bash
# Tests for packaging/linux/{gpurun-client-launcher,gpurun-service} using an isolated temp HOME
# containing spaces and GPURUN_SERVICE_DRYRUN=1 (no real systemd user manager is touched).
set -eu

SRC=$(cd "$(dirname "$0")" && pwd -P)
ROOT=$(mktemp -d "${TMPDIR:-/tmp}/gpurun-linux-test.XXXXXX")
trap 'rm -rf "$ROOT"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
assert_eq() { [ "$1" = "$2" ] || fail "$3: expected '$2', got '$1'"; }
assert_contains() { case $1 in *"$2"*) ;; *) fail "$3: missing '$2' in output:\n$1" ;; esac; }
assert_file() { [ -e "$1" ] || fail "missing file: $1"; }
assert_no_file() { [ ! -e "$1" ] || fail "unexpected file: $1"; }
sha() { sha256sum "$1" | cut -d' ' -f1; }

H="$ROOT/home with space"
PREFIX="$H/.local/share/gpurun"
BINDIR="$PREFIX/bin"
SUPPORT="$PREFIX/share"
SVC="$BINDIR/gpurun-service"
LAUNCHER="$BINDIR/gpurun-client-launcher"

install_tree() { # home
  local h=$1
  mkdir -p "$h/.local/share/gpurun/bin" "$h/.local/share/gpurun/share" "$h/.local/bin"
  cp "$SRC/gpurun-client-launcher" "$SRC/gpurun-service" "$h/.local/share/gpurun/bin/"
  chmod 755 "$h/.local/share/gpurun/bin/gpurun-client-launcher" "$h/.local/share/gpurun/bin/gpurun-service"
  cp "$SRC/client.conf.example" "$SRC/README.txt" "$SRC/org.gpurun.client.service.in" "$h/.local/share/gpurun/share/"
  cat >"$h/.local/share/gpurun/bin/gpurun" <<'EOF'
#!/bin/bash
echo "fake-gpurun $*"
EOF
  chmod 755 "$h/.local/share/gpurun/bin/gpurun"
  ln -sfn "$h/.local/share/gpurun/bin/gpurun" "$h/.local/bin/gpurun"
  ln -sfn "$h/.local/share/gpurun/bin/gpurun-service" "$h/.local/bin/gpurun-service"
}

install_tree "$H"

export HOME="$H"
export XDG_CONFIG_HOME="$H/xdg config"
export XDG_STATE_HOME="$H/xdg state"
export GPURUN_SERVICE_DRYRUN=1
unset GPURUN_CONF GPURUN_PKG_VERSION

CFG_BASE="$XDG_CONFIG_HOME"
CONF_DIR="$CFG_BASE/gpurun"
CONF="$CONF_DIR/client.conf"
TOKEN="$CONF_DIR/worker.token"
LOGDIR="$XDG_STATE_HOME/gpurun"
UNIT_DIR="$CFG_BASE/systemd/user"
UNIT="$UNIT_DIR/org.gpurun.client.service"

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

# ---- fresh install: unconfigured, unit rendered with absolute paths ------------------------------
run_ok "conf-state fresh" "$SVC" _conf-state
assert_eq "$RETURN_OUT" "unset" "conf-state fresh"

run_ok "version" "$SVC" version
assert_contains "$RETURN_OUT" "org.gpurun.client" "version"

run_ok "status fresh" "$SVC" status
assert_contains "$RETURN_OUT" "configured:   NO" "status fresh"
assert_contains "$RETURN_OUT" "unit:         $UNIT" "status fresh unit path"

expect_rc 78 "launcher --check without config" "$LAUNCHER" --check
assert_contains "$RETURN_OUT" "SERVER is not set" "launcher missing config message"

run_ok "_install-unit before configure" "$SVC" _install-unit
assert_file "$UNIT"
for needle in \
  "ExecStart=\"$BINDIR/gpurun-client-launcher\"" \
  "WorkingDirectory=$PREFIX" \
  "Environment=\"HOME=$H\"" \
  "Environment=\"GPURUN_CONF=$CONF\"" \
  "Restart=on-failure" \
  "RestartSec=20" \
  "TimeoutStopSec=90" \
  "RestartPreventExitStatus=78" \
  "StandardOutput=append:$LOGDIR/client.out.log" \
  "StandardError=append:$LOGDIR/client.err.log" \
  "WantedBy=default.target"; do
  grep -Fq -- "$needle" "$UNIT" || fail "unit missing: $needle"
done

# ---- launcher rejects unknown keys and control characters (same parser as macOS) ------------------
BAD="$ROOT/bad.conf"
printf 'SERVER=127.0.0.1:7070\nINSECURE=1\nNO_TOKEN=1\nBOGUS=1\n' >"$BAD"
expect_rc 78 "launcher unknown key" "$LAUNCHER" --check --conf "$BAD"
assert_contains "$RETURN_OUT" "unknown key" "launcher unknown key message"
printf 'SERVER=127.0.0.1:7070\nINSECURE=1\nNO_TOKEN=1\nNAME=bad\001name\n' >"$BAD"
expect_rc 78 "launcher control char" "$LAUNCHER" --check --conf "$BAD"
assert_contains "$RETURN_OUT" "control character" "launcher control char message"

# ---- configure with token on stdin ---------------------------------------------------------------
expect_rc_stdin 0 "configure with token stdin" $'s3cret-token\n' \
  "$SVC" configure --server 127.0.0.1:7070 --insecure --token-stdin --no-start
assert_contains "$RETURN_OUT" "wrote $CONF" "configure output"
assert_contains "$RETURN_OUT" "wrote $TOKEN" "configure output token"
assert_contains "$RETURN_OUT" "not started" "configure output"
assert_file "$CONF"
assert_file "$TOKEN"
assert_eq "$(stat -c %a "$CONF")" "600" "config mode"
assert_eq "$(stat -c %a "$TOKEN")" "600" "token mode"
assert_eq "$(cat "$TOKEN")" "s3cret-token" "token content"
grep -Fqx 'SERVER="127.0.0.1:7070"' "$CONF" || fail "config missing SERVER"
grep -Fqx 'INSECURE="1"' "$CONF" || fail "config missing INSECURE"
if grep -Eq '^[[:space:]]*(TOKEN_FILE|NO_TOKEN)=' "$CONF"; then fail "config still has TOKEN_FILE/NO_TOKEN"; fi

run_ok "conf-state configured" "$SVC" _conf-state
assert_eq "$RETURN_OUT" "ok" "conf-state configured"

run_ok "launcher --check default path" "$LAUNCHER" --check
assert_contains "$RETURN_OUT" "OK: " "launcher default check"
assert_contains "$RETURN_OUT" "client --server 127.0.0.1:7070" "launcher command"
assert_contains "$RETURN_OUT" "--insecure" "launcher command"
assert_contains "$RETURN_OUT" "--token-file" "launcher command"

# ---- validation failure leaves config and token untouched ----------------------------------------
conf_before=$(sha "$CONF")
token_before=$(sha "$TOKEN")
expect_rc_stdin 1 "configure invalid server" $'other-token\n' \
  "$SVC" configure --server 'not a host' --token-stdin --no-start
assert_contains "$RETURN_OUT" "was not changed" "configure invalid message"
assert_eq "$(sha "$CONF")" "$conf_before" "config changed after failed configure"
assert_eq "$(sha "$TOKEN")" "$token_before" "token changed after failed configure"
leftovers=$(find "$CONF_DIR" -maxdepth 1 -type f ! -name client.conf ! -name worker.token)
[ -z "$leftovers" ] || fail "temp files left after failed configure: $leftovers"

# ---- start / status / logs / rotate / restart / stop ---------------------------------------------
run_ok "start" "$SVC" start
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user daemon-reload" "start daemon-reload"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user enable org.gpurun.client.service" "start enable"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user start org.gpurun.client.service" "start start"
assert_contains "$RETURN_OUT" "started org.gpurun.client.service" "start message"

run_ok "status configured" "$SVC" status
assert_contains "$RETURN_OUT" "configured:   yes" "status configured"
assert_contains "$RETURN_OUT" "binary:       $BINDIR/gpurun" "status binary"
assert_contains "$RETURN_OUT" "config:       $CONF" "status config"
assert_contains "$RETURN_OUT" "unit:         $UNIT" "status unit"
assert_contains "$RETURN_OUT" "dry-run" "status dryrun"

assert_no_file "$LOGDIR/client.out.log"
expect_rc 1 "logs without files" "$SVC" logs
mkdir -p "$LOGDIR"
printf 'out-line\n' >"$LOGDIR/client.out.log"
printf 'err-line\n' >"$LOGDIR/client.err.log"
run_ok "logs" "$SVC" logs -n 5
assert_contains "$RETURN_OUT" "out-line" "logs out"
assert_contains "$RETURN_OUT" "err-line" "logs err"
run_ok "status logs" "$SVC" status
assert_contains "$RETURN_OUT" "out-line" "status last log lines"

run_ok "rotate 1" "$SVC" rotate
assert_contains "$RETURN_OUT" "rotated $LOGDIR/client.out.log" "rotate message"
assert_file "$LOGDIR/client.out.log.1"
assert_eq "$(stat -c %s "$LOGDIR/client.out.log")" "0" "rotate truncates"
run_ok "rotate 2" "$SVC" rotate
assert_file "$LOGDIR/client.out.log.2"
assert_contains "$(cat "$LOGDIR/client.out.log.2")" "out-line" "rotate second generation"

run_ok "restart" "$SVC" restart
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user daemon-reload" "restart daemon-reload"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user restart org.gpurun.client.service" "restart command"
assert_contains "$RETURN_OUT" "restarted org.gpurun.client.service" "restart message"

run_ok "stop" "$SVC" stop
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user stop org.gpurun.client.service" "stop command"
assert_contains "$RETURN_OUT" "stopped" "stop message"
run_ok "stop --disable" "$SVC" stop --disable
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user stop org.gpurun.client.service" "stop --disable stop"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user disable org.gpurun.client.service" "stop --disable disable"
assert_contains "$RETURN_OUT" "disabled" "stop --disable message"

# ---- upgrade (replace scripts + re-render unit) preserves config/token ---------------------------
conf_before=$(sha "$CONF")
token_before=$(sha "$TOKEN")
cp "$SRC/gpurun-client-launcher" "$SRC/gpurun-service" "$BINDIR/"
chmod 755 "$BINDIR/gpurun-client-launcher" "$BINDIR/gpurun-service"
run_ok "_install-unit upgrade" "$SVC" _install-unit
assert_file "$UNIT"
assert_eq "$(sha "$CONF")" "$conf_before" "config changed on upgrade"
assert_eq "$(sha "$TOKEN")" "$token_before" "token changed on upgrade"
grep -Fq "ExecStart=\"$BINDIR/gpurun-client-launcher\"" "$UNIT" || fail "unit not re-rendered after upgrade"

# ---- non-purge uninstall removes program/unit/symlinks, keeps data -------------------------------
mkdir -p "$H/.gpurun/worker"
printf 'worker-id\n' >"$H/.gpurun/worker/id"
assert_file "$H/.local/bin/gpurun"
assert_file "$H/.local/bin/gpurun-service"

run_ok "uninstall" "$SVC" uninstall
assert_contains "$RETURN_OUT" "kept your data" "uninstall keep message"
assert_contains "$RETURN_OUT" "uninstalled org.gpurun.client.service" "uninstall message"
assert_no_file "$UNIT"
assert_no_file "$BINDIR"
assert_no_file "$H/.local/bin/gpurun"
assert_no_file "$H/.local/bin/gpurun-service"
assert_no_file "$PREFIX/share"
assert_file "$CONF"
assert_file "$TOKEN"
assert_file "$LOGDIR/client.out.log.2"
assert_file "$H/.gpurun/worker/id"

# ---- reinstall over kept data, then purge removes it all ----------------------------------------
install_tree "$H"
run_ok "_install-unit before purge" "$SVC" _install-unit
assert_file "$UNIT"
assert_eq "$(sha "$CONF")" "$conf_before" "reinstall overwrote config"
assert_eq "$(sha "$TOKEN")" "$token_before" "reinstall overwrote token"

run_ok "uninstall --purge --yes" "$SVC" uninstall --purge --yes
assert_contains "$RETURN_OUT" "purged configuration, token, logs and ~/.gpurun/worker" "purge message"
assert_contains "$RETURN_OUT" "uninstalled org.gpurun.client.service" "purge uninstall message"
assert_no_file "$CONF"
assert_no_file "$TOKEN"
assert_no_file "$CONF_DIR"
assert_no_file "$LOGDIR"
assert_no_file "$H/.gpurun/worker"
assert_no_file "$BINDIR"
assert_no_file "$UNIT"
assert_no_file "$H/.local/bin/gpurun"
assert_no_file "$H/.local/bin/gpurun-service"

# ---- fallback paths when XDG_CONFIG_HOME / XDG_STATE_HOME are unset ------------------------------
H2="$ROOT/home-fallback"
install_tree "$H2"
env -u XDG_CONFIG_HOME -u XDG_STATE_HOME -u GPURUN_CONF HOME="$H2" GPURUN_SERVICE_DRYRUN=1 \
  "$H2/.local/share/gpurun/bin/gpurun-service" _install-unit
FALLBACK_UNIT="$H2/.config/systemd/user/org.gpurun.client.service"
assert_file "$FALLBACK_UNIT"
grep -Fq "Environment=\"GPURUN_CONF=$H2/.config/gpurun/client.conf\"" "$FALLBACK_UNIT" || fail "fallback config path in unit"
grep -Fq "StandardOutput=append:$H2/.local/state/gpurun/client.out.log" "$FALLBACK_UNIT" || fail "fallback state path in unit"

echo "PASS: linux launcher/service tests"
