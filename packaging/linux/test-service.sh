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
assert_not_contains() { case $1 in *"$2"*) fail "$3: unexpected '$2' in output:\n$1" ;; esac; }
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
  cp "$SRC/client.conf.example" "$SRC/README.txt" "$SRC/org.gpurun.client.service.in" \
    "$SRC/org.gpurun.server.service.in" "$h/.local/share/gpurun/share/"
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

# invoking through the ~/.local/bin symlink must still detect the rootless install
run_ok "symlinked version" "$H/.local/bin/gpurun-service" version
assert_contains "$RETURN_OUT" "binary $BINDIR/gpurun" "symlinked version binary"
run_ok "symlinked status" "$H/.local/bin/gpurun-service" status
assert_contains "$RETURN_OUT" "install:      rootless" "symlinked status install mode"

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
  "Environment=\"XDG_CONFIG_HOME=$CFG_BASE\"" \
  "Environment=\"XDG_STATE_HOME=$XDG_STATE_HOME\"" \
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

# Simulate a unit rendered earlier under a different environment: configure must refresh its paths.
printf '# stale unit from a previous environment\n' >"$UNIT"

# ---- configure with token on stdin ---------------------------------------------------------------
expect_rc_stdin 0 "configure with token stdin" $'s3cret-token\n' \
  "$SVC" configure --server 127.0.0.1:7070 --insecure --token-stdin --no-start
assert_contains "$RETURN_OUT" "wrote $CONF" "configure output"
assert_contains "$RETURN_OUT" "wrote $TOKEN" "configure output token"
assert_contains "$RETURN_OUT" "not started" "configure output"
assert_not_contains "$RETURN_OUT" "worker.token." "configure output must print final token path, not temp"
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

# configure re-rendered the stale unit with the XDG paths used for config/token/logs
grep -Fq "ExecStart=\"$BINDIR/gpurun-client-launcher\"" "$UNIT" || fail "configure did not re-render unit"
grep -Fq "Environment=\"GPURUN_CONF=$CONF\"" "$UNIT" || fail "unit missing configured conf path"
grep -Fq "Environment=\"XDG_CONFIG_HOME=$CFG_BASE\"" "$UNIT" || fail "unit missing configured XDG_CONFIG_HOME"
grep -Fq "Environment=\"XDG_STATE_HOME=$XDG_STATE_HOME\"" "$UNIT" || fail "unit missing configured XDG_STATE_HOME"
grep -Fq "StandardOutput=append:$LOGDIR/client.out.log" "$UNIT" || fail "unit missing configured log path"

run_ok "launcher --check default path" "$LAUNCHER" --check
assert_contains "$RETURN_OUT" "OK: " "launcher default check"
assert_contains "$RETURN_OUT" "client --server 127.0.0.1:7070" "launcher command"
assert_contains "$RETURN_OUT" "--insecure" "launcher command"
assert_contains "$RETURN_OUT" "--token-file" "launcher command"

# Simulate systemd starting the unit with only the unit's environment: the rendered XDG vars must
# make the default token path agree with the config path even if the manager had other XDG vars.
run_ok "launcher with unit environment" env -i PATH=/usr/bin:/bin HOME="$H" \
  GPURUN_CONF="$CONF" XDG_CONFIG_HOME="$CFG_BASE" XDG_STATE_HOME="$XDG_STATE_HOME" \
  "$LAUNCHER" --check
assert_contains "$RETURN_OUT" "OK: " "launcher unit environment check"
assert_contains "$RETURN_OUT" "worker.token" "launcher unit environment token path"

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

# control character rejected by set_key must also clean up its temp files
expect_rc 1 "configure control char in value" \
  "$SVC" configure --name $'bad\tname' --no-start
assert_contains "$RETURN_OUT" "control characters" "configure control char message"
assert_eq "$(sha "$CONF")" "$conf_before" "config changed after control char configure"
assert_eq "$(sha "$TOKEN")" "$token_before" "token changed after control char configure"
leftovers=$(find "$CONF_DIR" -maxdepth 1 -type f ! -name client.conf ! -name worker.token)
[ -z "$leftovers" ] || fail "temp files left after failed set_key: $leftovers"

# Explicit plaintext (--insecure) is allowed for remote servers on trusted LAN/VPN networks.
cp "$CONF" "$ROOT/loopback.conf"
expect_rc 0 "configure insecure non-loopback" \
  "$SVC" configure --server gpu.example.com:7070 --insecure --no-start
