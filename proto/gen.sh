#!/bin/sh
# Regenerates internal/pb from proto/gpurun.proto using the private toolchain in ../.tools/bin
# (buf, protoc-gen-go, protoc-gen-go-grpc; install with `go install` into that directory).
set -e
cd "$(dirname "$0")"
../.tools/bin/buf lint
../.tools/bin/buf generate
echo "generated into ../internal/pb"
