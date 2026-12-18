// Package qbittorrent is the engine.Engine on top of a qBittorrent 5.x
// (qbittorrent-nox) that runs as a process of its own, driven over its local
// WebUI API with the client of package qbt.
//
// vela's database holds what the user wants: which torrents, where, paused
// or not, in what order. qBittorrent only carries it out: the pieces and the
// transfers. Its own queue is off; vela queues the downloads.
//
// At startup the engine enforces the qBittorrent preferences vela needs (see
// preferences.go), so a value changed by hand in the WebUI does not stay,
// and turns off qBittorrent's alternative speed limits (see altspeed.go):
// the limits by the time of day are vela's.
package qbittorrent
