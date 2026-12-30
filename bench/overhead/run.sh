#!/bin/sh
# usage: run.sh <L0|L1|L2b|L2a|L3a|L3b> [steps]   (takes the shared GPU lock for the duration of ONE run)
# L0 = gpurun run (wasm+wazero+ABI); L1 = native guest, in-process Device; L2b = replay, pass-per-dispatch, 1 submit/step,
# no syncs; L2a = replay, single pass/step; L3a/L3b = L2a/L2b with GPU timestamps.
set -e
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
cd "$root"
layer=$1; steps=${2:-200}
lock=$root/bench/.gpu-lock
until mkdir "$lock" 2>/dev/null; do echo "gpu lock held, waiting..." >&2; sleep 30; done
trap 'rmdir "$lock"' EXIT INT TERM
echo "=== $layer steps=$steps $(uptime)"
case $layer in
  L0) "$here/bin/gpurun" run -no-log -in bench/data bench/gpurun/gptbench.tar -- -steps "$steps" ;;
  L1) OVH_SHADERS=$root/bench/gpurun/shaders "$here/bin/native" -steps "$steps" -data bench/data ;;
  L2b) OVH_MODE=ppd OVH_STEPS=$steps OVH_SHADERS=$root/bench/gpurun/shaders "$here/bin/native" ;;
  L2a) OVH_MODE=1pass OVH_STEPS=$steps OVH_SHADERS=$root/bench/gpurun/shaders "$here/bin/native" ;;
  L3a) OVH_TS=1 OVH_MODE=1pass OVH_STEPS=$steps OVH_SHADERS=$root/bench/gpurun/shaders "$here/bin/native" ;;
  L3b) OVH_TS=1 OVH_MODE=ppd OVH_STEPS=$steps OVH_SHADERS=$root/bench/gpurun/shaders "$here/bin/native" ;;
esac
