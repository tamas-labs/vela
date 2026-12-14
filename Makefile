# Build, test and release helpers for vela.
# Run `make help` for the list of targets.

BINARY  := vela
PKG     := ./cmd/vela
DIST    := dist

# Version from git: the nearest tag, or the commit hash if there is none,
# with a -dirty suffix for uncommitted changes. Falls back to "dev" outside git.
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

GO ?= go

.DEFAULT_GOAL := build

.PHONY: help build build-arm64 test lint fmt clean

help: ## list the targets
	@grep -E '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

build: ## build the local binary (./vela)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) $(PKG)

build-arm64: ## build the NAS binary (dist/vela-linux-arm64)
	@mkdir -p $(DIST)
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w $(LDFLAGS)" -o $(DIST)/$(BINARY)-linux-arm64 $(PKG)

test: ## run the tests with the race detector (needs a C compiler)
	CGO_ENABLED=1 $(GO) test -race ./...

# Interim lint and fmt: go vet and gofmt. Issue #3 replaces them with golangci-lint.
lint: ## check the code without changing it
	$(GO) vet ./...
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

fmt: ## fix the formatting
	gofmt -w .

clean: ## remove build output
	rm -rf $(DIST) $(BINARY)
