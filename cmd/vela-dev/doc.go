// Command vela-dev downloads torrents with the engine and the service in one
// process, without the REST API, to try the engine by hand (on the NAS, for
// example). It reads the same configuration as vela, prints a status line per
// torrent every second, and exits when every download is complete, or keeps
// seeding with -seed until it is interrupted.
//
//	vela-dev -dest Filmek/Teszt "magnet:?xt=urn:btih:..."
//	vela-dev -dest ISO a.torrent b.torrent c.torrent
//
// By default it keeps no state between runs. With -persist it uses the
// daemon's database instead, so vela restores the torrents at its next start
// (to try a restart by hand before the REST API exists).
package main
