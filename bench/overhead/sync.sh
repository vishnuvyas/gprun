#!/bin/sh
# Regenerate the native (non-wasm) copy of the guest from bench/gpurun + guest/gpu.
# The ONLY edits are: import path gpurun/guest/gpu -> gpurun/bench/overhead/gpushim, and the shader dir.
set -e
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
for f in main.go model.go cpuref.go; do
  sed 's#"gpurun/guest/gpu"#"gpurun/bench/overhead/gpushim"#' "$root/bench/gpurun/$f" > "$here/cmd/native/$f"
done
cp "$root/guest/gpu/log.go" "$here/gpushim/log.go"
sed 's#"/pkg/shaders/" + name#shaderDir + name#' "$root/guest/gpu/gpu.go" > "$here/gpushim/gpu.go"
