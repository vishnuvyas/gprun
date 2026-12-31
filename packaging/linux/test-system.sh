#!/bin/bash
# Tests for the system .deb maintainer scripts (postinst/prerm/postrm), systemd system units and
# package metadata/payload. Everything runs in temp roots with fake passwd/systemd/network commands
# (GPURUN_MAINTAINER_ROOT); the host's /etc, /var/lib, users, systemd and network are not touched.
set -eu

SRC=$(cd "$(dirname "$0")" && pwd -P)
ROOT=$(mktemp -d "${TMPDIR:-/tmp}/gpurun-linux-system-test.XXXXXX")
trap 'rm -rf "$ROOT"' EXIT
ORIG_PATH=$PATH

fail() { echo "FAIL: $*" >&2; exit 1; }
assert_eq() { [ "$1" = "$2" ] || fail "$3: expected '$2', got '$1'"; }
assert_contains() { case $1 in *"$2"*) ;; *) fail "$3: missing '$2' in output:\n$1" ;; esac; }
assert_not_contains() { case $1 in *"$2"*) fail "$3: unexpected '$2' in output:\n$1" ;; esac; }
assert_file() { [ -e "$1" ] || fail "missing file: $1"; }
assert_no_file() { [ ! -e "$1" ] && [ ! -L "$1" ] || fail "unexpected file: $1"; }
assert_mode() { [ "$(stat -c %a "$1")" = "$2" ] || fail "$1 mode: expected $2, got $(stat -c %a "$1")"; }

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

# ---- shell syntax and executable maintainer scripts ----------------------------------------------
for f in build-deb.sh gpurun-install gpurun-service gpurun-client-launcher \
  test-install.sh test-service.sh test-system.sh; do
  bash -n "$SRC/$f"
done
for f in postinst prerm postrm; do
  sh -n "$SRC/$f"
  bash -n "$SRC/$f"
  [ -x "$SRC/$f" ] || fail "$f must be executable"
done

# ---- package metadata and payload (synthetic fake gpurun binary) ---------------------------------
FAKEBIN_PKG="$ROOT/fake-gpurun"
cat >"$FAKEBIN_PKG" <<'EOF'
#!/bin/bash
echo "fake-gpurun $*"
EOF
chmod 755 "$FAKEBIN_PKG"
DEB="$ROOT/out/gpurun_1.2.3-test_${HOST_ARCH}.deb"
run_ok "build-deb" env \
  BIN="$FAKEBIN_PKG" OUT="$DEB" VERSION=1.2.3-test PKG_ID=org.gpurun.client ARCH="$HOST_ARCH" \
  WORK="$ROOT/deb-work" bash "$SRC/build-deb.sh"
assert_contains "$RETURN_OUT" "built $DEB (gpurun 1.2.3-test $HOST_ARCH" "build-deb output"

info=$(dpkg-deb -I "$DEB")
assert_contains "$info" "Package: gpurun" "control Package"
assert_contains "$info" "postinst" "control info lists postinst"
assert_contains "$info" "prerm" "control info lists prerm"
assert_contains "$info" "postrm" "control info lists postrm"
depends=$(dpkg-deb -f "$DEB" Depends)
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

listing=$(dpkg-deb -c "$DEB")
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
for p in usr/lib/systemd/system/gpurun-server.service usr/lib/systemd/system/gpurun-worker.service; do
  printf '%s\n' "$listing" | grep -Eq "^-rw-r--r--[[:space:]].*[[:space:]]\./$p$" || fail "$p is not mode 644 in the package"
done

PKGX="$ROOT/pkg-extract"
dpkg-deb -x "$DEB" "$PKGX"
SERVER_UNIT_FILE="$PKGX/usr/lib/systemd/system/gpurun-server.service"
WORKER_UNIT_FILE="$PKGX/usr/lib/systemd/system/gpurun-worker.service"
assert_file "$SERVER_UNIT_FILE"
assert_file "$WORKER_UNIT_FILE"
for needle in \
  "User=gpurun" \
  "Group=gpurun" \
  "StateDirectory=gpurun" \
  "ExecStart=/usr/bin/gpurun serve --data-dir /var/lib/gpurun/server --listen :7070 --http-addr :8080 --allow-plaintext --worker-token-file /etc/gpurun/worker.token --submit-token-file /etc/gpurun/submit.token --view-token-file /etc/gpurun/view.token" \
  "Restart=on-failure" \
  "RestartSec=20" \
  "After=network-online.target" \
  "Wants=network-online.target" \
  "WantedBy=multi-user.target"; do
  grep -Fqx -- "$needle" "$SERVER_UNIT_FILE" || fail "gpurun-server.service missing line: $needle"
