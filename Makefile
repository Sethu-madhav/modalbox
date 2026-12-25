BINARY   := modalbox
PKG      := ./cmd/modalbox
VERSION  := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS  := -s -w -X main.version=$(VERSION)
PREFIX   ?= $(HOME)/.local/bin

PLATFORMS := \
	darwin/arm64 \
	darwin/amd64 \
	linux/amd64 \
	linux/arm64 \
	windows/amd64 \
	windows/arm64

.PHONY: all build install build-all test test-outage vet fmt-check check smoke bench clean

all: build

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o bin/$(BINARY) $(PKG)

install: build
	@mkdir -p "$(PREFIX)"
	install -m 0755 bin/$(BINARY) "$(PREFIX)/$(BINARY)"
	@echo "Installed $(BINARY) ($(VERSION)) to $(PREFIX)/$(BINARY)"

build-all:
	@mkdir -p dist
	@for target in $(PLATFORMS); do \
		os="$${target%/*}"; \
		arch="$${target#*/}"; \
		ext=""; \
		if [ "$$os" = "windows" ]; then ext=".exe"; fi; \
		out="dist/$(BINARY)-$${os}-$${arch}$${ext}"; \
		echo "Building $$out..."; \
		CGO_ENABLED=0 GOOS="$$os" GOARCH="$$arch" go build -ldflags="$(LDFLAGS)" -o "$$out" $(PKG) || exit 1; \
	done
	@if command -v shasum >/dev/null 2>&1; then \
		(cd dist && shasum -a 256 $(BINARY)-* > checksums.txt); \
	elif command -v sha256sum >/dev/null 2>&1; then \
		(cd dist && sha256sum $(BINARY)-* > checksums.txt); \
	fi
	@ls -lh dist/

vet:
	go vet ./...

test:
	go test -race -count=1 ./...

# What the SDK does when the network goes away, against local servers. About a
# minute, most of it waiting, so it is not part of `check`.
test-outage:
	MODALBOX_TEST_OUTAGE=1 go test -race -count=1 -v -run TestRunInputDuringAnOutage ./internal/batch

fmt-check:
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt needed on:"; echo "$$unformatted"; exit 1; \
	fi

check: fmt-check vet test
	bash -n image/init.sh image/docker-lazy.sh scripts/smoke-test.sh scripts/install.sh scripts/ci-check-os.sh

smoke: build
	./scripts/smoke-test.sh

bench: build
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o bin/modalbox-bench ./cmd/modalbox-bench
	./bin/modalbox-bench --modalbox-bin ./bin/modalbox

clean:
	rm -rf bin dist
