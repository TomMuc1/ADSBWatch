# Uses a project-local Go 1.20 toolchain in .toolchain/ if present (it does not touch
# any system Go), otherwise the go command found in PATH.
ROOT    := $(CURDIR)
export GOFLAGS := -mod=readonly
ifneq ($(wildcard $(ROOT)/.toolchain/go/bin/go),)
GOROOT  := $(ROOT)/.toolchain/go
export GOROOT
export GOPATH  := $(ROOT)/.toolchain/gopath
export GOCACHE := $(ROOT)/.toolchain/cache
export PATH    := $(GOROOT)/bin:$(PATH)
GO      := $(GOROOT)/bin/go
else
GO      := go
endif
VERSION ?= 0.0.0-dev
PUBLIC  ?= ../ADSBWatch
BIN     := build/adsbwatchd

.PHONY: all test vet build build-pi vet-pi check-minos app dmg pi check-private public clean

all: test build check-minos

test:
	$(GO) vet ./...
	$(GO) test ./...

# Release-style build for the Mac mini (Intel, macOS 10.14).
build:
	mkdir -p build
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 $(GO) build -trimpath \
		-ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/adsbwatchd

# Raspberry Pi OS: static binaries for 64-bit (linux/arm64) and 32-bit (linux/arm,
# ARMv6, so that it also runs on the Pi Zero and Pi 1).
build-pi:
	mkdir -p build/linux-arm64 build/linux-armhf
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath \
		-ldflags "-s -w -X main.version=$(VERSION)" -o build/linux-arm64/adsbwatchd ./cmd/adsbwatchd
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 $(GO) build -trimpath \
		-ldflags "-s -w -X main.version=$(VERSION)" -o build/linux-armhf/adsbwatchd ./cmd/adsbwatchd

# Vet for both Pi architectures (also compiles *_linux.go files and tests).
vet-pi:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) vet ./...
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 $(GO) vet ./...

check-minos: build
	./scripts/check-minos.sh 10.14 $(BIN)

# ADSBWatch.app (menu bar app + service), ad-hoc signed.
app: build
	./scripts/make-app.sh $(VERSION)

# dist/ADSBWatch-<version>.dmg with ADSBWatch.app, link to /Applications and notes.
dmg: app
	./scripts/make-dmg.sh $(VERSION)

# dist/adsbwatch-pi-<version>.tar.gz for the Raspberry Pi (install.sh + service + binary).
pi: build-pi
	./scripts/make-pi.sh $(VERSION)

# Search all project files for private data (patterns in privat/private-patterns).
check-private:
	./scripts/check-private.sh .

# Copy the publishable files (allow list in the script) into the public repository.
public:
	./scripts/make-public.sh $(PUBLIC)

clean:
	rm -rf build dist
