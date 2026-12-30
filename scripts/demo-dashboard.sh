#!/usr/bin/env bash
# Demo of the live dashboard (WEB.md, internal/web/INTEGRATION.md): starts a real `gpurun serve` (plaintext loopback),
# two real workers and seeds a realistic mix of jobs. Prints the URL and the view token; Ctrl-C stops everything it
# started (only those PIDs) and removes the temporary directory.
#
#   scripts/demo-dashboard.sh [--no-gpu] [--history N] [--queue N] [--http-port P] [--keep] [--no-seed]
#
#   --no-gpu     the first worker has no GPU slot either (GPU jobs then stay queued: a good queue demo)
#   --history N  number of tiny finished jobs to create (default 300, so history pagination is real)
#   --queue N    number of queued jobs (default 120)
#   --keep       keep the temp directory on exit (default: removed)
#   --no-seed    only start the server and the workers
#
# Needs: go (to build bin/gpurun and the example guests), python3. The Metal worker uses the real GPU:
# if you share the machine, hold your GPU lock while this runs.
set -u
here=$(cd "$(dirname "$0")/.." && pwd)
cd "$here"

NOGPU=0 HIST=300 QUEUE=120 KEEP=0 SEED=1 HPORT=""
while [ $# -gt 0 ]; do
  case $1 in
    --no-gpu) NOGPU=1 ;;
    --history) HIST=$2; shift ;;
    --queue) QUEUE=$2; shift ;;
    --http-port) HPORT=$2; shift ;;
    --keep) KEEP=1 ;;
    --no-seed) SEED=0 ;;
    -h|--help) sed -n 2,14p "$0"; exit 0 ;;
    *) echo "unknown flag $1" >&2; exit 2 ;;
  esac
  shift
done

BIN=$here/bin/gpurun
[ -x "$BIN" ] || { echo "building bin/gpurun"; make build >/dev/null || exit 1; }
DIR=$(mktemp -d "${TMPDIR:-/tmp}/gpurun-demo.XXXXXX")
PIDS=""
cleanup() {
  trap - INT TERM EXIT
  echo; echo "stopping what this script started..."
  # workers first (a worker with a checkpointing job tries to hand it back to the server on SIGTERM), then the server;
  # anything still alive after 8 s is killed
  for p in $(echo $PIDS | tr ' ' '\n' | sed '1!G;h;$!d'); do
    kill "$p" 2>/dev/null
    for i in $(seq 1 16); do kill -0 "$p" 2>/dev/null || break; sleep 0.5; done
    kill -9 "$p" 2>/dev/null
    wait "$p" 2>/dev/null
  done
  if [ "$KEEP" = 1 ]; then echo "kept $DIR"; else rm -rf "$DIR"; fi
}
trap cleanup INT TERM EXIT

freeport() { python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])'; }
tok() { python3 -c 'import secrets;print(secrets.token_urlsafe(24))'; }

GPORT=$(freeport); [ -n "$HPORT" ] || HPORT=$(freeport)
tok >"$DIR/worker.tok"; tok >"$DIR/submit.tok"; tok >"$DIR/view.tok"
SRV=127.0.0.1:$GPORT
export GPURUN_SERVER=$SRV
sub() { "$BIN" submit --insecure --token-file "$DIR/submit.tok" "$@"; }
cli() { "$BIN" "$1" --insecure --token-file "$DIR/submit.tok" "${@:2}"; }

"$BIN" serve --data-dir "$DIR/data" --listen "$SRV" --http-addr "127.0.0.1:$HPORT" \
  --worker-token-file "$DIR/worker.tok" --submit-token-file "$DIR/submit.tok" --view-token-file "$DIR/view.tok" \
  --log-level warn >"$DIR/server.log" 2>&1 &
PIDS="$PIDS $!"
for i in $(seq 1 50); do curl -fs "http://127.0.0.1:$HPORT/healthz" >/dev/null 2>&1 && break; sleep 0.2; done
curl -fs "http://127.0.0.1:$HPORT/healthz" >/dev/null || { echo "server did not start:"; cat "$DIR/server.log"; exit 1; }

gpuflag=auto; [ $NOGPU = 1 ] && gpuflag=none
"$BIN" client --server "$SRV" --insecure --token-file "$DIR/worker.tok" --name metal-gpu --work-dir "$DIR/w-gpu" \
  --gpu-slots $gpuflag --cpu-slots 4 --log-level warn >"$DIR/worker-gpu.log" 2>&1 &
GPUPID=$!; PIDS="$PIDS $GPUPID"
"$BIN" client --server "$SRV" --insecure --token-file "$DIR/worker.tok" --name cpu-only --work-dir "$DIR/w-cpu" \
  --gpu-slots none --cpu-slots 3 --log-level warn >"$DIR/worker-cpu.log" 2>&1 &
PIDS="$PIDS $!"

echo "dashboard: http://127.0.0.1:$HPORT/"
echo "view token (login page): $(cat "$DIR/view.tok")"
echo "gRPC: $SRV   (CLI: GPURUN_SERVER=$SRV $BIN jobs list --insecure --token-file $DIR/submit.tok)"

