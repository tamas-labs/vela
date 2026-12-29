# Build, test and release helpers for vela.
# Run `make help` for the list of targets.

BINARY  := vela
PKG     := ./cmd/vela
# The developer CLI (engine and service without the API), for trying
# downloads on the NAS.
DEV_BINARY := vela-dev
DEV_PKG    := ./cmd/vela-dev
DIST    := dist

# Version from git: the nearest tag, or the commit hash if there is none,
# with a -dirty suffix for uncommitted changes. Falls back to "dev" outside git.
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

GO ?= go

# The race detector needs cgo, and with cgo anacrolix would link the C libutp
# and SQLite. These tags keep the test binary on the same pure Go code as the
# CGO_ENABLED=0 release build.
TEST_TAGS := nosqlite purego_utp

# golangci-lint v2, pinned in .golangci-lint-version (CI reads the same file).
# Install it as described in the README.
GOLANGCI_LINT_VERSION := $(shell cat .golangci-lint-version)
GOLANGCI_LINT ?= golangci-lint

# Fails if golangci-lint is missing; warns if its version differs from the pinned one.
check_golangci_lint = \
	command -v $(GOLANGCI_LINT) >/dev/null 2>&1 || { echo "golangci-lint not found: install v$(GOLANGCI_LINT_VERSION), see README"; exit 1; }; \
	have="$$($(GOLANGCI_LINT) version --short 2>/dev/null)"; \
	[ "$$have" = "$(GOLANGCI_LINT_VERSION)" ] || echo "warning: golangci-lint $$have is installed, $(GOLANGCI_LINT_VERSION) is pinned"

.DEFAULT_GOAL := build

.PHONY: help build build-arm64 test test-qbt lint fmt gen vuln tidy-check clean

help: ## list the targets
	@grep -E '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

build: ## build the local binary (./vela)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) $(PKG)

build-arm64: ## build the NAS binaries (dist/vela-linux-arm64, dist/vela-dev-linux-arm64)
	@mkdir -p $(DIST)
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w $(LDFLAGS)" -o $(DIST)/$(BINARY)-linux-arm64 $(PKG)
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w $(LDFLAGS)" -o $(DIST)/$(DEV_BINARY)-linux-arm64 $(DEV_PKG)

test: ## run the tests with the race detector (needs a C compiler)
	CGO_ENABLED=1 $(GO) test -race -tags "$(TEST_TAGS)" ./...

# Needs VELA_QBT_URL, VELA_QBT_USERNAME and VELA_QBT_PASSWORD, which
# scripts/qbt-test.sh sets; without them the tests are skipped. -count=1, as
# the test cache does not see the qBittorrent. The programs come after the
# engine, one by one: each run sets the preferences of the same qBittorrent.
test-qbt: ## run the tests against a real qBittorrent (scripts/qbt-test.sh make test-qbt)
	CGO_ENABLED=1 $(GO) test -race -count=1 -tags "$(TEST_TAGS) integration" ./internal/engine/qbittorrent/...
	CGO_ENABLED=1 $(GO) test -race -count=1 -tags "$(TEST_TAGS) integration" -p 1 -run '^TestLive' ./cmd/...

lint: ## check the code without changing it (golangci-lint)
	@$(check_golangci_lint)
	$(GOLANGCI_LINT) run ./...

fmt: ## fix the formatting (gofumpt, goimports)
	@$(check_golangci_lint)
	$(GOLANGCI_LINT) fmt ./...

# oapi-codegen is pinned in tools/go.mod; the go:generate line of
# internal/api/gen runs it from there. The generated code is committed, and
# CI fails if it differs from what this target writes.
gen: ## generate the API code from api/openapi.yaml (oapi-codegen)
	$(GO) generate ./...

# govulncheck is pinned in tools/go.mod, a module of its own, so that its
# dependencies do not move those of the daemon. -C .. scans this module.
vuln: ## look for known vulnerabilities the code reaches (govulncheck)
	$(GO) -C tools tool govulncheck -C .. ./...

tidy-check: ## fail if go.mod or go.sum (of the daemon or of tools/) is not tidy
	$(GO) mod tidy -diff
	$(GO) -C tools mod tidy -diff

clean: ## remove build output
	rm -rf $(DIST) $(BINARY) $(DEV_BINARY)
