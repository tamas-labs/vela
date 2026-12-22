package watch

import "errors"

// errUnsupported means the system has no inotify: the watch folder finds
// new files only by its rescans.
var errUnsupported = errors.New("inotify is not available on this system")

// notifier watches directories for the changes the watch folder acts on.
// Its methods are called from one goroutine, the loop of the Watcher.
type notifier interface {
	// add watches the directory at path, an absolute path, and returns its
	// watch descriptor. Watching a directory again returns the same one. A
	// full watch table is an error matching syscall.ENOSPC.
	add(path string) (int, error)
	// remove stops watching a directory; a watch already gone is not an
	// error.
	remove(wd int)
	// events returns the channel of the changes, closed after close or if
	// reading fails; err tells which.
	events() <-chan notifyEvent
	// err returns why the channel of events was closed: nil after close.
	err() error
	// close stops every watch and waits for the reading to stop.
	close() error
}

// eventKind is what changed in a watched directory.
type eventKind int

const (
	// fileWritten: a file was written and closed, or moved in.
	fileWritten eventKind = iota + 1
	// dirCreated: a directory was created or moved in.
	dirCreated
	// dirMovedAway: a directory was moved out; its watches still follow it.
	dirMovedAway
	// watchGone: the watch of the directory wd is gone, e.g. the directory
	// was deleted.
	watchGone
	// overflow: changes were lost; only a full rescan finds them.
	overflow
)

// notifyEvent is a change in the directory of the watch wd: name is the
// entry in it, empty for watchGone and overflow.
type notifyEvent struct {
	wd   int
	kind eventKind
	name string
}
