// Package anacrolix implements engine.Engine with the
// github.com/anacrolix/torrent client. Only this package may import
// anacrolix.
//
// New starts the client from the daemon configuration and Close stops it.
// The piece completion database (bolt, in DataDir) is opened explicitly, and
// the daemon does not start without it. It is our own (pieceCompletion), as
// the anacrolix one does not sync to disk; one that cannot be read is set
// aside at startup, and the torrents are hashed again. All torrents share one file storage;
// each torrent's files go under its own save path. A paused torrent has no
// peer connections. Remove deletes files only through an os.Root on the save
// path, so nothing outside it can be touched. A torrent added with
// AddRequest.Completed has its files checked first; if one is missing, the
// torrent stops instead of downloading it again.
package anacrolix
