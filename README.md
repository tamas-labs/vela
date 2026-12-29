# vela

A lightweight torrent daemon for a Synology DS218play NAS (arm64, 1 GB RAM), controlled over a REST API. The torrent engine is a [qBittorrent](https://www.qbittorrent.org) running next to the daemon, or [anacrolix/torrent](https://github.com/anacrolix/torrent) inside it, see [Torrent engine](#torrent-engine); a React Native client is built separately.

Status: in use on a DS218play, not released yet. The daemon is controlled over its [REST API](api/openapi.yaml), restores its torrents at startup, and has speed and seed limits, a download queue, a watch folder and a guard against a full disk. Of the plan, phases 0–3 (with 2b, the qBittorrent engine) and 5 are done; of phase 4, the installation on the NAS, only the trial of several days is left ([#122](https://github.com/tamas-labs/vela/issues/122)). The React Native client is phase 6. The plan is in [docs/](docs/), in Hungarian.

## Build

Requires Go (the version is pinned in `go.mod`), `make` and git. `make test` uses the race detector, which also needs a C compiler (e.g. `build-essential`). Run the tests through `make test`: with cgo on, anacrolix/torrent would link the C libutp and SQLite, so `make test` sets the build tags `nosqlite purego_utp` and the tests run the same pure Go code as the `CGO_ENABLED=0` release binary. A plain `go test -race ./...` fails `TestReleaseCode`. `make lint` and `make fmt` need golangci-lint, see [Lint and formatting](#lint-and-formatting).

```sh
make build         # ./vela for this machine
make build-arm64   # dist/vela-linux-arm64 and dist/vela-dev-linux-arm64, static binaries for the NAS
make test          # go test -race ./... with the release build tags
make test-qbt      # the qBittorrent engine against a real qBittorrent, see below
make lint          # check only
make fmt           # fix formatting
make gen           # generate the API code from api/openapi.yaml
make vuln          # govulncheck: known vulnerabilities the code reaches
make tidy-check    # fail if go.mod/go.sum (also tools/) is not tidy
make clean         # remove dist/ and ./vela
make help          # list the targets
```

The version comes from `git describe --tags --always --dirty`:

```sh
./vela --version   # e.g. vela a1a4e52-dirty
```

Binaries are built with `CGO_ENABLED=0`.

The REST API is described in [api/openapi.yaml](api/openapi.yaml) (OpenAPI 3.1). `make gen` generates its Go models, server interface and routing into `internal/api/gen` with [oapi-codegen](https://github.com/oapi-codegen/oapi-codegen); the generated code is committed and never edited by hand. To change the API, edit the spec, run `make gen` and commit both; CI fails if the generated code is not up to date. The tests of the endpoints check every response against the spec (kin-openapi, a test-only dependency).

`scripts/qbt-test.sh make test-qbt` runs the tests of the qBittorrent engine, the contract test of the engines among them, and one each of `vela` and `vela-dev`, against a real qBittorrent: the script downloads the pinned `qbittorrent-nox` ([scripts/qbt-version.sh](scripts/qbt-version.sh)) once to `dist/`, starts it on `127.0.0.1` with an empty temporary profile, and deletes that at the end. Without a command, the script keeps qBittorrent running until Ctrl+C. `make test` runs the same contract test on a qBittorrent in memory.

`make vuln` runs [govulncheck](https://go.dev/doc/security/vuln/), pinned in [tools/go.mod](tools/go.mod), like oapi-codegen. That is a module of its own, so the tools' dependencies do not change the daemon's. govulncheck needs network access for the vulnerability database. To update a tool: `go -C tools get -tool golang.org/x/vuln/cmd/govulncheck@latest && go -C tools mod tidy` (for oapi-codegen: `github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@latest`, then `make gen`).

CI ([.github/workflows/ci.yml](.github/workflows/ci.yml)) runs on every PR and on `main`: `make tidy-check`, `make gen` with a check that nothing changed, `go vet`, golangci-lint, `make test`, `make test-qbt` with the pinned qBittorrent, `make vuln`, shellcheck, the tests of `deploy.sh`, `nas-check.sh`, `install.sh`, `logs.sh` and `smoke.sh` and `make build-arm64`. It uploads `vela-linux-arm64` and `vela-dev-linux-arm64` as artifacts, kept for 14 days. `main` only takes rebase merges: its history is linear.

`scripts/deploy.sh` builds the NAS binaries, copies them to the NAS over SSH, and updates the service there (`NAS_HOST=nas.local NAS_USER=admin scripts/deploy.sh`). The switch is [update.sh](deploy/synology/update.sh), which runs on the NAS: it saves the database first, and goes back to the old version if the new one does not start. The steps on the NAS are in [deploy/synology/README.md](deploy/synology/README.md). The test of both, `bash scripts/deploy_test.sh`, runs without a NAS.

`scripts/nas-check.sh` runs on the NAS, where `deploy.sh` copies it, and checks the system, the `vela` user, the permissions and the ports (`sudo sh /volume1/apps/vela/deploy/nas-check.sh`). Its test, `bash scripts/nas_check_test.sh`, runs without a NAS, as a user other than root.

`deploy/synology/install.sh` runs on the NAS too: it installs vela as a systemd service, [pkg-vela.service](deploy/synology/pkg-vela.service), that starts at boot and after a crash (`sudo sh /volume1/apps/vela/deploy/install.sh`). Its test, `bash scripts/install_test.sh`, runs without a NAS.

`deploy/synology/install-qbt.sh` installs qBittorrent there as a service of its own, [pkg-vela-qbt.service](deploy/synology/pkg-vela-qbt.service), with a random password (`sudo sh /volume1/apps/vela/deploy/install-qbt.sh`); vela runs it as its [torrent engine](#torrent-engine). `deploy.sh` uploads the static binary of [userdocs/qbittorrent-nox-static](https://github.com/userdocs/qbittorrent-nox-static), pinned with its checksum in [scripts/qbt-version.sh](scripts/qbt-version.sh). Its test, `bash scripts/install_qbt_test.sh`, runs without a NAS.

`scripts/logs.sh` follows the log file of the daemon on the NAS over SSH (`NAS_HOST=nas.local NAS_USER=admin scripts/logs.sh`). Its test, `bash scripts/logs_test.sh`, runs without a NAS.

`scripts/smoke.sh` runs the whole API against a running daemon, from health to removing a test torrent with its files (`VELA_URL=http://nas.local:8090 VELA_API_KEY=... scripts/smoke.sh`; needs curl and jq). It adds a small legal torrent to `Teszt/Smoke`, and removes it even if a step fails. Its test, `bash scripts/smoke_test.sh`, runs without a daemon.

## Run

```sh
cp config.example.yaml config.yaml   # config.yaml is git-ignored
./vela --config config.yaml
```

The defaults are those of the NAS: `Engine: qbittorrent` needs a qBittorrent and its login. On a development machine `Engine: anacrolix` (or `VELA_ENGINE=anacrolix`) needs neither.

The daemon logs to stderr, or to [a file](#log-file), and stops on Ctrl+C (SIGINT) or SIGTERM with exit code 0; a second Ctrl+C ends it at once if the shutdown hangs. An invalid configuration stops it at startup with exit code 1 and a message naming every invalid field.

At startup the daemon first opens its own database, `vela.db` in `DataDir` (SQLite), and brings its schema up to date. If the database cannot be opened, a schema migration fails (it is rolled back), or the schema is newer than this version of vela knows, the daemon does not start. Then the torrent engine starts. With `Engine: qbittorrent` that is the connection to qBittorrent, see [Torrent engine](#torrent-engine). With `Engine: anacrolix` the torrent client listens on `PeerPort` (TCP for the peers, UDP for the DHT; uTP is off, as its pure Go implementation can stall a transfer) and opens its piece completion database, `.torrent.bolt.db` in `DataDir`. If the port is taken or the database cannot be opened (for example because another vela uses the same `DataDir`), the daemon does not start. The piece completion database is synced to disk on every save, so a power cut does not damage it. One damaged earlier (for example by a power cut under an earlier version, which did not sync) is checked at startup: the daemon logs a warning, renames it to `.torrent.bolt.db.damaged` and starts with an empty one. Every torrent is then hashed again, and only the missing pieces are downloaded. Port forwarding is not automatic: forward `PeerPort` on the router by hand, and never `ListenAddr`: the API is for the local network or a VPN. For the NAS, the steps are in [deploy/synology/README.md](deploy/synology/README.md#14-the-network).

Last, the daemon puts the saved torrents back, in their order, with the save directories, the time they were added and the pauses they had. A torrent with saved metainfo needs no peer for its metadata. A completed torrent seeds at once, without checking its data again; if its files are gone from the disk, it stops with the error "files are missing", and nothing is downloaded until it is resumed; with `AutoRedownloadMissing` on (see [Configuration](#configuration)) its missing files are downloaded again on their own. A saved torrent that cannot be restored (for example because its save directory is now a symbolic link) is reported with an error, and the others still start.

Then the REST API listens on `ListenAddr` (`api listening` in the log); if the address is taken, the daemon closes what it started and does not start. `GET /api/v1/health` answers without an API key, e.g. `curl http://nas.local:8090/api/v1/health`, with a 503 if the torrent client runs as a process of its own and is down; every other request needs it, see [API key](#api-key). The API is described in [api/openapi.yaml](api/openapi.yaml). Every response carries an `X-Request-ID` (the one the request sent, if it is at most 64 letters, digits, `-`, `_` or `.`), which is also in the log lines of the request. The access log has a line per request with the method, path, status, duration and size, never a header or the query: successes at debug level, so that an app polling every second does not fill the log, client errors at info and server errors at warn. A JSON request body may be at most 64 KiB, a multipart one 10 MiB; a larger one gets a 413.

On SIGTERM or Ctrl+C the daemon stops in order. The API stops taking connections, the watch folder stops adding torrents, and the service takes no new operations; the daemon waits up to 10 seconds in all for the running requests and operations, then closes the connections and cancels the operations still running. Then it closes the torrent client, which saves which pieces are complete, and last the database, writing its write-ahead log back into `vela.db`. The `stopped` log line gives how long the shutdown took. After a crash (for example `kill -9`) the daemon starts again where it was: the database is in WAL mode, and the torrent client writes the data of completed pieces to the disk and records them about every second, so at most the pieces of the last second or so are downloaded again.

### Torrent engine

`Engine` in the [configuration](#configuration) selects the torrent client. The torrents, their pauses, their order and the limits are in the database of vela, so they are there with either engine.

- **`qbittorrent`** (the default) drives a qBittorrent 5.x (`qbittorrent-nox`) over its local WebAPI, at `QBittorrent.URL`, with `QBittorrent.Username` and `QBittorrent.Password`. It is a process of its own: the tracker nCore accepts only the clients on its list, and this one is.
  - The daemon does not start if qBittorrent does not answer or refuses the login. If qBittorrent stops later, the daemon goes on: it connects again by itself, and until then `GET /api/v1/health` is a 503 and the torrents are listed as last known.
  - At every connect the daemon sets the preferences of qBittorrent that it needs, `PeerPort`, `MaxConnsPerTorrent` and `DHT` among them, and logs what it changed. It touches only the torrents that have its tag, `vela`.
  - qBittorrent goes on running, with its torrents, when vela stops.
- **`anacrolix`** is a torrent client inside the daemon. It needs no other program, but nCore does not accept it.

`engine` of `GET /api/v1/stats` has the name and the version of the client. nCore accepts stable versions of qBittorrent only, from 5.2.2 on: for an older one, a beta or a release candidate the daemon logs a warning at startup, and `/stats` has it too.

To switch, change `Engine` and restart the daemon. The data on the disk stays: the new engine checks it, and downloads only what is missing. After a switch to `anacrolix`, stop qBittorrent: it would go on holding `PeerPort`, so that vela does not start, and running the same torrents on the same files.

### Log file

With `LogFile` set, the daemon logs to that file instead of stderr. Before the file would grow over 10 MB, it is renamed to `vela.log.1`, compressed in the background to `vela.log.1.gz`, and a new file is started; the last 5 are kept, so the log stays under 60 MB. The files have mode `0640`: the group of the directory can read them.

Some things still go to stderr: an invalid configuration, a crash of the Go runtime, and the log lines that cannot be written to the file, for example because the disk is full; the daemon goes on. An error that ends the daemon is in both. The commands (`vela apikey`, `vela watch`) and `vela-dev` never write to the file.

### API key

Every request except `GET /api/v1/health` sends the API key in the `X-API-Key` header, e.g. `curl -H "X-API-Key: $(./vela apikey show)" http://nas.local:8090/api/v1/version`. A missing or wrong key gets a 401 with the error code `unauthorized`. Without the key an unknown route or method is a 401 too, not a 404 or 405, so that the routes cannot be probed.

The key is the `APIKey` field of the configuration (`VELA_API_KEY`), if set: at least 16 visible ASCII characters. If it is not set, the daemon generates one at its first start (32 random bytes, base64url, 43 characters), keeps it in its database and logs only that it made one. The key never goes in a log line.

```sh
./vela apikey show     # prints the key, and nothing else on stdout
./vela apikey rotate   # replaces it with a new one and prints that
```

Both take `-config` like the daemon and open only its database, not the torrent client, so they work while the daemon runs. Run them as the user the daemon runs as (on the NAS `sudo -u vela ./vela apikey show`), so that the files of the database keep their owner. `show` before the first start makes the key the daemon then uses. `rotate` refuses a key set in the configuration: change it there. The daemon reads the key once, at startup: after a `rotate`, restart it; until then it accepts the old key and not the new one.

### Watch folder

With `WatchFolder.Enabled` (or `watchFolder.enabled` through `PATCH /api/v1/settings`, at run time) a `.torrent` file copied anywhere under `DownloadDir`, e.g. over SMB from a computer, is added without the app, and the torrent is saved in the folder of the file: `Filmek/film.torrent` downloads into `Filmek`, a multi-file torrent in its own folder there.

- The daemon watches every folder under `DownloadDir` with inotify, and a new folder at once. It leaves out hidden folders (a leading dot), the system folders of DSM (`@eaDir`, `#recycle`) and the content of the torrents it has, so a `.torrent` file inside a download starts nothing.
- A file is processed once its size has stayed the same for 5 seconds, so a file still being copied is not. It is processed once: the daemon keeps its size and modification time in its database, and processes it again only if either changes. So the file of a torrent removed from vela does not add it again, after a restart either.
- A file that arrives while the torrent client cannot be reached waits, and is added within about half a minute once it can be again.
- A torrent is added once, by its info hash: the same torrent under another name (`film (1).torrent`) is reported as already in the list.
- Turning the watch folder on, and every start, looks through the whole of `DownloadDir`, for the files copied while it was off. `WatchFolder.RescanIntervalHours` does so every few hours too; `vela watch rescan`, or `POST /api/v1/watch/rescan`, does so at once, e.g. from cron or the Task Scheduler of DSM:

  ```sh
  ./vela watch rescan    # on the NAS: sudo -u vela ./vela watch rescan -config config.yaml
  ```

  It calls the running daemon at `ListenAddr` with the API key that `vela apikey show` prints, and fails with a clear message if the daemon is not running or the watch folder is off.
- `GET /api/v1/watch/events` lists the last 100 files processed since the start, the newest first, with the result: `added`, `alreadyExists`, `invalid` (not a `.torrent` file, or larger than 10 MiB) or `skipped` (in the content of a torrent). Each result is in the log too (`component=watch`).
- With `WatchFolder.ProcessedAction: rename` a processed file is renamed to `.torrent.added`, or `.torrent.failed` if it is invalid; the default, `keep`, leaves it as it is.
- Each watched folder takes an inotify watch. If the system's limit (`/proc/sys/fs/inotify/max_user_watches`, 8192 on older kernels) is reached, the log warns once with the limit and how to raise it, and the rescans still find the files of the folders past it. To raise it on DSM, add a triggered task at boot-up in the Task Scheduler, as root: `sysctl fs.inotify.max_user_watches=65536`. With 5000 folders the watching takes about 5 MiB of memory.

### Trying downloads without the API

`vela-dev` runs the torrent engine and the service in one process, without the REST API. It reads the same configuration as `vela` (`-config` and the `VELA_` variables), so it cannot run next to a `vela` that uses the same `DataDir`, `PeerPort` or qBittorrent.

```sh
go run ./cmd/vela-dev -dest Filmek/Teszt "magnet:?xt=urn:btih:..."
./vela-dev-linux-arm64 -config config.yaml -dest ISO a.torrent b.torrent c.torrent   # on the NAS
```

- The arguments are magnet links or `.torrent` files. `-dest` is the save directory relative to `DownloadDir`; missing directories are created.
- `-engine qbittorrent` or `-engine anacrolix` selects the [torrent engine](#torrent-engine) in place of `Engine` of the configuration.
- In qBittorrent its torrents have the tag `vela-dev`, and at the end it takes them out again; their files stay. After a crash they stay there, stopped by the next run of `vela-dev`. With `-persist` they get the tag `vela` and stay, for the daemon. The memory it prints is its own, not that of qBittorrent.
- Over `MaxActiveDownloads`, the extra torrents are queued.
- It keeps no state between runs: its database is a temporary file, so it neither reads nor changes the daemon's `vela.db`.
- With `-persist` it uses the daemon's `vela.db` in `DataDir` instead. The torrents it adds stay there, and `vela` restores them at its next start; the torrents saved there before are restored in `vela-dev` too. This is for trying a restart by hand. `vela` must not be running. Adding a torrent that is saved already fails. To remove the torrents, start `vela` and use `DELETE /api/v1/torrents/{id}`.
- Every second it prints a line per torrent, with the process's resident memory, e.g.

  ```
  [1m05s rss 41.2 MiB] debian.iso  downloading  45.2% of 754.0 MiB  down 11.3 MiB/s  up 0 B/s  peers 23
  ```

- When every download is complete, it prints the elapsed time and the peak RSS (`VmHWM`), then exits with code 0. With `-seed` it keeps seeding until Ctrl+C.
- A torrent that stops with an error ends it with exit code 1, and so does Ctrl+C before the downloads complete.

## Configuration

Every field is optional, but `Engine: qbittorrent`, the default, needs `QBittorrent.Username` and `QBittorrent.Password`. Order of precedence: built-in defaults < the YAML file given with `--config` < `VELA_` environment variables. An environment variable that is set but empty is ignored. Unknown keys in the file are an error.

| Field | Environment variable | Default | Meaning |
| --- | --- | --- | --- |
| `ListenAddr` | `VELA_LISTEN_ADDR` | `:8090` | host:port of the REST API |
| `APIKey` | `VELA_API_KEY` | empty | key of the API, at least 16 visible ASCII characters; empty: generated at the first start and kept in the database, see [API key](#api-key); the startup log says only `set` or `unset` |
| `DataDir` | `VELA_DATA_DIR` | `/volume1/apps/vela/data` | the daemon's own state |
| `DownloadDir` | `VELA_DOWNLOAD_DIR` | `/volume1/downloads` | root directory of the downloads |
| `LogLevel` | `VELA_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `LogFormat` | `VELA_LOG_FORMAT` | `text` | `text` or `json` |
| `LogFile` | `VELA_LOG_FILE` | empty | file the daemon logs to, see [Log file](#log-file); its directory must exist; empty: stderr |
| `Engine` | `VELA_ENGINE` | `qbittorrent` | the [torrent engine](#torrent-engine): `qbittorrent` or `anacrolix` |
| `QBittorrent.URL` | `VELA_QBITTORRENT_URL` | `http://127.0.0.1:8081` | address of the WebUI of qBittorrent; only `http` and a loopback host, as the password goes over it unencrypted |
| `QBittorrent.Username` | `VELA_QBITTORRENT_USERNAME` | empty | user name of the WebUI; `Engine: qbittorrent` needs it |
| `QBittorrent.Password` | `VELA_QBITTORRENT_PASSWORD` | empty | password of the WebUI; `Engine: qbittorrent` needs it; the startup log says only `set` or `unset` |
| `PeerPort` | `VELA_PEER_PORT` | `51413` | TCP and UDP port of the BitTorrent protocol; forward it on the router |
| `MaxConnsPerTorrent` | `VELA_MAX_CONNS_PER_TORRENT` | `25` | most peer connections per torrent; each costs memory |
| `DHT` | `VELA_DHT` | `true` | find peers through the DHT as well as trackers (`true` or `false`) |
| `MaxActiveDownloads` | `VELA_MAX_ACTIVE_DOWNLOADS` | `3` | how many torrents download at once, 1 to 20; the rest wait in a queue, seeding does not count; a limit changed at run time through `PATCH /api/v1/settings` is saved and overrides it |
| `DownloadRateLimit` | `VELA_DOWNLOAD_RATE_LIMIT` | `0` | download rate of all torrents together, in bytes per second, e.g. `1048576` for 1 MiB/s; `0` is no limit; a limit changed at run time through `PATCH /api/v1/settings` is saved and overrides it |
| `UploadRateLimit` | `VELA_UPLOAD_RATE_LIMIT` | `0` | upload rate of all torrents together, in bytes per second; `0` is no limit; changed at run time like `DownloadRateLimit` |
| `AltSpeed.Enabled` | `VELA_ALT_SPEED_ENABLED` | `false` | turns the alternative rate limits on: on the days `AltSpeed.Days`, from `AltSpeed.From` up to `AltSpeed.To`, they apply in place of `DownloadRateLimit` and `UploadRateLimit`; changed at run time like `DownloadRateLimit` |
| `AltSpeed.DownloadRateLimit` | `VELA_ALT_SPEED_DOWNLOAD_RATE_LIMIT` | `0` | download rate of all torrents together while the alternative limits apply, in bytes per second; `0` is no limit |
| `AltSpeed.UploadRateLimit` | `VELA_ALT_SPEED_UPLOAD_RATE_LIMIT` | `0` | upload rate of all torrents together while the alternative limits apply, in bytes per second; `0` is no limit |
| `AltSpeed.Days` | `VELA_ALT_SPEED_DAYS` | `[mon, tue, wed, thu, fri]` | days of the week the alternative limits apply on, at least one; in the variable separated by commas, e.g. `sat,sun` |
| `AltSpeed.From` | `VELA_ALT_SPEED_FROM` | `08:00` | time of day they apply from, `hh:mm` on a 24-hour clock |
| `AltSpeed.To` | `VELA_ALT_SPEED_TO` | `23:00` | time of day they apply up to; a window past midnight (`From` after `To`) belongs to the day it starts on, `From` equal to `To` is the whole day |
| `TimeZone` | `VELA_TIME_ZONE` | `Europe/Budapest` | time zone of the clock of `AltSpeed`; the binary carries the zone database, so it does not depend on the system's |
| `SeedRatioLimit` | `VELA_SEED_RATIO_LIMIT` | `0` | pauses a seeding torrent once it has uploaded this many times its size, e.g. `2`; `0` is no limit, otherwise at least `0.1`; a torrent resumed by hand after a seed limit paused it seeds without a limit from then on; changed at run time like `DownloadRateLimit` |
| `SeedTimeLimitMinutes` | `VELA_SEED_TIME_LIMIT_MINUTES` | `0` | pauses a seeding torrent this many minutes after its download completed, e.g. `10080` for a week; `0` is no limit; changed at run time like `DownloadRateLimit` |
| `WatchFolder.Enabled` | `VELA_WATCH_FOLDER_ENABLED` | `false` | turns the watch folder on: a `.torrent` file copied anywhere under `DownloadDir`, e.g. over SMB, is added and saved in the folder of the file, see [Watch folder](#watch-folder); changed at run time like `DownloadRateLimit` |
| `WatchFolder.RescanIntervalHours` | `VELA_WATCH_FOLDER_RESCAN_INTERVAL_HOURS` | `0` | how often, in hours, the whole download root is looked through for the files the watching missed, `0` to `168`; `0` is never; it is always looked through when the watch folder starts |
| `WatchFolder.ProcessedAction` | `VELA_WATCH_FOLDER_PROCESSED_ACTION` | `keep` | what happens to a processed file: `keep` leaves it, `rename` renames it to `.torrent.added`, or `.torrent.failed` if it is not valid |
| `AutoRedownloadMissing` | `VELA_AUTO_REDOWNLOAD_MISSING` | `false` | downloads the missing files of a completed torrent again on its own: the selected files of the completed torrents are checked at startup, every hour and when it is turned on, whether each is there with its full size, without reading them. If the download root is missing or cannot be read, or files are missing from more than half of at least 3 torrents, nothing is downloaded again and a warning is logged: the volume is probably not mounted. Changed at run time like `DownloadRateLimit` |
| `MinFreeSpaceBytes` | `VELA_MIN_FREE_SPACE_BYTES` | `5368709120` (5 GiB) | the free space guard; `0` is off. The free space of the volume of `DownloadDir` is read every 30 seconds: below this, the downloads are paused with the reason `lowDiskSpace`, also after a restart, and the queue starts none; seeding goes on. Once the free space is more than 1 GiB over this, the paused downloads go on through the queue; one paused by the user stays paused. `lowDiskSpaceActive` of `/api/v1/stats` tells whether it is on. Works only on Linux. Changed at run time like `DownloadRateLimit` |

`DataDir` is created at startup if missing. `DownloadDir` must already exist: on the NAS it is a shared folder, and creating it would hide a missing or unmounted volume by filling the system disk. The daemon does not start unless both are writable. Every download is saved in a directory inside `DownloadDir`; paths leading outside it, through `..` or a symbolic link, are refused. The defaults are the NAS paths; on a development machine point them elsewhere, e.g. `mkdir -p /tmp/vela && VELA_ENGINE=anacrolix VELA_DATA_DIR=./data VELA_DOWNLOAD_DIR=/tmp/vela ./vela`.

The fields are described by the JSON Schema [config.schema.json](config.schema.json). [config.example.yaml](config.example.yaml) refers to it on its first line, so editors with the YAML language server (e.g. VS Code with the Red Hat YAML extension) complete and check the file. The example for the NAS, [deploy/synology/config.example.yaml](deploy/synology/config.example.yaml), is the same but logs to a file, as JSON, and has the user name of qBittorrent; a test keeps the two together. A config file outside the repository can use the published schema:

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
