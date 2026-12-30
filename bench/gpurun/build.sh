#!/bin/sh
# usage: bench/gpurun/build.sh  -> bench/gpurun/dist/{main.wasm,manifest.json,shaders/} and dist.tar
set -e
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
out=$here/dist
rm -rf "$out"; mkdir -p "$out"
(cd "$root" && GOOS=wasip1 GOARCH=wasm go build -o "$out/main.wasm" ./bench/gpurun)
cp "$here/manifest.json" "$out/"
cp -r "$here/shaders" "$out/"
GPURUN=${GPURUN:-$root/bin/gpurun}
[ -x "$GPURUN" ] || GPURUN=gpurun
"$GPURUN" pack "$out" "$here/gptbench.tar"
echo "built $here/gptbench.tar"