done
for needle in \
  "User=gpurun" \
  "Group=gpurun" \
  "ExecStart=/usr/bin/gpurun-client-launcher" \
  "Environment=HOME=/var/lib/gpurun" \
  "Environment=GPURUN_CONF=/etc/gpurun/client.conf" \
  "Environment=XDG_CONFIG_HOME=/var/lib/gpurun/.config" \
  "After=gpurun-server.service network-online.target" \
  "Wants=gpurun-server.service" \
  "Restart=on-failure" \
  "RestartSec=20" \
  "RestartPreventExitStatus=78" \
  "TimeoutStopSec=90" \
  "WantedBy=multi-user.target"; do
  grep -Fqx -- "$needle" "$WORKER_UNIT_FILE" || fail "gpurun-worker.service missing line: $needle"
done

CTRLX="$ROOT/control-extract"
dpkg-deb -e "$DEB" "$CTRLX"
for s in postinst prerm postrm; do
  assert_file "$CTRLX/$s"
  [ -x "$CTRLX/$s" ] || fail "control archive $s is not executable"
  sh -n "$CTRLX/$s"
done

# ---- fake commands for isolated maintainer-script tests ------------------------------------------
FAKEBIN="$ROOT/fakebin"
mkdir -p "$FAKEBIN"
cat >"$FAKEBIN/getent" <<'EOS'
#!/bin/bash
echo "getent $*" >>"${FAKE_CMD_LOG:?}"
case "${1:-} ${2:-}" in
  "group gpurun") [ -e "${FAKE_STATE_DIR:?}/group.gpurun" ] && exit 0 || exit 2 ;;
  "passwd gpurun") [ -e "${FAKE_STATE_DIR:?}/passwd.gpurun" ] && exit 0 || exit 2 ;;
esac
exit 2
EOS
cat >"$FAKEBIN/groupadd" <<'EOS'
#!/bin/bash
echo "groupadd $*" >>"${FAKE_CMD_LOG:?}"
touch "${FAKE_STATE_DIR:?}/group.gpurun"
EOS
cat >"$FAKEBIN/useradd" <<'EOS'
#!/bin/bash
echo "useradd $*" >>"${FAKE_CMD_LOG:?}"
touch "${FAKE_STATE_DIR:?}/passwd.gpurun"
EOS
cat >"$FAKEBIN/groupdel" <<'EOS'
#!/bin/bash
echo "groupdel $*" >>"${FAKE_CMD_LOG:?}"
rm -f "${FAKE_STATE_DIR:?}/group.gpurun"
EOS
cat >"$FAKEBIN/userdel" <<'EOS'
#!/bin/bash
echo "userdel $*" >>"${FAKE_CMD_LOG:?}"
rm -f "${FAKE_STATE_DIR:?}/passwd.gpurun"
EOS
cat >"$FAKEBIN/chown" <<'EOS'
#!/bin/bash
echo "chown $*" >>"${FAKE_CMD_LOG:?}"
exit 0
EOS
cat >"$FAKEBIN/nproc" <<'EOS'
#!/bin/bash
printf '%s\n' "${FAKE_NPROC:-8}"
EOS
cat >"$FAKEBIN/hostname" <<'EOS'
#!/bin/bash
if [ "${1:-}" = "-I" ]; then
  printf '%s\n' "${FAKE_HOSTNAME_I-192.0.2.10 fd00::5}"
else
  printf '%s\n' "gpurun-test"
fi
EOS
cat >"$FAKEBIN/ip" <<'EOS'
#!/bin/bash
exit 0
EOS
cat >"$FAKEBIN/systemctl" <<'EOS'
#!/bin/bash
echo "systemctl $*" >>"${FAKE_SYSTEMCTL_LOG:?}"
cmd=${1:-}
if [ -n "${FAKE_SYSTEMCTL_FAIL_CMD:-}" ] && [ "$cmd" = "$FAKE_SYSTEMCTL_FAIL_CMD" ]; then
  exit 1
fi
if [ "$cmd" = "is-active" ]; then
  for a in "$@"; do
    case " ${FAKE_SYSTEMCTL_INACTIVE_UNITS:-} " in
      *" $a "*) exit 3 ;;
    esac
  done
