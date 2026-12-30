# gpurun build. The protobuf/gRPC code in internal/pb is generated, not committed.
.PHONY: all generate build build-linux test test-race vet lint-proto clean-generated

all: build

generate:
	go generate ./...

build: generate
	go build -o bin/gpurun ./cmd/gpurun

# Static CPU-only Linux workers (no cgo, so no GPU): bin/gpurun-linux-{amd64,arm64}.
build-linux: generate
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/gpurun-linux-amd64 ./cmd/gpurun
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/gpurun-linux-arm64 ./cmd/gpurun

vet: generate
	go vet ./...

test: generate
	go test ./...

# The whole suite under the race detector (see TESTING.md). cmd/gpurun's end-to-end tests alone take
# ~12 minutes under -race, which is more than go test's default 10 minute timeout, so the timeout
# is set here (not in the tests). internal/gpu (needs the real GPU) and bench/ are excluded.
# Per package, e.g.: make test-race RACE_PKGS=./internal/client RACE_FLAGS=-count=5
RACE_PKGS ?= $(shell go list ./cmd/... ./internal/... ./guest/... | grep -v '/internal/gpu$$')
RACE_FLAGS ?=
test-race: generate
	go test -race -timeout 45m -p 2 -skip TestRealGPUInfo $(RACE_FLAGS) $(RACE_PKGS)

# Lint proto/gpurun.proto with buf (pinned in tools/go.mod).
lint-proto:
	cd proto && go tool -modfile=../tools/go.mod buf lint

clean-generated:
	rm -f internal/pb/*.pb.go
