#!/bin/sh
# Build the cgo (wgpu / Vulkan) gpurun inside a Go container. Used by `make build-linux-vulkan-*`
# and by Dockerfile.vulkan.
#   usage: vulkan-build.sh SRC OUTFILE
# SRC may be read-only: the tree is copied to a scratch dir (generated protobuf code is not
# committed, so `make generate` has to write into it). If HOST_UID/HOST_GID are set, OUTFILE is
# chowned to them so a bind-mounted bin/ never ends up with root-owned files.
set -eu
src=$1 out=$2
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
tar -C "$src" --exclude=./bin --exclude=./.git --exclude=./.claude --exclude=./bench \
    --exclude=./rustguest/.toolchain -cf - . | tar -C "$work" -xf -
cd "$work"
export GOFLAGS="${GOFLAGS:-} -buildvcs=false"
make generate >/dev/null
CGO_ENABLED=1 go build -trimpath -o "$out" ./cmd/gpurun
# The glibc this binary needs at least: the newest GLIBC_x.y symbol version it references.
glibc=$(objdump -T "$out" | grep -o 'GLIBC_[0-9.]*' | sort -Vu | tail -1)
echo "built $out ($(go version | cut -d' ' -f3), $(uname -m)); needs $glibc, dynamically links:"
readelf -d "$out" | sed -n 's/.*NEEDED.*\[\(.*\)\]/  \1/p'
if [ -n "${HOST_UID:-}" ]; then chown "$HOST_UID:${HOST_GID:-$HOST_UID}" "$out"; fi
