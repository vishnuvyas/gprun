#!/bin/sh
# usage: setup.sh [OUT]   (default OUT=${TMPDIR:-/tmp}/preview-test)
# Builds bin/gpurun (make build), the example guests, the test guests, the Rust guest (if its package is
# available in the main checkout) and bench/gpurun, packs them into OUT/pkgs/*.tar, then generates the
# deterministic inputs and OUT/jobs.json for the test server.
set -e
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../../../.." && pwd)
OUT=${1:-${TMPDIR:-/tmp}/preview-test}
export GOCACHE=${GOCACHE:-${TMPDIR:-/tmp}/gocache}
mkdir -p "$OUT/pkgs" "$OUT/build"
cd "$root"
[ -x bin/gpurun ] || make build
GPURUN=$root/bin/gpurun

pack() { # pack <name> <dir>
  "$GPURUN" pack "$2" "$OUT/pkgs/$1.tar" >/dev/null
  echo "packed $1"
}
for ex in vecscale matmul mlp nbody cpuhash failure ckptdemo; do
  if [ -d "guest/examples/$ex/shaders" ]; then
    sh guest/build_example.sh "$ex" >/dev/null
    pack "$ex" "guest/dist/$ex"
  else # build_example.sh insists on a shaders/ directory (cpuhash has none): same steps without it
    d=$OUT/build/$ex; rm -rf "$d"; mkdir -p "$d"
    GOOS=wasip1 GOARCH=wasm go build -o "$d/main.wasm" "./guest/examples/$ex"
    cp "guest/examples/$ex/manifest.json" "$d/"
    pack "$ex" "$d"
  fi
done
for g in spin hang wasitest memhog microbench shadercheck; do
  d=$OUT/build/$g
  rm -rf "$d"; mkdir -p "$d"
  GOOS=wasip1 GOARCH=wasm go build -o "$d/main.wasm" "./internal/web/ui/preview/test/guests/$g"
  cp "internal/web/ui/preview/test/guests/$g/manifest.json" "$d/"
  pack "$g" "$d"
done
# bench/gpurun (read only: build into OUT, not into the bench directory)
d=$OUT/build/gptbench
rm -rf "$d"; mkdir -p "$d"
GOOS=wasip1 GOARCH=wasm go build -o "$d/main.wasm" ./bench/gpurun
cp bench/gpurun/manifest.json "$d/"; cp -r bench/gpurun/shaders "$d/"
pack gptbench "$d"
# Rust guest: only if a prebuilt package exists (the private toolchain lives in the main checkout)
for r in "$root/rustguest/pkg" "$root/../../../rustguest/pkg"; do
  if [ -f "$r/main.wasm" ]; then pack rustguest "$r"; break; fi
done
go run ./internal/web/ui/preview/test/gen -out "$OUT"
echo "setup done: $OUT"
go build -o "$OUT/server" ./internal/web/ui/preview/test/server
echo "server binary: $OUT/server"
