# vela

A lightweight torrent daemon for a Synology DS218play NAS (arm64, 1 GB RAM), controlled over a REST API. The torrent engine is [anacrolix/torrent](https://github.com/anacrolix/torrent); a React Native client is built separately.

Status: early development (phase 0, project foundations). The plan is in [docs/](docs/).

## Build

Requires Go (the version is pinned in `go.mod`), `make` and git. `make test` uses the race detector, which also needs a C compiler (e.g. `build-essential`). `make lint` and `make fmt` need golangci-lint, see [Lint and formatting](#lint-and-formatting).

```sh
make build         # ./vela for this machine
make build-arm64   # dist/vela-linux-arm64, static binary for the NAS
make test          # go test -race ./...
make lint          # check only
make fmt           # fix formatting
make clean         # remove dist/ and ./vela
make help          # list the targets
```

The version comes from `git describe --tags --always --dirty`:

```sh
./vela --version   # e.g. vela a1a4e52-dirty
```

Binaries are built with `CGO_ENABLED=0`.

## Lint and formatting

[golangci-lint](https://golangci-lint.run) v2, pinned to **v2.16.0** in [.golangci-lint-version](.golangci-lint-version), which both `make` and CI read; `make lint` warns on a different version. The configuration is [.golangci.yml](.golangci.yml): linters `errcheck`, `govet`, `ineffassign`, `misspell`, `staticcheck`, `unused`; formatters `gofumpt` and `goimports` (own packages grouped last).

Install the prebuilt binary into `$(go env GOPATH)/bin`, which should be on your `PATH`:

```sh
curl -sSfL https://golangci-lint.run/install.sh | sh -s -- -b "$(go env GOPATH)/bin" v2.16.0
golangci-lint version   # golangci-lint has version 2.16.0 ...
```

Or download the archive for your platform from the [v2.16.0 release](https://github.com/golangci/golangci-lint/releases/tag/v2.16.0) and check it against `golangci-lint-2.16.0-checksums.txt`. Building it with `go install` is not recommended upstream.

```sh
make lint   # golangci-lint run: check only, changes nothing
make fmt    # golangci-lint fmt: rewrites files with gofumpt and goimports
```

## License

[MIT](LICENSE)