assert_contains "$RETURN_OUT" "wrote $CONF" "configure remote insecure output"
grep -Fqx 'SERVER="gpu.example.com:7070"' "$CONF" || fail "remote configure missing SERVER"
grep -Fqx 'INSECURE="1"' "$CONF" || fail "remote configure missing INSECURE"
assert_eq "$(sha "$TOKEN")" "$token_before" "token changed after insecure remote configure"
run_ok "conf-state remote insecure" "$SVC" _conf-state
assert_eq "$RETURN_OUT" "ok" "conf-state remote insecure"
run_ok "launcher check remote insecure" "$LAUNCHER" --check
assert_contains "$RETURN_OUT" "client --server gpu.example.com:7070" "launcher remote insecure server"
assert_contains "$RETURN_OUT" "--insecure" "launcher remote insecure flag"
# INSECURE=1 still cannot be combined with a CA (TLS is mutually exclusive).
expect_rc 1 "configure insecure with CA" \
  "$SVC" configure --server gpu.example.com:7070 --insecure --ca "$ROOT/no-such-ca.pem" --no-start
assert_contains "$RETURN_OUT" "CA_FILE and INSECURE=1 contradict" "configure insecure CA message"
cp "$ROOT/loopback.conf" "$CONF"
chmod 600 "$CONF"
assert_eq "$(sha "$CONF")" "$conf_before" "restored loopback config hash"

# invalid config reports invalid from _conf-state and status, without changing config mode
cp "$CONF" "$ROOT/valid.conf"
printf 'SERVER=not-a-host\n' >"$CONF"
chmod 600 "$CONF"
run_ok "_conf-state invalid" "$SVC" _conf-state
assert_eq "$RETURN_OUT" "invalid" "conf-state invalid"
run_ok "status invalid config" "$SVC" status
assert_contains "$RETURN_OUT" "configured:   INVALID" "status invalid config"
cp "$ROOT/valid.conf" "$CONF"
chmod 600 "$CONF"
run_ok "_conf-state restored" "$SVC" _conf-state
assert_eq "$RETURN_OUT" "ok" "conf-state restored"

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
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user enable org.gpurun.client.service" "restart enable"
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
assert_no_file "$PREFIX"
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

# purge without --yes needs a terminal and must abort before removing anything
expect_rc 1 "uninstall --purge without --yes on non-tty" \
  "$SVC" uninstall --purge </dev/null
assert_contains "$RETURN_OUT" "needs a terminal" "purge confirmation message"
assert_file "$UNIT"
assert_file "$CONF"
assert_file "$TOKEN"
assert_file "$H/.gpurun/worker/id"
assert_file "$BINDIR/gpurun-service"

run_ok "uninstall --purge --yes" "$SVC" uninstall --purge --yes
assert_contains "$RETURN_OUT" "purged configuration, token, logs and ~/.gpurun/worker" "purge message"
assert_contains "$RETURN_OUT" "uninstalled org.gpurun.client.service" "purge uninstall message"
assert_no_file "$CONF"
assert_no_file "$TOKEN"
assert_no_file "$CONF_DIR"
assert_no_file "$LOGDIR"
assert_no_file "$H/.gpurun/worker"
assert_no_file "$BINDIR"
assert_no_file "$PREFIX"
assert_no_file "$UNIT"
assert_no_file "$H/.local/bin/gpurun"
assert_no_file "$H/.local/bin/gpurun-service"

# ---- fallback paths when XDG_CONFIG_HOME / XDG_STATE_HOME are unset ------------------------------
H2="$ROOT/home-fallback"
install_tree "$H2"
env -u XDG_CONFIG_HOME -u XDG_STATE_HOME -u XDG_DATA_HOME -u GPURUN_CONF HOME="$H2" GPURUN_SERVICE_DRYRUN=1 \
  "$H2/.local/share/gpurun/bin/gpurun-service" _install-unit
