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

# ---- Linux workers with GPU support: cgo wgpu-native over Vulkan (DIST.md section 8.1) ----
# One binary, best device available at run time: a real Vulkan GPU (NVIDIA/AMD/Intel driver) if the
# machine has one, else lavapipe/llvmpipe (Mesa's multi-threaded LLVM-JIT software Vulkan). The
# binary is dynamically linked (glibc) and dlopens libvulkan.so.1 at run time; it needs a Vulkan ICD
# (a driver) there: `apt install libvulkan1 mesa-vulkan-drivers` for llvmpipe.
# GO_IMAGE: bookworm = glibc 2.36, so the built binaries run on Debian 12, Ubuntu 22.04 and newer.
GO_IMAGE ?= golang:1.27-bookworm
# PLATFORM (image-vulkan, test-linux-vulkan, info-vulkan): linux/amd64 or linux/arm64.
PLATFORM ?= linux/amd64
# IMAGE: runtime image name (tag :latest); the test image is $(IMAGE)-test.
IMAGE ?= gpurun-vulkan
# VK_RACE=1: run test-linux-vulkan under the race detector. VK_TEST_ARGS: extra `go test` args.
VK_RACE ?=
VK_TEST_ARGS ?=
VK_ARCHES := amd64 arm64
VK_DOCKER_USER := -e HOST_UID=$(shell id -u) -e HOST_GID=$(shell id -g)
VK_PLATFORM_ARCH := $(notdir $(PLATFORM))
.PHONY: build-vulkan build-linux-vulkan image-vulkan test-linux-vulkan info-vulkan \
        $(addprefix build-linux-vulkan-,$(VK_ARCHES))

# Native build on a Linux host with gcc: bin/gpurun-vulkan (cgo, Vulkan at run time).
build-vulkan: $(if $(filter Linux,$(shell uname -s)),generate)
ifeq ($(shell uname -s),Linux)
	@command -v gcc >/dev/null || { echo "build-vulkan needs gcc (cgo): apt install build-essential"; exit 1; }
	CGO_ENABLED=1 go build -o bin/gpurun-vulkan ./cmd/gpurun
	@echo "built bin/gpurun-vulkan; at run time it needs libvulkan.so.1 and a Vulkan driver (mesa-vulkan-drivers for llvmpipe)"
else
	@echo "build-vulkan is for Linux hosts (this is $(shell uname -s)). From here use Docker instead:"
	@echo "  make build-linux-vulkan        bin/gpurun-linux-vulkan-{amd64,arm64}  (glibc binaries, built in a container)"
	@echo "  make image-vulkan              a runtime image with Vulkan + llvmpipe"
	@echo "On macOS 'make build' already gives the Metal GPU build."
	@exit 1
endif

# Docker build of the glibc/cgo binary for linux/amd64 and linux/arm64: bin/gpurun-linux-vulkan-<arch>.
# Source is mounted read-only, Go's module+build cache lives in the named volume gpurun-vk-cache-<arch>
# (so repeat builds are fast), `make generate` runs inside, the output is chowned to you.
build-linux-vulkan: $(addprefix build-linux-vulkan-,$(VK_ARCHES))

$(addprefix build-linux-vulkan-,$(VK_ARCHES)): build-linux-vulkan-%:
	@mkdir -p bin
	docker run --rm --name gpurun-vk-build-$* --platform linux/$* \
	  -v "$(CURDIR)":/src:ro -v "$(CURDIR)/bin":/out -v gpurun-vk-cache-$*:/cache \
	  -e GOCACHE=/cache/go-build -e GOMODCACHE=/cache/mod $(VK_DOCKER_USER) \
	  $(GO_IMAGE) sh /src/docker/vulkan-build.sh /src /out/gpurun-linux-vulkan-$*

# Runtime image (Dockerfile.vulkan: debian bookworm-slim + libvulkan1 + mesa-vulkan-drivers/lavapipe).
# Run: docker run --rm $(IMAGE) client --server HOST:PORT ... (real GPU passthrough: DIST.md 8.1).
image-vulkan:
	docker build --platform $(PLATFORM) -f Dockerfile.vulkan --build-arg GO_IMAGE=$(GO_IMAGE) -t $(IMAGE) .

# go test ./internal/gpu (cgo) on the software Vulkan device in a container for PLATFORM, then a smoke
# `gpurun run` of the vecscale example. VK_RACE=1 adds -race.
test-linux-vulkan:
	docker build --platform $(PLATFORM) -f Dockerfile.vulkan --build-arg GO_IMAGE=$(GO_IMAGE) --target devtest -t $(IMAGE)-test .
	docker run --rm --name gpurun-vk-test-$(VK_PLATFORM_ARCH) --platform $(PLATFORM) \
	  -v "$(CURDIR)":/src:ro -v gpurun-vk-cache-$(VK_PLATFORM_ARCH):/cache \
	  -e GOCACHE=/cache/go-build -e GOMODCACHE=/cache/mod -e VK_RACE=$(VK_RACE) -e "VK_TEST_ARGS=$(VK_TEST_ARGS)" \
	  $(IMAGE)-test sh /src/docker/vulkan-test.sh /src

# Which Vulkan device would a worker in the image use (llvmpipe vs a real GPU), LLVM vector width
# (in the device name), LP_NUM_THREADS. Pass DOCKER_ARGS for GPU passthrough, e.g.
#   make info-vulkan DOCKER_ARGS='--gpus all'   or   DOCKER_ARGS='--device /dev/dri --group-add video'
DOCKER_ARGS ?=
info-vulkan:
	docker run --rm --name gpurun-vk-info --platform $(PLATFORM) $(DOCKER_ARGS) $(IMAGE) vk-info
