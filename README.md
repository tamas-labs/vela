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

## Run

```sh
cp config.example.yaml config.yaml   # config.yaml is git-ignored
./vela --config config.yaml
```

The daemon logs to stderr and stops on Ctrl+C (SIGINT) or SIGTERM with exit code 0. An invalid configuration stops it at startup with exit code 1 and a message naming every invalid field.

## Configuration

Every field is optional. Order of precedence: built-in defaults < the YAML file given with `--config` < `VELA_` environment variables. An environment variable that is set but empty is ignored. Unknown keys in the file are an error.

| Field | Environment variable | Default | Meaning |
| --- | --- | --- | --- |
| `ListenAddr` | `VELA_LISTEN_ADDR` | `:8090` | host:port of the REST API |
| `DataDir` | `VELA_DATA_DIR` | `/volume1/apps/vela/data` | the daemon's own state |
| `DownloadDir` | `VELA_DOWNLOAD_DIR` | `/volume1/downloads` | root directory of the downloads |
| `LogLevel` | `VELA_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `LogFormat` | `VELA_LOG_FORMAT` | `text` | `text` or `json` |

`DataDir` and `DownloadDir` are created at startup if missing and must be writable. The defaults are the NAS paths; on a development machine point them elsewhere, e.g. `VELA_DATA_DIR=./data VELA_DOWNLOAD_DIR=/tmp/vela ./vela`.

The fields are described by the JSON Schema [config.schema.json](config.schema.json). [config.example.yaml](config.example.yaml) refers to it on its first line, so editors with the YAML language server (e.g. VS Code with the Red Hat YAML extension) complete and check the file. A config file outside the repository can use the published schema:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/tamas-labs/vela/main/config.schema.json
```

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
