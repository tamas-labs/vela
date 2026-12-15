// Package fake is an in-memory engine.Engine for the tests of the service and
// the API. It downloads nothing: torrents stay in the state Add and the
// Pause/Resume calls leave them in, unless a test changes them with Update.
// It touches the disk only to check the files of a torrent added with
// AddRequest.Completed, as the real engine does.
package fake