fi
exit 0
EOS
chmod 755 "$FAKEBIN"/*

# scenario_init NAME [systemd|nosystemd]
scenario_init() {
  local name=$1 mode=${2:-systemd}
  SCEN="$ROOT/scenario-$name"
  SCEN_STATE="$ROOT/state-$name"
  SCEN_CMDLOG="$ROOT/cmd-$name.log"
  SCEN_SYSLOG="$ROOT/systemctl-$name.log"
  mkdir -p "$SCEN/etc" "$SCEN/var/lib" "$SCEN_STATE"
  : >"$SCEN_CMDLOG"
  : >"$SCEN_SYSLOG"
  if [ "$mode" = systemd ]; then
    mkdir -p "$SCEN/run/systemd/system"
  fi
  export GPURUN_MAINTAINER_ROOT="$SCEN"
  export FAKE_STATE_DIR="$SCEN_STATE"
  export FAKE_CMD_LOG="$SCEN_CMDLOG"
  export FAKE_SYSTEMCTL_LOG="$SCEN_SYSLOG"
  export FAKE_NPROC=8
  export FAKE_HOSTNAME_I="192.0.2.10 fd00::5"
  unset FAKE_SYSTEMCTL_FAIL_CMD FAKE_SYSTEMCTL_INACTIVE_UNITS
  export PATH="$FAKEBIN:$ORIG_PATH"

  CONF_DIR="$SCEN/etc/gpurun"
  CONF="$CONF_DIR/client.conf"
  WTOK="$CONF_DIR/worker.token"
  STOK="$CONF_DIR/submit.token"
  VTOK="$CONF_DIR/view.token"
  INFO="$CONF_DIR/server-info.txt"
  VAR="$SCEN/var/lib/gpurun"
}

# ---- fresh configure: user/group, tokens, client.conf, info, systemd units -----------------------
scenario_init fresh systemd
SEEN_SYSLOG_BEFORE=0
run_ok "fresh postinst configure" sh "$SRC/postinst" configure
FRESH_OUT=$RETURN_OUT

assert_contains "$(cat "$SCEN_CMDLOG")" "groupadd --system gpurun" "fresh postinst groupadd"
assert_contains "$(cat "$SCEN_CMDLOG")" "useradd --system --gid gpurun --home-dir /var/lib/gpurun --no-create-home" "fresh postinst useradd"
assert_contains "$(cat "$SCEN_CMDLOG")" "gpurun service user gpurun" "fresh postinst useradd comment/user"

for d in "$CONF_DIR" "$VAR" "$VAR/server" "$VAR/worker" "$VAR/.config" "$VAR/.local/state"; do
  [ -d "$d" ] || fail "missing directory $d"
done
assert_contains "$(cat "$SCEN_CMDLOG")" "chown gpurun:gpurun $CONF_DIR" "config dir chown"
assert_contains "$(cat "$SCEN_CMDLOG")" " $VAR " "var dir chown"
assert_contains "$(cat "$SCEN_CMDLOG")" " $VAR/server" "server data dir chown"

for f in "$WTOK" "$STOK" "$VTOK" "$CONF" "$INFO"; do
  assert_file "$f"
done
for f in "$WTOK" "$STOK" "$VTOK" "$CONF" "$INFO"; do
  assert_mode "$f" 600
done
assert_eq "$(stat -c %a "$CONF_DIR")" 750 "config dir mode"
assert_eq "$(stat -c %a "$VAR")" 750 "var dir mode"

WT=$(tr -d '\r\n' <"$WTOK")
ST=$(tr -d '\r\n' <"$STOK")
VT=$(tr -d '\r\n' <"$VTOK")
for tok in "$WT" "$ST" "$VT"; do
  [ -n "$tok" ] || fail "generated token is empty"
  assert_eq "$(printf '%s' "$tok" | base64 -d 2>/dev/null | wc -c | tr -d ' ')" "32" "token must be 32 random bytes base64"
done
[ "$WT" != "$ST" ] && [ "$WT" != "$VT" ] && [ "$ST" != "$VT" ] || fail "tokens must be distinct"
for t in worker submit view; do
  grep -Eq "chown gpurun:gpurun $CONF_DIR/$t\.token\.[A-Za-z0-9]+" "$SCEN_CMDLOG" ||
    fail "new $t token was not chowned to gpurun:gpurun"
done
grep -Eq "chown gpurun:gpurun $CONF_DIR/\.client\.conf\.[A-Za-z0-9]+" "$SCEN_CMDLOG" ||
  fail "new client.conf was not chowned to gpurun:gpurun"

for line in \
  'SERVER=127.0.0.1:7070' \
  'TOKEN_FILE=/etc/gpurun/worker.token' \
  'INSECURE=1' \
  'NAME=local-cpu' \
  'CPU_SLOTS=4' \
  'GPU_SLOTS=none' \
  'WORK_DIR=/var/lib/gpurun/worker' \
  'LOG_LEVEL=info'; do
  grep -Fqx -- "$line" "$CONF" || fail "fresh client.conf missing line: $line"
done
assert_not_contains "$(cat "$CONF")" "$SCEN" "client.conf must use system paths, not temp root"

INFO_TXT=$(cat "$INFO")
for needle in \
  "gpurun server connection info" \
  "worker token:     $WT" \
  "submit token:     $ST" \
  "view token:       $VT" \
  ":7070 (gRPC, all interfaces), :8080 (dashboard, all interfaces)" \
  "server:           192.0.2.10:7070" \
  "dashboard:        http://192.0.2.10:8080" \
  "remote configure: gpurun-service configure --server 192.0.2.10:7070 --insecure --token-stdin" \
  "server:           [fd00::5]:7070" \
  "dashboard:        http://[fd00::5]:8080" \
  "remote configure: gpurun-service configure --server [fd00::5]:7070 --insecure --token-stdin"; do
  assert_contains "$INFO_TXT" "$needle" "server-info.txt content"
done
while IFS= read -r line; do
  assert_contains "$FRESH_OUT" "$line" "fresh postinst stdout includes server-info line"
done <"$INFO"
assert_contains "$FRESH_OUT" "gpurun-server.service is active" "fresh postinst server status"
assert_contains "$FRESH_OUT" "gpurun-worker.service is active" "fresh postinst worker status"
assert_contains "$FRESH_OUT" "$WT" "fresh postinst prints worker token"
assert_contains "$FRESH_OUT" "$ST" "fresh postinst prints submit token"
assert_contains "$FRESH_OUT" "$VT" "fresh postinst prints view token"

for line in \
  "systemctl daemon-reload" \
  "systemctl enable gpurun-server.service" \
  "systemctl enable gpurun-worker.service" \
  "systemctl restart gpurun-server.service" \
  "systemctl restart gpurun-worker.service" \
  "systemctl is-active --quiet gpurun-server.service" \
  "systemctl is-active --quiet gpurun-worker.service"; do
  grep -Fqx -- "$line" "$SCEN_SYSLOG" || fail "systemd log missing: $line"
done
assert_not_contains "$(cat "$SCEN_SYSLOG")" "--user" "system units must not use systemctl --user"
srv_line=$(grep -nFx "systemctl restart gpurun-server.service" "$SCEN_SYSLOG" | cut -d: -f1)
wrk_line=$(grep -nFx "systemctl restart gpurun-worker.service" "$SCEN_SYSLOG" | cut -d: -f1)
[ "$srv_line" -lt "$wrk_line" ] || fail "server must be restarted before worker"

# ---- upgrade: preserve tokens/config/data, repair token mode, refresh info, keep services enabled -
printf 'server-data-marker\n' >"$VAR/server/data.marker"
printf 'worker-data-marker\n' >"$VAR/worker/work.marker"
sed -i 's/^LOG_LEVEL=info$/LOG_LEVEL=debug/' "$CONF"
printf '# user edit kept across upgrades\n' >>"$CONF"
CONF_SHA_BEFORE=$(sha256sum "$CONF" | cut -d' ' -f1)
chmod 644 "$WTOK"
: >"$SCEN_CMDLOG"
: >"$SCEN_SYSLOG"
export FAKE_NPROC=6
export FAKE_HOSTNAME_I="198.51.100.7"
run_ok "upgrade postinst configure" sh "$SRC/postinst" configure
UPGRADE_OUT=$RETURN_OUT

assert_eq "$(tr -d '\r\n' <"$WTOK")" "$WT" "worker token preserved on upgrade"
assert_eq "$(tr -d '\r\n' <"$STOK")" "$ST" "submit token preserved on upgrade"
assert_eq "$(tr -d '\r\n' <"$VTOK")" "$VT" "view token preserved on upgrade"
assert_mode "$WTOK" 600
assert_eq "$(sha256sum "$CONF" | cut -d' ' -f1)" "$CONF_SHA_BEFORE" "client.conf preserved untouched on upgrade"
assert_eq "$(cat "$VAR/server/data.marker")" "server-data-marker" "server data preserved on upgrade"
assert_eq "$(cat "$VAR/worker/work.marker")" "worker-data-marker" "worker data preserved on upgrade"
assert_not_contains "$(cat "$SCEN_CMDLOG")" "groupadd" "upgrade must not recreate group"
assert_not_contains "$(cat "$SCEN_CMDLOG")" "useradd" "upgrade must not recreate user"
assert_contains "$UPGRADE_OUT" "$WT" "upgrade postinst prints tokens"
assert_contains "$UPGRADE_OUT" "198.51.100.7:7070" "upgrade postinst prints new address"
INFO_TXT=$(cat "$INFO")
assert_contains "$INFO_TXT" "server:           198.51.100.7:7070" "upgrade refreshes server-info address"
assert_not_contains "$INFO_TXT" "192.0.2.10" "upgrade server-info replaces stale address"
assert_contains "$(cat "$SCEN_SYSLOG")" "systemctl daemon-reload" "upgrade daemon-reload"
assert_contains "$(cat "$SCEN_SYSLOG")" "systemctl enable gpurun-server.service" "upgrade keeps server enabled"
assert_contains "$(cat "$SCEN_SYSLOG")" "systemctl enable gpurun-worker.service" "upgrade keeps worker enabled"
assert_contains "$(cat "$SCEN_SYSLOG")" "systemctl restart gpurun-server.service" "upgrade restarts server"
assert_contains "$(cat "$SCEN_SYSLOG")" "systemctl restart gpurun-worker.service" "upgrade restarts worker"

# ---- prerm upgrade does nothing; prerm remove stops/disables both and keeps data ----------------
: >"$SCEN_SYSLOG"
: >"$SCEN_CMDLOG"
run_ok "prerm upgrade" sh "$SRC/prerm" upgrade
assert_eq "$(wc -l <"$SCEN_SYSLOG" | tr -d ' ')" "0" "prerm upgrade must not call systemctl"
for f in "$WTOK" "$STOK" "$VTOK" "$CONF" "$INFO" "$VAR/server/data.marker" "$VAR/worker/work.marker"; do
  assert_file "$f"
done

run_ok "prerm remove" sh "$SRC/prerm" remove
for line in \
  "systemctl stop gpurun-worker.service" \
  "systemctl disable gpurun-worker.service" \
  "systemctl stop gpurun-server.service" \
  "systemctl disable gpurun-server.service"; do
  grep -Fqx -- "$line" "$SCEN_SYSLOG" || fail "prerm remove systemd log missing: $line"
done
for f in "$WTOK" "$STOK" "$VTOK" "$CONF" "$INFO" "$VAR/server/data.marker" "$VAR/worker/work.marker"; do
  assert_file "$f"
done
[ -e "$SCEN_STATE/group.gpurun" ] && [ -e "$SCEN_STATE/passwd.gpurun" ] || fail "prerm remove must keep gpurun user/group"

# ---- postrm remove keeps config/tokens/data/user; postrm purge removes them ----------------------
: >"$SCEN_SYSLOG"
: >"$SCEN_CMDLOG"
run_ok "postrm remove" sh "$SRC/postrm" remove
assert_contains "$(cat "$SCEN_SYSLOG")" "systemctl daemon-reload" "postrm remove daemon-reload"
for f in "$WTOK" "$STOK" "$VTOK" "$CONF" "$INFO" "$VAR/server/data.marker" "$VAR/worker/work.marker"; do
  assert_file "$f"
done
assert_not_contains "$(cat "$SCEN_CMDLOG")" "userdel" "postrm remove must not delete user"
assert_not_contains "$(cat "$SCEN_CMDLOG")" "groupdel" "postrm remove must not delete group"
[ -e "$SCEN_STATE/group.gpurun" ] && [ -e "$SCEN_STATE/passwd.gpurun" ] || fail "postrm remove must keep gpurun user/group"

: >"$SCEN_SYSLOG"
: >"$SCEN_CMDLOG"
run_ok "postrm purge" sh "$SRC/postrm" purge
assert_contains "$(cat "$SCEN_SYSLOG")" "systemctl daemon-reload" "postrm purge daemon-reload"
assert_no_file "$CONF_DIR"
assert_no_file "$VAR"
assert_contains "$(cat "$SCEN_CMDLOG")" "userdel gpurun" "postrm purge removes user"
assert_contains "$(cat "$SCEN_CMDLOG")" "groupdel gpurun" "postrm purge removes group"
[ ! -e "$SCEN_STATE/group.gpurun" ] || fail "group should be removed by purge"
[ ! -e "$SCEN_STATE/passwd.gpurun" ] || fail "user should be removed by purge"
assert_contains "$RETURN_OUT" "purged /etc/gpurun, /var/lib/gpurun" "postrm purge message"

: >"$SCEN_CMDLOG"
run_ok "postrm purge idempotent" sh "$SRC/postrm" purge
assert_not_contains "$(cat "$SCEN_CMDLOG")" "userdel" "second purge does not need to delete user"
assert_not_contains "$(cat "$SCEN_CMDLOG")" "groupdel" "second purge does not need to delete group"

# ---- containers/chroots without systemd: configure succeeds, skips services, prints info --------
scenario_init nosystemd nosystemd
export FAKE_NPROC=3
export FAKE_HOSTNAME_I=""
run_ok "no-systemd postinst configure" sh "$SRC/postinst" configure
NO_SYSTEMD_OUT=$RETURN_OUT
assert_contains "$NO_SYSTEMD_OUT" "systemd is not running here; skipped enabling/starting" "no-systemd postinst message"
assert_contains "$NO_SYSTEMD_OUT" "enable later with: systemctl enable --now gpurun-server.service gpurun-worker.service" "no-systemd postinst hint"
assert_eq "$(wc -l <"$SCEN_SYSLOG" | tr -d ' ')" "0" "no-systemd postinst must not call systemctl"
for f in "$WTOK" "$STOK" "$VTOK" "$CONF" "$INFO"; do
  assert_file "$f"
  assert_mode "$f" 600
done
grep -Fqx 'CPU_SLOTS=1' "$CONF" || fail "CPU_SLOTS must be max(1, 3/2) = 1"
grep -Fqx 'GPU_SLOTS=none' "$CONF" || fail "no-systemd client.conf GPU_SLOTS"
NO_SYSTEMD_INFO=$(cat "$INFO")
assert_contains "$NO_SYSTEMD_INFO" "server:           HOST:7070" "HOST fallback server URL"
assert_contains "$NO_SYSTEMD_INFO" "dashboard:        http://HOST:8080" "HOST fallback dashboard URL"
assert_contains "$NO_SYSTEMD_INFO" "remote configure: gpurun-service configure --server HOST:7070 --insecure --token-stdin" "HOST fallback configure command"
assert_contains "$NO_SYSTEMD_OUT" "$(tr -d '\r\n' <"$WTOK")" "no-systemd postinst prints worker token"
assert_contains "$NO_SYSTEMD_OUT" "server:           HOST:7070" "no-systemd postinst prints info"

: >"$SCEN_SYSLOG"
run_ok "no-systemd prerm deconfigure" sh "$SRC/prerm" deconfigure
assert_contains "$RETURN_OUT" "systemd is not running here; skipped stopping/disabling" "no-systemd prerm message"
assert_eq "$(wc -l <"$SCEN_SYSLOG" | tr -d ' ')" "0" "no-systemd prerm must not call systemctl"
for f in "$WTOK" "$STOK" "$VTOK" "$CONF" "$INFO"; do
  assert_file "$f"
done

# ---- systemctl restart failure/inactive status: postinst still succeeds and reports clearly ------
scenario_init sysfail systemd
export FAKE_SYSTEMCTL_FAIL_CMD=restart
run_ok "postinst with failing restart" sh "$SRC/postinst" configure
assert_contains "$RETURN_OUT" "could not restart gpurun-server.service" "restart failure warning"
assert_contains "$RETURN_OUT" "could not restart gpurun-worker.service" "restart failure warning worker"
assert_contains "$(cat "$SCEN_SYSLOG")" "systemctl enable gpurun-server.service" "failed restart still attempts enable"
for f in "$WTOK" "$STOK" "$VTOK" "$CONF" "$INFO"; do
  assert_file "$f"
done

scenario_init inactive systemd
export FAKE_SYSTEMCTL_INACTIVE_UNITS="gpurun-worker.service"
run_ok "postinst with inactive worker" sh "$SRC/postinst" configure
assert_contains "$RETURN_OUT" "WARNING: gpurun-worker.service is not active" "inactive worker warning"
assert_contains "$RETURN_OUT" "gpurun-server.service is active" "active server status"

echo "PASS: linux system server install tests"
