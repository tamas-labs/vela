# vela

A lightweight torrent daemon for a Synology DS218play NAS (arm64, 1 GB RAM), controlled over a REST API. The torrent engine is [anacrolix/torrent](https://github.com/anacrolix/torrent); a React Native client is built separately.

Status: early development (phase 0, project foundations). The plan is in [docs/](docs/).

## Build

Requires Go (the version is pinned in `go.mod`), `make` and git. `make test` uses the race detector, which also needs a C compiler (e.g. `build-essential`).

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

## License

[MIT](LICENSE)
