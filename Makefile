# gpurun build. The protobuf/gRPC code in internal/pb is generated, not committed.
.PHONY: all generate build test vet lint-proto clean-generated

all: build

generate:
	go generate ./...

build: generate
	go build -o bin/gpurun ./cmd/gpurun

vet: generate
	go vet ./...

test: generate
	go test ./...

# Lint proto/gpurun.proto with buf (pinned in tools/go.mod).
lint-proto:
	cd proto && go tool -modfile=../tools/go.mod buf lint

clean-generated:
	rm -f internal/pb/*.pb.go
