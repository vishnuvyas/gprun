# gpurun build. The protobuf/gRPC code in internal/pb is generated, not committed.
.PHONY: all generate build build-linux test test-race vet lint-proto clean-generated pkg-macos pkg-macos-universal clean-pkg-macos pkg-linux pkg-linux-deb clean-pkg-linux linux-check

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

# ---- macOS per-user package + LaunchAgent (DIST.md section 18, packaging/macos/README.md) ----
# make pkg-macos             dist/gpurun-<version>-<arch>.pkg for this Mac's architecture (Metal GPU build, cgo)
# make pkg-macos-universal   dist/gpurun-<version>-universal.pkg (arm64 + x86_64 binary joined with lipo)
# The package installs for the current user only (no root) and runs the client as a launchd LaunchAgent.
# Unsigned by default. Optional: SIGN_IDENTITY_INSTALLER="Developer ID Installer: NAME (TEAM)" (productsign),
# CODESIGN_IDENTITY="Developer ID Application: NAME (TEAM)" (binary; default ad-hoc),
# NOTARIZE=1 NOTARY_PROFILE=name (xcrun notarytool submit --wait + stapler staple; needs both identities).
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
PKG_ID ?= org.gpurun.client
LAUNCHD_LABEL ?= org.gpurun.client
MACOS_PKG_DIR ?= dist
MACOS_BUILD_DIR ?= build/macos
MACOS_HOST_ARCH := $(if $(filter arm64 aarch64,$(shell uname -m)),arm64,x86_64)
MACOS_LDFLAGS = -X main.version=$(VERSION)
export SIGN_IDENTITY_INSTALLER CODESIGN_IDENTITY NOTARIZE NOTARY_PROFILE

# macos_go_build ARCH(arm64|x86_64) OUTPUT: a cgo build for that architecture (clang -arch does the cross-arch part)
macos_go_build = CGO_ENABLED=1 GOOS=darwin GOARCH=$(if $(filter x86_64,$(1)),amd64,arm64) \
	CC="clang -arch $(1)" CXX="clang++ -arch $(1)" \
	go build -ldflags "$(MACOS_LDFLAGS)" -o $(2) ./cmd/gpurun

macos-check:
	@[ "$$(uname -s)" = Darwin ] || { echo "pkg-macos builds a macOS package: run it on a Mac"; exit 1; }
	@command -v pkgbuild >/dev/null && command -v productbuild >/dev/null || { echo "needs pkgbuild/productbuild (Xcode command line tools)"; exit 1; }

pkg-macos: macos-check generate
	@mkdir -p $(MACOS_BUILD_DIR)
	$(call macos_go_build,$(MACOS_HOST_ARCH),$(MACOS_BUILD_DIR)/gpurun-$(MACOS_HOST_ARCH))
	BIN=$(MACOS_BUILD_DIR)/gpurun-$(MACOS_HOST_ARCH) OUT=$(MACOS_PKG_DIR)/gpurun-$(VERSION)-$(MACOS_HOST_ARCH).pkg \
	  VERSION=$(VERSION) PKG_ID=$(PKG_ID) LAUNCHD_LABEL=$(LAUNCHD_LABEL) ARCH=$(MACOS_HOST_ARCH) \
	  bash packaging/macos/build-pkg.sh

# Needs clang able to link both architectures (the Xcode command line tools can); cogentcore/webgpu ships
# the wgpu-native library for darwin/arm64 and darwin/amd64.
pkg-macos-universal: macos-check generate
	@mkdir -p $(MACOS_BUILD_DIR)
	$(call macos_go_build,arm64,$(MACOS_BUILD_DIR)/gpurun-arm64)
	$(call macos_go_build,x86_64,$(MACOS_BUILD_DIR)/gpurun-x86_64)
	lipo -create -output $(MACOS_BUILD_DIR)/gpurun-universal $(MACOS_BUILD_DIR)/gpurun-arm64 $(MACOS_BUILD_DIR)/gpurun-x86_64
	BIN=$(MACOS_BUILD_DIR)/gpurun-universal OUT=$(MACOS_PKG_DIR)/gpurun-$(VERSION)-universal.pkg \
	  VERSION=$(VERSION) PKG_ID=$(PKG_ID) LAUNCHD_LABEL=$(LAUNCHD_LABEL) ARCH=universal \
	  bash packaging/macos/build-pkg.sh

