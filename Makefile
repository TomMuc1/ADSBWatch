# Uses a project-local Go 1.27 toolchain in .toolchain/ if present (it does not touch
# any system Go), otherwise the go command found in PATH. On Apple Silicon the tools are in
# folders ending in _arm64.
# Go without make, from the project folder (on Apple Silicon go_arm64 instead of go):
#   export GOROOT=$PWD/.toolchain/go PATH=$PWD/.toolchain/go/bin:$PATH GOPATH=$PWD/.toolchain/gopath GOCACHE=$PWD/.toolchain/cache
ROOT    := $(CURDIR)
ARCH    := $(if $(filter arm64,$(shell uname -m)),_arm64)
export GOFLAGS := -mod=readonly
# Never fetch another Go version by itself.
export GOTOOLCHAIN := local
ifneq ($(wildcard $(ROOT)/.toolchain/go$(ARCH)/bin/go),)
GOROOT  := $(ROOT)/.toolchain/go$(ARCH)
export GOROOT
export GOPATH  := $(ROOT)/.toolchain/gopath
export GOCACHE := $(ROOT)/.toolchain/cache
export PATH    := $(GOROOT)/bin:$(PATH)
GO      := $(GOROOT)/bin/go
else
GO      := go
endif
VERSION ?= 0.0.0-dev
# Our receiver dump1090-aw that the Raspberry Pi package brings along.
RECEIVER_VERSION ?= 1.2.0
PUBLIC  ?= public
BIN     := build/adsbwatchd

.PHONY: all test vet build build_pi pi_bench-bin vet_pi pi_ready pi check_private public clean

all: test build

test:
	@out=$$(gofmt -l cmd internal tools); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	$(GO) vet ./...
	$(GO) test -race ./...

# Build for this computer (development, --replay); cgo (C SQLite) with the native C compiler.
build:
	mkdir -p build
	CGO_ENABLED=1 $(GO) build -trimpath \
		-ldflags "-s -w -X main.version=$(VERSION) $(TEST_FLAGS)" -o $(BIN) ./cmd/adsbwatchd

# Raspberry Pi: cgo with zig as the C compiler (project-local, .toolchain/zig); SQLite and musl
# are linked in statically. 32-bit is ARMv6 (also runs on the Pi Zero and Pi 1).
ZIG        := $(ROOT)/.toolchain/zig$(ARCH)/zig
ZIGCACHE   := ZIG_GLOBAL_CACHE_DIR=$(ROOT)/.toolchain/zig-cache ZIG_LOCAL_CACHE_DIR=$(ROOT)/.toolchain/zig-cache
PI_LDFLAGS := -linkmode external -extldflags "-static -s"
PI64_ENV   := $(ZIGCACHE) CC="$(ZIG) cc -target aarch64-linux-musl" CGO_ENABLED=1 GOOS=linux GOARCH=arm64
PI32_ENV   := $(ZIGCACHE) CC="$(ZIG) cc -target arm-linux-musleabihf -mcpu=arm1176jzf_s" CGO_ENABLED=1 GOOS=linux GOARCH=arm GOARM=6

# A test version (x-test1) also accepts updates signed with the test key, and looks for them under UPDATE_URL if given.
UPDATE_URL ?=
UPDATE     := adsbwatch/internal/update
define TEST_FLAGS
$(if $(findstring -test,$(VERSION)),-X $(UPDATE).testKey=$$($(GO) run ./cmd/updatekey test) $(if $(UPDATE_URL),-X $(UPDATE).releases=$(UPDATE_URL)))
endef

build_pi:
	mkdir -p build/linux-arm64 build/linux-armhf
	$(PI64_ENV) $(GO) build -trimpath \
		-ldflags '-s -w -X main.version=$(VERSION) '"$(TEST_FLAGS)"' $(PI_LDFLAGS)' -o build/linux-arm64/adsbwatchd ./cmd/adsbwatchd
	$(PI32_ENV) $(GO) build -trimpath \
		-ldflags '-s -w -X main.version=$(VERSION) '"$(TEST_FLAGS)"' $(PI_LDFLAGS)' -o build/linux-armhf/adsbwatchd ./cmd/adsbwatchd

# Benchmark test binaries for the 32-bit Pi in build/pi_bench/ (used by tools/vergleich/pi_bench.sh).
PI_BENCH_PKGS := poller store figures/query
pi_bench-bin:
	mkdir -p build/pi_bench
	for p in $(PI_BENCH_PKGS); do \
		$(PI32_ENV) $(GO) test -c -ldflags '$(PI_LDFLAGS)' -o build/pi_bench/$$(basename $$p).test ./internal/$$p || exit 1; \
	done

# Vet for both Pi architectures (also compiles *_linux.go files and tests).
vet_pi:
	$(PI64_ENV) $(GO) vet ./...
	$(PI32_ENV) $(GO) vet ./...

# Keys and news for the version are there.
pi_ready:
	$(GO) run ./cmd/updatekey ready $(VERSION)

# dist/adsbwatch_pi_<version>.tar.gz for the Raspberry Pi (install.sh + service + binary + dump1090-aw).
pi: pi_ready build_pi
	./scripts/make_pi.sh $(VERSION) $(RECEIVER_VERSION)

# Search all project files for private data (patterns in privat/private_patterns).
check_private:
	./scripts/check_private.sh .

# Copy the publishable files (allow list in the script) into the public repository.
public:
	./scripts/make_public.sh $(PUBLIC)

clean:
	rm -rf build dist
