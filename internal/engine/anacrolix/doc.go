// Package anacrolix runs the github.com/anacrolix/torrent client behind the
// engine.Engine interface. Only this package may import anacrolix.
//
// New starts the client from the daemon configuration and Close stops it. The
// piece completion database (bolt, in DataDir) is opened explicitly, and the
// daemon does not start without it. The torrent operations follow in the
// issues after 1.2.
package anacrolix