FALLBACK_UNIT="$H2/.config/systemd/user/org.gpurun.client.service"
assert_file "$FALLBACK_UNIT"
grep -Fq "Environment=\"GPURUN_CONF=$H2/.config/gpurun/client.conf\"" "$FALLBACK_UNIT" || fail "fallback config path in unit"
grep -Fq "Environment=\"XDG_CONFIG_HOME=$H2/.config\"" "$FALLBACK_UNIT" || fail "fallback XDG_CONFIG_HOME in unit"
grep -Fq "Environment=\"XDG_STATE_HOME=$H2/.local/state\"" "$FALLBACK_UNIT" || fail "fallback XDG_STATE_HOME in unit"
grep -Fq "StandardOutput=append:$H2/.local/state/gpurun/client.out.log" "$FALLBACK_UNIT" || fail "fallback state path in unit"
env -u XDG_CONFIG_HOME -u XDG_STATE_HOME -u XDG_DATA_HOME -u GPURUN_CONF HOME="$H2" GPURUN_SERVICE_DRYRUN=1 \
  "$H2/.local/share/gpurun/bin/gpurun-service" _install-server-unit
FALLBACK_SERVER_UNIT="$H2/.config/systemd/user/org.gpurun.server.service"
assert_file "$FALLBACK_SERVER_UNIT"
grep -Fq "ExecStart=\"$H2/.local/share/gpurun/bin/gpurun\" serve --data-dir \"$H2/.local/share/gpurun/server\"" "$FALLBACK_SERVER_UNIT" ||
  fail "fallback server data path in unit"
grep -Fq "Environment=\"HOME=$H2\"" "$FALLBACK_SERVER_UNIT" || fail "fallback server HOME in unit"
grep -Fq "StandardOutput=append:$H2/.local/state/gpurun/server.out.log" "$FALLBACK_SERVER_UNIT" ||
  fail "fallback server state path in unit"

# ---- rootless server unit, tokens, local worker config, info, uninstall --purge -------------------
HS="$ROOT/home server~tilde"
install_tree "$HS"
export HOME="$HS"
export XDG_CONFIG_HOME="$HS/xdg config"
export XDG_STATE_HOME="$HS/xdg state"
export XDG_DATA_HOME="$HS/xdg data"
unset GPURUN_CONF GPURUN_PKG_VERSION
S_BINDIR="$HS/.local/share/gpurun/bin"
S_SVC="$S_BINDIR/gpurun-service"
S_LAUNCHER="$S_BINDIR/gpurun-client-launcher"
S_CONF_DIR="$XDG_CONFIG_HOME/gpurun"
S_CONF="$S_CONF_DIR/client.conf"
S_WORKER_TOKEN="$S_CONF_DIR/worker.token"
S_SUBMIT_TOKEN="$S_CONF_DIR/submit.token"
S_VIEW_TOKEN="$S_CONF_DIR/view.token"
S_INFO="$S_CONF_DIR/server-info.txt"
S_LOGDIR="$XDG_STATE_HOME/gpurun"
S_UNIT_DIR="$XDG_CONFIG_HOME/systemd/user"
S_SERVER_UNIT="$S_UNIT_DIR/org.gpurun.server.service"
S_CLIENT_UNIT="$S_UNIT_DIR/org.gpurun.client.service"
S_SERVER_DATA="$XDG_DATA_HOME/gpurun/server"

run_ok "server _install-server-unit" "$S_SVC" _install-server-unit
assert_file "$S_SERVER_UNIT"
assert_file "$S_SERVER_DATA"
for needle in \
  "ExecStart=\"$S_BINDIR/gpurun\" serve --data-dir \"$S_SERVER_DATA\" --listen :7070 --http-addr :8080 --allow-plaintext --worker-token-file \"$S_CONF_DIR/worker.token\" --submit-token-file \"$S_CONF_DIR/submit.token\" --view-token-file \"$S_CONF_DIR/view.token\"" \
  "WorkingDirectory=$HS" \
  "Environment=\"HOME=$HS\"" \
  "Environment=\"XDG_CONFIG_HOME=$XDG_CONFIG_HOME\"" \
  "Environment=\"XDG_STATE_HOME=$XDG_STATE_HOME\"" \
  "Restart=on-failure" \
  "RestartSec=20" \
  "StandardOutput=append:$S_LOGDIR/server.out.log" \
  "StandardError=append:$S_LOGDIR/server.err.log" \
  "WantedBy=default.target"; do
  grep -Fq -- "$needle" "$S_SERVER_UNIT" || fail "server unit missing: $needle"
done

