// Package qbittorrent is the engine.Engine on top of a qBittorrent 5.x
// (qbittorrent-nox) that runs as a process of its own, driven over its local
// WebUI API with the client of package qbt.
//
// vela's database holds what the user wants: which torrents, where, paused
// or not, in what order. qBittorrent only carries it out: the pieces and the
// transfers. Its own queue is off; vela queues the downloads.
//
// The engine knows only the torrents it added itself, each with a tag. The
// state qBittorrent reports is up to seconds late, so for a while after a
// command the engine trusts what it was asked for more than the report (see
// status.go).
//
// The state of the torrents is a snapshot in memory, kept up to date every
// second with the changes qBittorrent reports; Get and List read only that
// (see sync.go). When qBittorrent is down, the snapshot stays, the engine is
// not Available, and it connects again on its own. For a torrent whose tracker
// refuses it, the message of the tracker is asked for (see trackers.go).
//
// At startup, and each time it connects again, the engine enforces the
// qBittorrent preferences vela needs (see preferences.go), so a value changed
// by hand in the WebUI does not stay, and turns off qBittorrent's alternative
// speed limits (see altspeed.go): the limits by the time of day are vela's.
//
// The contract test of the engines runs on a qBittorrent in memory with every
// go test, and on a real one with the build tag integration:
// scripts/qbt-test.sh make test-qbt.
package qbittorrent
