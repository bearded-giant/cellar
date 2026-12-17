BINARY  := cellar
PREFIX  ?= $(HOME)/.local/bin

# Tagged version: the git tag if HEAD is one (e.g. v0.1.0), else <tag>-<n>-g<sha>,
# else the short sha. Create releases with: git tag vX.Y.Z
VERSION     := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT      := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DEV_VERSION := dev-$(COMMIT)

LDFLAGS     := -ldflags "-X main.version=$(VERSION)"
DEV_LDFLAGS := -ldflags "-X main.version=$(DEV_VERSION)"

.PHONY: build install install-dev uninstall version test test-pg test-mysql race vet tidy clean run help

## build: build cellar (tagged version) to ./cellar
build:
	go build $(LDFLAGS) -o $(BINARY) ./cmd/cellar

## install: build + install cellar with the TAGGED version (git tag vX.Y.Z first)
install: build
	@mkdir -p $(PREFIX)
	@rm -f $(PREFIX)/$(BINARY)
	install -m 0755 $(BINARY) $(PREFIX)/$(BINARY)
	@echo "installed $(BINARY) -> $(PREFIX)/$(BINARY)  (version=$(VERSION))"

## install-dev: build + install cellar with a DEV version marker (dev-<sha>)
install-dev:
	go build $(DEV_LDFLAGS) -o $(BINARY) ./cmd/cellar
	@mkdir -p $(PREFIX)
	@rm -f $(PREFIX)/$(BINARY)
	install -m 0755 $(BINARY) $(PREFIX)/$(BINARY)
	@echo "installed $(BINARY) -> $(PREFIX)/$(BINARY)  (version=$(DEV_VERSION))"

## uninstall: remove the installed cellar binary
uninstall:
	rm -f $(PREFIX)/$(BINARY)

## version: print the version strings install / install-dev would embed
version:
	@echo "tagged (make install):     $(VERSION)"
	@echo "dev    (make install-dev): $(DEV_VERSION)"

## test: run tests
test:
	go test ./...

## test-pg: run the Postgres integration tests against a throwaway Docker server
test-pg:
	./scripts/test-postgres.sh

## test-mysql: run the MySQL integration tests against a throwaway Docker server
test-mysql:
	./scripts/test-mysql.sh

## race: run tests with the race detector
race:
	go test -race ./...

## vet: run go vet
vet:
	go vet ./...

## tidy: go mod tidy
tidy:
	go mod tidy

## clean: remove built binaries
clean:
	rm -f $(BINARY)

## run: build + run cellar
run: build
	./$(BINARY)

## help: list targets
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed -E 's/^## //'
