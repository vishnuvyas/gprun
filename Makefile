# gpurun build. The protobuf/gRPC code in internal/pb is generated, not committed.
.PHONY: all generate build build-linux test vet lint-proto clean-generated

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

# Lint proto/gpurun.proto with buf (pinned in tools/go.mod).
lint-proto:
	cd proto && go tool -modfile=../tools/go.mod buf lint

clean-generated:
	rm -f internal/pb/*.pb.go
