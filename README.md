# vela

A lightweight torrent daemon for a Synology DS218play NAS (arm64, 1 GB RAM), controlled over a REST API. The torrent engine is [anacrolix/torrent](https://github.com/anacrolix/torrent); a React Native client is built separately.

Status: early development (phase 0, project foundations). The plan is in [docs/](docs/).

## Build

Requires Go (the version is pinned in `go.mod`).

```sh
go build ./...
go run ./cmd/vela --version   # prints: vela dev
go test ./...
```

Cross-compiling for the NAS and the `make` targets arrive in the next issue.

## License

[MIT](LICENSE)
