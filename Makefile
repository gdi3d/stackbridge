GO ?= go
GOOS ?= linux
GOARCH ?= $(shell $(GO) env GOARCH)
PREFIX ?= $(HOME)/.local
BIN := bin/stackbridge

.PHONY: build build-mac test test-integration lint install

build:
	mkdir -p bin
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) $(GO) build -mod=vendor -trimpath $(if $(VERSION),-ldflags '-X main.version=$(VERSION)') -o $(BIN) ./cmd/stackbridge

build-mac:
	$(MAKE) GOOS=darwin GOARCH=arm64 BIN=bin/stackbridge-macos-arm64 build

test:
	$(GO) test -mod=vendor ./...

test-integration:
	$(GO) test -mod=vendor -v -tags=integration ./...

lint:
	$(GO) vet -mod=vendor ./...
	staticcheck ./...
	govulncheck ./...

install: build
	install -d "$(DESTDIR)$(PREFIX)/bin"
	install -m 0755 $(BIN) "$(DESTDIR)$(PREFIX)/bin/stackbridge"
