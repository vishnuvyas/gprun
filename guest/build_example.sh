#!/bin/sh
# usage: build_example.sh <name>  -> guest/dist/<name>/{main.wasm,manifest.json,shaders/}
set -e
here=$(cd "$(dirname "$0")" && pwd)
name=$1
out=$here/dist/$name
rm -rf "$out"; mkdir -p "$out"
(cd "$here/.." && GOOS=wasip1 GOARCH=wasm go build -o "$out/main.wasm" ./guest/examples/$name)
cp "$here/examples/$name/manifest.json" "$out/"
cp -r "$here/examples/$name/shaders" "$out/"
echo "built $out  (pack: gpurun pack $out $name.tar)"
