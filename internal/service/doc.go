// Package service holds the business logic (add, pause, resume, remove,
// limits) and reaches the torrent client only through engine.Engine.
//
// Every torrent is saved under the download root (Config.DownloadDir). The
// service takes save directories relative to the root, checks them through an
// os.Root so that neither ".." nor a symbolic link leads outside it, creates
// the missing ones, and keeps the relative form, so the root can move later.
//
// The download queue lets at most MaxActiveDownloads torrents download at
// once; seeding does not count. The rest wait paused in the engine, reported
// as engine.StateQueued, and start first in first out when a slot frees up.
//
// Every change is saved in the store at once. New restores the saved
// torrents in their order, from the saved metainfo where there is one: paused
// ones stay paused, completed ones seed, and the rest go through the queue.
//
// Close shuts the service down before the engine and the store close: it
// refuses new operations with ErrShuttingDown and waits for the running ones
// until its context is done, then cancels them.
package service