# Removes only the two output directories (build/macos and dist).
clean-pkg-macos:
	rm -r -f $(MACOS_BUILD_DIR) $(MACOS_PKG_DIR)

# ---- Linux Debian package + rootless installer (DIST.md section 19, packaging/linux/README.md) ----
# make pkg-linux / pkg-linux-deb   dist/gpurun_$(VERSION)_$(LINUX_ARCH).deb + dist/gpurun-install
# The client is the native cgo/Vulkan build (GPU-capable; libvulkan.so.1 and a Vulkan ICD are needed
# at run time, e.g. libvulkan1 + mesa-vulkan-drivers). Standard FHS .deb for sudo apt install.
# GO_IMAGE is shared with the Docker Vulkan targets above (make build-linux-vulkan); pkg-linux-deb
# compiles natively on a Linux host with gcc and dpkg-deb.
LINUX_HOST_ARCH := $(shell dpkg --print-architecture 2>/dev/null || uname -m | sed -e 's/^x86_64$$/amd64/' -e 's/^aarch64$$/arm64/')
LINUX_ARCH ?= $(LINUX_HOST_ARCH)
LINUX_PKG_DIR ?= dist
LINUX_BUILD_DIR ?= build/linux
LINUX_LDFLAGS = -X main.version=$(VERSION)

linux-check:
	@[ "$$(uname -s)" = Linux ] || { echo "pkg-linux builds a Debian package: run it on Linux"; exit 1; }
	@host="$$(dpkg --print-architecture 2>/dev/null || printf '%s' "$(LINUX_HOST_ARCH)")"; \
	  if [ "$(LINUX_ARCH)" != "$$host" ]; then \
	    echo "pkg-linux-deb: LINUX_ARCH=$(LINUX_ARCH) does not match host architecture $$host; this target builds a native binary only" >&2; \
	    echo "  build on a $(LINUX_ARCH) host/container, or set LINUX_ARCH=$$host" >&2; \
	    exit 1; \
	  fi
	@command -v gcc >/dev/null || { echo "pkg-linux-deb needs gcc (cgo): apt install build-essential"; exit 1; }
	@command -v dpkg-deb >/dev/null || { echo "pkg-linux-deb needs dpkg-deb: apt install dpkg"; exit 1; }

pkg-linux: pkg-linux-deb

pkg-linux-deb: linux-check generate
	@mkdir -p $(LINUX_BUILD_DIR) $(LINUX_PKG_DIR)
	CGO_ENABLED=1 GOOS=linux GOARCH=$(LINUX_ARCH) go build -ldflags "$(LINUX_LDFLAGS)" -o $(LINUX_BUILD_DIR)/gpurun-$(LINUX_ARCH) ./cmd/gpurun
	BIN=$(LINUX_BUILD_DIR)/gpurun-$(LINUX_ARCH) OUT=$(LINUX_PKG_DIR)/gpurun_$(VERSION)_$(LINUX_ARCH).deb \
	  VERSION=$(VERSION) PKG_ID=$(PKG_ID) ARCH=$(LINUX_ARCH) WORK=$(LINUX_BUILD_DIR)/deb \
	  bash packaging/linux/build-deb.sh
	install -m 755 packaging/linux/gpurun-install $(LINUX_PKG_DIR)/gpurun-install

# Removes the Linux package build directory and .deb/installer outputs.
clean-pkg-linux:
	rm -r -f $(LINUX_BUILD_DIR)
	rm -f $(LINUX_PKG_DIR)/gpurun_*.deb $(LINUX_PKG_DIR)/gpurun-install
