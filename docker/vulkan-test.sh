#!/bin/sh
# Run inside the `devtest` image (Go + lavapipe) by `make test-linux-vulkan`:
#   1. go test ./internal/gpu with cgo on the software Vulkan device (optionally -race),
#   2. a smoke run of `gpurun run` on the vecscale example package.
#   usage: vulkan-test.sh SRC     env: VK_RACE=1, VK_TEST_ARGS (extra go test args)
set -eu
src=$1
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
tar -C "$src" --exclude=./bin --exclude=./.git --exclude=./.claude --exclude=./bench \
    --exclude=./rustguest/.toolchain -cf - . | tar -C "$work" -xf -
cd "$work"
export XDG_RUNTIME_DIR=/tmp/xdg-runtime; mkdir -p -m 700 "$XDG_RUNTIME_DIR"   # silences Mesa WSI warnings
export GOFLAGS="${GOFLAGS:-} -buildvcs=false"
make generate >/dev/null

echo "== Vulkan devices"
go run ./cmd/gpurun client --server 127.0.0.1:1 --list-gpus

race=""; [ "${VK_RACE:-}" = 1 ] && race="-race"
echo "== go test $race ./internal/gpu (cgo; software Vulkan; LP_NUM_THREADS=${LP_NUM_THREADS:-all visible CPUs})"
test_status=0
go test $race -count=1 -timeout 20m -v ${VK_TEST_ARGS:-} ./internal/gpu >"$work/gotest.log" 2>&1 || test_status=$?
grep -E '^(--- |ok|FAIL|PASS|panic)|_test.go:[0-9]+:' "$work/gotest.log" || true
echo "go test exit status: $test_status"

echo "== smoke: gpurun run vecscale on the software device"
go build -o "$work/gpurun" ./cmd/gpurun
sh guest/build_example.sh vecscale >/dev/null
"$work/gpurun" pack guest/dist/vecscale "$work/vecscale.tar"
mkdir -p "$work/in" "$work/out"
# 1,000,000 float32 values i*0.5 (little endian), written by a tiny Go program
cat > "$work/mkvec.go" <<'GO'
package main

import (
	"encoding/binary"
	"math"
	"os"
)

func main() {
	b := make([]byte, 4*1000000)
	for i := 0; i < 1000000; i++ {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(float32(i)*0.5))
	}
	os.WriteFile(os.Args[1], b, 0o644)
}
GO
(cd "$work" && go run mkvec.go "$work/in/vec.f32")
"$work/gpurun" run --no-log --in "$work/in" --out "$work/out" --param factor=3 "$work/vecscale.tar"
cat "$work/out/summary.json"
# CPU reference: sum(3 * 0.5 * i, i < 1e6) = 749999250000 exactly (every product fits a float32).
if grep -q '"sum": 749999250000$' "$work/out/summary.json"; then
    echo "smoke: result matches the CPU reference (sum 749999250000)"
else
    echo "smoke: RESULT DIFFERS from the CPU reference sum 749999250000"
    test_status=1
fi
exit $test_status