if [ $SEED = 1 ]; then
  # ---- build + pack the guests (cached under guest/dist) ----
  PK=$DIR/pkgs; mkdir -p "$PK" "$DIR/in"
  for n in vecscale matmul mlp nbody failure ckptdemo; do
    sh guest/build_example.sh $n >/dev/null && "$BIN" pack guest/dist/$n "$PK/$n.tar" >/dev/null
  done
  d=guest/dist/cpuhash; mkdir -p $d && GOOS=wasip1 GOARCH=wasm go build -o $d/main.wasm ./guest/examples/cpuhash \
    && cp guest/examples/cpuhash/manifest.json $d/ && "$BIN" pack $d "$PK/cpuhash.tar" >/dev/null
  d=guest/dist/logspam; mkdir -p $d && GOOS=wasip1 GOARCH=wasm go build -o $d/main.wasm ./internal/web/ui/test/guests/logspam \
    && cp internal/web/ui/test/guests/logspam/manifest.json $d/ && "$BIN" pack $d "$PK/logspam.tar" >/dev/null
  python3 - "$DIR/in" <<'PY'
import struct, sys, math
d = sys.argv[1]
with open(d + "/vec.f32", "wb") as f:
    f.write(b"".join(struct.pack("<f", math.sin(i / 1000.0)) for i in range(1 << 20)))
open(d + "/notes.txt", "w").write("hello from the demo\n" * 2000)
PY
  echo "seeding..."
  # 1. finished history: tiny CPU jobs (cheap, fast)
  i=0; while [ $i -lt $HIST ]; do
    sub --name "tiny-$(printf %04d $i)" --param limit=2000 --input notes.txt="$DIR/in/notes.txt" "$PK/cpuhash.tar" >/dev/null 2>&1
    i=$((i+1))
  done
  # 2. quick GPU jobs, CPU jobs with inputs, a failing job
  for f in 2 3 5; do sub --name "vecscale-x$f" --param factor=$f --input vec.f32="$DIR/in/vec.f32" "$PK/vecscale.tar" >/dev/null 2>&1; done
  sub --name matmul-512 "$PK/matmul.tar" -- -n 512 -iters 5 >/dev/null 2>&1
  sub --name mlp-demo "$PK/mlp.tar" >/dev/null 2>&1
  sub --name nbody-2048 "$PK/nbody.tar" -- -n 2048 -steps 50 >/dev/null 2>&1
  sub --name cpuhash-inputs --param limit=3000000 --input-dir "$DIR/in" "$PK/cpuhash.tar" >/dev/null 2>&1
  sub --name failing-shader --priority 1 "$PK/failure.tar" -- shader >/dev/null 2>&1
  # wait for the batch to finish (with --no-gpu the GPU jobs never run, so wait only for the others, at most 2 minutes)
  for i in $(seq 1 120); do
    n=$(cli jobs list --status queued,offered,staging,running,uploading --json --limit 1000 2>/dev/null | python3 -c '
import json,sys
js=json.load(sys.stdin); js=js.get("jobs",js) if isinstance(js,dict) else js
nogpu=sys.argv[1]=="1"
print(len([j for j in js if not (nogpu and j.get("spec",{}).get("requirements",{}).get("gpu"))]))' "$NOGPU" 2>/dev/null || echo 99)
    [ "${n:-99}" = 0 ] && break; sleep 1
  done
  # 3. a job that prints a lot, odd names, a cancelled job, a paused one, long running ones (CPU-only guest "logspam")
  sub --name "noisy-training-log" "$PK/logspam.tar" -- -lines 120000 >/dev/null 2>&1
  sub --name "failing-logspam" "$PK/logspam.tar" -- -lines 300 -fail >/dev/null 2>&1
  sub --name '<img src=x onerror=alert(1)> html & "quotes" name' "$PK/logspam.tar" -- -lines 50 >/dev/null 2>&1
  sub --name "an-extremely-long-job-name-that-goes-on-and-on-to-check-that-the-layout-wraps-it-instead-of-overflowing-0123456789" "$PK/logspam.tar" -- -lines 50 >/dev/null 2>&1
  c=$(sub --name cancel-me "$PK/logspam.tar" -- -lines 20 -seconds 100 2>/dev/null)
  sleep 3; cli jobs cancel "$c" >/dev/null 2>&1
  sub --name long-running --priority 9 "$PK/logspam.tar" -- -lines 20000 -seconds 900 >/dev/null 2>&1
  p=$(sub --name paused-job --priority 9 "$PK/logspam.tar" -- -lines 100 -seconds 600 2>/dev/null)
  sleep 4; cli jobs pause "$p" >/dev/null 2>&1
  [ $NOGPU = 1 ] || sub --name long-checkpointing --priority 9 --checkpoint-every 30s "$PK/ckptdemo.tar" -- -steps 600 -delay 2s -every 10 >/dev/null 2>&1
  # 4. the queue: mixed priorities, some wanting more cpu slots than are free, some never schedulable
  j=0; while [ $j -lt $QUEUE ]; do
    pr=$(( (j * 7) % 9 - 3 )); sl=2
    case $((j % 8)) in 3) sl=3 ;; 6) sl=1 ;; esac
    if [ $((j % 10)) = 9 ]; then sl=16; fi            # more than any worker has: never runs
    if [ $((j % 5)) = 4 ]; then
      sub --name "queued-matmul-$j" --priority $pr "$PK/matmul.tar" -- -n 256 -iters 3 >/dev/null 2>&1
    else
      sub --name "queued-sweep-$j" --priority $pr --cpu-slots $sl "$PK/logspam.tar" -- -lines 200 -seconds 30 >/dev/null 2>&1
    fi
    j=$((j+1))
  done
  echo "seeded: $HIST tiny jobs, GPU/CPU/failing/cancelled/paused/long jobs and $QUEUE queued jobs"
fi
echo
echo "Ctrl-C to stop. Open http://127.0.0.1:$HPORT/ and log in with the view token above."
while :; do sleep 3600 & wait $!; done