# Existing worker token value is preserved (and permissive mode repaired to 0600); missing
# submit/view are generated, all mode 0600.
mkdir -p "$S_CONF_DIR"
printf 'preexisting-worker-token\n' >"$S_WORKER_TOKEN"
chmod 644 "$S_WORKER_TOKEN"
online=$(getconf _NPROCESSORS_ONLN 2>/dev/null || nproc 2>/dev/null || echo 1)
case $online in '' | *[!0-9]* | 0) online=1 ;; esac
EXPECTED_CPU=$((online / 2))
[ "$EXPECTED_CPU" -ge 1 ] || EXPECTED_CPU=1
run_ok "server _server-setup" "$S_SVC" _server-setup
setup_out=$RETURN_OUT
assert_contains "$setup_out" "warn" "server setup token mode repair warning"
assert_contains "$setup_out" "repaired token file mode" "server setup token mode repair message"
assert_contains "$setup_out" "created $S_CONF (local CPU worker, CPU_SLOTS=$EXPECTED_CPU, GPU_SLOTS=none)" "server setup config message"
assert_eq "$(cat "$S_WORKER_TOKEN")" "preexisting-worker-token" "server setup overwrote worker token"
for f in "$S_WORKER_TOKEN" "$S_SUBMIT_TOKEN" "$S_VIEW_TOKEN"; do
  assert_file "$f"
  assert_eq "$(stat -c %a "$f")" "600" "server token mode $f"
done
assert_eq "$(stat -c %a "$S_CONF")" "600" "server config mode"
grep -Fqx 'SERVER="127.0.0.1:7070"' "$S_CONF" || fail "server config SERVER"
grep -Fqx 'INSECURE="1"' "$S_CONF" || fail "server config INSECURE"
grep -Fqx 'NAME="local-cpu"' "$S_CONF" || fail "server config NAME"
grep -Fqx "CPU_SLOTS=\"$EXPECTED_CPU\"" "$S_CONF" || fail "server config CPU_SLOTS"
grep -Fqx 'GPU_SLOTS="none"' "$S_CONF" || fail "server config GPU_SLOTS"
run_ok "server local config launcher check" "$S_LAUNCHER" --check
assert_contains "$RETURN_OUT" "OK: " "server local launcher check"
assert_file "$S_INFO"
assert_eq "$(stat -c %a "$S_INFO")" "600" "server-info mode"
submit_val=$(cat "$S_SUBMIT_TOKEN")
view_val=$(cat "$S_VIEW_TOKEN")
assert_contains "$(cat "$S_INFO")" "preexisting-worker-token" "server-info worker token"
assert_contains "$(cat "$S_INFO")" "$submit_val" "server-info submit token"
assert_contains "$(cat "$S_INFO")" "$view_val" "server-info view token"
assert_contains "$(cat "$S_INFO")" ":7070" "server-info gRPC"
assert_contains "$(cat "$S_INFO")" "http://" "server-info dashboard URL"
assert_contains "$(cat "$S_INFO")" ":8080" "server-info dashboard"
assert_contains "$(cat "$S_INFO")" "gpurun-service configure --server " "server-info configure"
assert_contains "$(cat "$S_INFO")" ":7070 --insecure --token-stdin" "server-info insecure token stdin"
while IFS= read -r info_line || [ -n "$info_line" ]; do
  [ -z "$info_line" ] && continue
  assert_contains "$setup_out" "$info_line" "server-info line printed by setup"
done <"$S_INFO"

# Re-running setup preserves tokens/config (only info is refreshed).
printf '# user marker stays across server re-runs\n' >>"$S_CONF"
s_conf_before=$(sha "$S_CONF")
s_worker_before=$(sha "$S_WORKER_TOKEN")
s_submit_before=$(sha "$S_SUBMIT_TOKEN")
s_view_before=$(sha "$S_VIEW_TOKEN")
run_ok "server setup rerun" "$S_SVC" _server-setup
assert_not_contains "$RETURN_OUT" "created $S_CONF" "server setup rerun created config"
assert_eq "$(sha "$S_CONF")" "$s_conf_before" "server setup rerun changed config"
assert_eq "$(sha "$S_WORKER_TOKEN")" "$s_worker_before" "server setup rerun changed worker token"
assert_eq "$(sha "$S_SUBMIT_TOKEN")" "$s_submit_before" "server setup rerun changed submit token"
assert_eq "$(sha "$S_VIEW_TOKEN")" "$s_view_before" "server setup rerun changed view token"

run_ok "server _start-server" "$S_SVC" _start-server
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user daemon-reload" "server start daemon-reload"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user enable org.gpurun.server.service" "server start enable"
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user start org.gpurun.server.service" "server start start"
run_ok "server _stop-server" "$S_SVC" _stop-server
assert_contains "$RETURN_OUT" "[dry-run] systemctl --user stop org.gpurun.server.service" "server stop"

