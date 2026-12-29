# CLAUDE.md

Rules for Claude Code in this repository. They apply to every session and every issue; issues do not repeat them.

## Project

Vela is a lightweight torrent daemon (binary: `vela`) for a Synology DS218play NAS, replacing Download Station, which does not work under DSM 7.4.1. It is controlled over a REST API; the client is a React Native app in a separate repo. The torrent engine, chosen by `Engine` in the config, is a qBittorrent (`qbittorrent-nox` 5.x) running next to the daemon (the default: the tracker nCore accepts it) or [anacrolix/torrent](https://pkg.go.dev/github.com/anacrolix/torrent) inside it.

The plan is in `docs/` (Hungarian):

- `docs/NAS torrent kliens – fejlesztői terv.md`: goals, platform, architecture, stack, API sketch
- `docs/<n>. fázis – *.md`: one file per phase, broken down into issues
- `docs/issues/`: the text of the issues already opened on GitHub

Read the phase document of the issue you work on before starting.

## Target platform

DS218play: arm64 (Realtek RTD1296), **1 GB RAM**, DSM 7.4.1, native binary (no Docker). The daemon should stay under 150 MB RSS. So:

- write memory-conscious code: no large buffers, stream instead of reading whole files into memory
- no unbounded goroutines, channels or queues: every fan-out has a limit
- measure memory when a change can affect it (the idle RSS baseline is recorded in the phase 0 document)

## Architecture

```
cmd/vela            entry point: config, logging, signal handling, wiring
internal/api        HTTP handlers, middleware, DTOs (net/http, no framework)
internal/service    business logic: add, pause, resume, remove, limits
internal/watch      the watch folder: adds the .torrent files copied under the download root, through the service
internal/logfile    the log file of the daemon, rotated by size; imports nothing of ours
internal/schedule   a weekly time window (days and hh:mm), used by config and service
internal/engine     the Engine interface, with a qBittorrent client (WebAPI) and an anacrolix/torrent wrapper behind it; engines creates the one the config selects
internal/store      own state (SQLite via modernc.org/sqlite)
internal/config     defaults < YAML file < VELA_ env vars
api/openapi.yaml    the API contract
```

Dependencies point one way: `api` → `watch` → `service` → `engine` / `store`; `api` also calls `service` directly, and `schedule` imports nothing of ours. The service reaches the torrent client only through the `Engine` interface, so it and the API can be tested without a real torrent. Lower layers never import higher ones.

## Commands

```sh
make build        # local binary
make build-arm64  # dist/vela-linux-arm64 for the NAS
make test         # go test -race ./... with the release build tags (the race detector needs a C compiler)
make test-qbt     # the qBittorrent engine, vela and vela-dev against a real one: scripts/qbt-test.sh make test-qbt
make lint         # golangci-lint, check only
make fmt          # golangci-lint fmt, fixes formatting
make gen          # go generate: the API code in internal/api/gen from api/openapi.yaml (oapi-codegen, pinned in tools/go.mod)
make vuln         # govulncheck (pinned in tools/go.mod)
make tidy-check   # go mod tidy -diff, for both modules
```

`make lint` and `make fmt` need golangci-lint at the version pinned in `.golangci-lint-version` (see README). `make vuln` runs govulncheck, pinned in `tools/go.mod`, a module of its own so that it does not move the daemon's dependencies. `make tidy-check` fails if `go.mod` or `go.sum` of either module is not tidy. CI (`.github/workflows/ci.yml`) runs `make tidy-check`, `make gen` (failing if the generated code changes), `go vet`, golangci-lint, `make test`, `scripts/qbt-test.sh make test-qbt`, `make vuln`, shellcheck, the tests of `scripts/deploy.sh` (with `deploy/synology/update.sh`), `scripts/nas-check.sh`, `deploy/synology/install.sh`, `deploy/synology/install-qbt.sh`, `scripts/logs.sh` and `scripts/smoke.sh` (`bash scripts/deploy_test.sh`, `bash scripts/nas_check_test.sh`, `bash scripts/install_test.sh`, `bash scripts/install_qbt_test.sh`, `bash scripts/logs_test.sh`, `bash scripts/smoke_test.sh`) and `make build-arm64` on every PR and on `main`, and uploads both NAS binaries as artifacts. A vulnerability published since the last change also fails CI: fix it with a version bump in a PR of its own.

## Rules

- **No CGO.** The binary builds with `CGO_ENABLED=0`; pick pure-Go libraries. The only cgo use is the race detector in tests; run them with `make test`, whose build tags (`nosqlite purego_utp`) keep anacrolix on the same pure Go code as the release build.
- **New dependencies** only with a justification in the PR description (why it is needed, why this one, its license). The standard library comes first.
- **Every change comes with tests.** The engine is mocked through the `Engine` interface with the in-memory `internal/engine/fake` (its `Update` method moves a torrent through states); tests do not touch the network. Every `Engine` implementation runs the contract test `enginetest.Run`; a behaviour the service relies on belongs there.
- `context.Context` is the first parameter of any function that does I/O, blocks or can be cancelled.
- **Errors** are wrapped with `fmt.Errorf("...: %w", err)` when passed up; do not log and return the same error.
- **Logging** with `log/slog` only, structured key-value pairs; the logger is passed in, not taken from a global.
- **No global state.** No package-level mutable variables or `init()` side effects; dependencies are passed explicitly. The only exception is `main.version`, set by `-ldflags`.
- **Contracts change with the code:** `api/openapi.yaml` and `config.schema.json` are updated in the same PR as the code they describe. A new config field also needs a `VELA_` variable, an entry in `Config.LogValue`, a line in `config.example.yaml` and a row in the README table; the tests in `internal/config` fail until the schema, the env variable and the log line match the struct. Generated code is never edited by hand; change the source and regenerate.
- **Language:** code, comments, commit messages and PRs in English; the documents in `docs/` stay in Hungarian.

## Workflow

- One issue = one branch = one PR. Branch name: `<type>/<phase>-<issue>-<slug>`, e.g. `feat/0-6-app-skeleton`, `ci/0-4-github-actions`.
- Commits follow [Conventional Commits](https://www.conventionalcommits.org/): `feat:`, `fix:`, `docs:`, `build:`, `ci:`, `test:`, `refactor:`, `chore:`.
- The PR description says what changed and why, ticks off the issue's acceptance criteria, and contains `Closes #N`. It carries the issue's labels and milestone.
- **Merging:** Claude merges a PR when the owner asks for it (e.g. "mehet a merge"), and only if `make lint`, `make test` and CI are green. Use a rebase merge (`gh pr merge N --rebase --delete-branch`) to keep `main` linear, then update the local `main` and check that the linked issue closed.
- Changes that belong to no issue (e.g. this file) go in a small PR of their own, branch `<type>/<slug>`.
- Do not widen the scope of an issue. If something else needs doing, say so and propose a follow-up issue.

## Definition of done

- `make lint` and `make test` are green locally and in CI
- the issue's acceptance criteria are met and ticked off in the PR
- the affected docs are updated: README, `docs/` (phase document, `docs/issues/`), the OpenAPI spec and the config schema where relevant