# Existing invalid client.conf is preserved with a clear warning, not overwritten or started.
HINV="$ROOT/home invalid server config~"
install_tree "$HINV"
mkdir -p "$HINV/xdg config/gpurun"
INV_CONF="$HINV/xdg config/gpurun/client.conf"
printf 'SERVER=not-a-host\n' >"$INV_CONF"
chmod 600 "$INV_CONF"
inv_conf_before=$(sha "$INV_CONF")
run_ok "server setup keeps invalid config" env HOME="$HINV" XDG_CONFIG_HOME="$HINV/xdg config" \
  XDG_STATE_HOME="$HINV/xdg state" XDG_DATA_HOME="$HINV/xdg data" GPURUN_SERVICE_DRYRUN=1 \
  "$HINV/.local/share/gpurun/bin/gpurun-service" _server-setup
assert_contains "$RETURN_OUT" "WARNING: kept existing invalid $INV_CONF" "invalid config warning"
assert_contains "$RETURN_OUT" "local worker was not configured or started" "invalid config local worker warning"
assert_eq "$(sha "$INV_CONF")" "$inv_conf_before" "server setup changed invalid config"
assert_file "$HINV/xdg config/gpurun/worker.token"
assert_file "$HINV/xdg config/gpurun/submit.token"
assert_file "$HINV/xdg config/gpurun/view.token"
assert_file "$HINV/xdg config/gpurun/server-info.txt"
run_ok "server invalid config state" env HOME="$HINV" XDG_CONFIG_HOME="$HINV/xdg config" \
  XDG_STATE_HOME="$HINV/xdg state" XDG_DATA_HOME="$HINV/xdg data" GPURUN_SERVICE_DRYRUN=1 \
  "$HINV/.local/share/gpurun/bin/gpurun-service" _conf-state
assert_eq "$RETURN_OUT" "invalid" "server invalid config remains invalid"

# Missing server template must fail cleanly.
HNT="$ROOT/home no server template"
install_tree "$HNT"
rm -f "$HNT/.local/share/gpurun/share/org.gpurun.server.service.in"
expect_rc 1 "missing server template" env HOME="$HNT" XDG_CONFIG_HOME="$HNT/xdg config" \
  XDG_STATE_HOME="$HNT/xdg state" XDG_DATA_HOME="$HNT/xdg data" GPURUN_SERVICE_DRYRUN=1 \
  "$HNT/.local/share/gpurun/bin/gpurun-service" _install-server-unit
assert_contains "$RETURN_OUT" "template org.gpurun.server.service.in is missing" "missing server template message"

# Non-purge uninstall removes server unit too but keeps server tokens/info/data/logs.
mkdir -p "$S_SERVER_DATA" "$S_LOGDIR"
printf 'server-data\n' >"$S_SERVER_DATA/marker"
printf 'server-out\n' >"$S_LOGDIR/server.out.log"
printf 'server-err\n' >"$S_LOGDIR/server.err.log"
# Restore server unit for the uninstall test (it is still there from _install-server-unit).
assert_file "$S_SERVER_UNIT"
run_ok "server uninstall" "$S_SVC" uninstall
assert_contains "$RETURN_OUT" "uninstalled org.gpurun.server.service" "server uninstall message"
assert_contains "$RETURN_OUT" "kept your data" "server uninstall keep message"
assert_no_file "$S_SERVER_UNIT"
assert_no_file "$S_CLIENT_UNIT"
assert_no_file "$S_BINDIR"
assert_file "$S_CONF"
assert_file "$S_WORKER_TOKEN"
assert_file "$S_SUBMIT_TOKEN"
assert_file "$S_VIEW_TOKEN"
assert_file "$S_INFO"
assert_file "$S_SERVER_DATA/marker"
assert_file "$S_LOGDIR/server.out.log"

install_tree "$HS"
run_ok "server uninstall --purge --yes" "$S_SVC" uninstall --purge --yes
assert_contains "$RETURN_OUT" "purged configuration, token, logs and ~/.gpurun/worker" "server purge message"
assert_no_file "$S_CONF"
assert_no_file "$S_WORKER_TOKEN"
assert_no_file "$S_SUBMIT_TOKEN"
assert_no_file "$S_VIEW_TOKEN"
assert_no_file "$S_INFO"
assert_no_file "$S_CONF_DIR"
assert_no_file "$S_LOGDIR"
assert_no_file "$S_SERVER_DATA"
assert_no_file "$XDG_DATA_HOME/gpurun"
assert_no_file "$S_BINDIR"
assert_no_file "$S_SERVER_UNIT"
assert_no_file "$S_CLIENT_UNIT"

# ---- system install mode (/usr/bin from a .deb) using a user-namespace overlay --------------------
SYSTEM_T="$ROOT/system overlay"
mkdir -p "$SYSTEM_T"
cat >"$ROOT/system-mode.sh" <<'EOS'
#!/bin/bash
set -eu
SRC=$1 T=$2
upper_bin="$T/upper-bin" work_bin="$T/work-bin" merged_bin="$T/merged-bin"
upper_share="$T/upper-share" work_share="$T/work-share" merged_share="$T/merged-share"
mkdir -p "$upper_bin" "$work_bin" "$merged_bin" "$upper_share" "$work_share" "$merged_share"
mount -t overlay overlay -o "lowerdir=/usr/bin,upperdir=$upper_bin,workdir=$work_bin" "$merged_bin"
mount -t overlay overlay -o "lowerdir=/usr/share,upperdir=$upper_share,workdir=$work_share" "$merged_share"
mount --bind "$merged_bin" /usr/bin
mount --bind "$merged_share" /usr/share
cp "$SRC/gpurun-service" "$SRC/gpurun-client-launcher" /usr/bin/
chmod 755 /usr/bin/gpurun-service /usr/bin/gpurun-client-launcher
cat >/usr/bin/gpurun <<'EOF'
#!/bin/bash
echo "fake-gpurun $*"
EOF
chmod 755 /usr/bin/gpurun
mkdir -p /usr/share/gpurun
cp "$SRC/client.conf.example" "$SRC/README.txt" "$SRC/org.gpurun.client.service.in" \
  "$SRC/org.gpurun.server.service.in" /usr/share/gpurun/

H="$T/home system"
mkdir -p "$H"
export HOME="$H"
export GPURUN_SERVICE_DRYRUN=1
export XDG_CONFIG_HOME="$H/xdg config"
export XDG_STATE_HOME="$H/xdg state"
unset GPURUN_CONF GPURUN_PKG_VERSION
CONF="$XDG_CONFIG_HOME/gpurun/client.conf"
UNIT="$XDG_CONFIG_HOME/systemd/user/org.gpurun.client.service"

/usr/bin/gpurun-service _install-unit
grep -Fq 'ExecStart="/usr/bin/gpurun-client-launcher"' "$UNIT"
grep -Fq 'WorkingDirectory=/usr/share/gpurun' "$UNIT"
grep -Fq "Environment=\"XDG_CONFIG_HOME=$XDG_CONFIG_HOME\"" "$UNIT"
grep -Fq "Environment=\"XDG_STATE_HOME=$XDG_STATE_HOME\"" "$UNIT"
/usr/bin/gpurun-service version | grep -Fq 'binary /usr/bin/gpurun'
/usr/bin/gpurun-service status | grep -Fq 'install:      system'

/usr/bin/gpurun-service configure --server 127.0.0.1:7070 --insecure --no-token --no-start >/dev/null
test -f "$CONF"

out=$(/usr/bin/gpurun-service uninstall 2>&1)
case $out in *"sudo apt remove gpurun"*) ;; *) echo "$out" >&2; exit 1 ;; esac
test -x /usr/bin/gpurun-service
test -x /usr/bin/gpurun
test -f /usr/share/gpurun/org.gpurun.client.service.in
test -f "$CONF"
test ! -e "$UNIT"

/usr/bin/gpurun-service uninstall --purge --yes >/dev/null
test -x /usr/bin/gpurun-service
test -x /usr/bin/gpurun
test ! -e "$CONF"
test ! -e "$UNIT"
EOS
if unshare -rm true 2>/dev/null && unshare -rm bash -c 'a=$(mktemp -d); mkdir "$a/u" "$a/w" "$a/m"; mount -t overlay overlay -o lowerdir=/usr/bin,upperdir="$a/u",workdir="$a/w" "$a/m" && umount "$a/m"; rc=$?; rm -rf "$a"; exit $rc' 2>/dev/null; then
  unshare -rm bash "$ROOT/system-mode.sh" "$SRC" "$SYSTEM_T" || fail "system-mode test failed"
else
  echo "note: skipping system-mode overlay test (unshare/overlay unavailable)"
fi

echo "PASS: linux launcher/service tests"
