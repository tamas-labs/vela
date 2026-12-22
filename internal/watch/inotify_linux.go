//go:build linux

package watch

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// watchMask are the changes a directory is watched for. IN_ONLYDIR and
// IN_DONT_FOLLOW keep a watch off files and symbolic links.
const watchMask = unix.IN_CLOSE_WRITE | unix.IN_MOVED_TO | unix.IN_CREATE | unix.IN_MOVED_FROM |
	unix.IN_ONLYDIR | unix.IN_DONT_FOLLOW | unix.IN_EXCL_UNLINK

// readBufferSize is the buffer of one read of the events: more than a
// hundred events of names of 255 bytes, so one read takes many at once.
const readBufferSize = 64 * 1024

// eventBuffer is how many events wait for the loop before the reading
// waits; the kernel keeps the rest, and reports an overflow if it has to
// drop any.
const eventBuffer = 256

// maxWatchesFile holds the limit of the inotify watches of a user.
const maxWatchesFile = "/proc/sys/fs/inotify/max_user_watches"

// inotify is the notifier of Linux. The file is non-blocking, so the
// runtime's poller waits for it, and closing it ends a read.
type inotify struct {
	fd   int
	file *os.File
	ch   chan notifyEvent
	stop chan struct{} // closed by close
	done chan struct{} // closed when the reading has stopped

	closeOnce sync.Once
	readErr   error // set before ch is closed
}

// newInotify starts an inotify instance and its reading.
func newInotify() (notifier, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("start inotify: %w", err)
	}
	n := &inotify{
		fd:   fd,
		file: os.NewFile(uintptr(fd), "inotify"),
		ch:   make(chan notifyEvent, eventBuffer),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	go n.read()
	return n, nil
}

func (n *inotify) add(path string) (int, error) {
	wd, err := unix.InotifyAddWatch(n.fd, path, watchMask)
	if err != nil {
		return 0, fmt.Errorf("watch %s: %w", path, err)
	}
	return wd, nil
}

func (n *inotify) remove(wd int) {
	// EINVAL: the watch is gone already.
	_, _ = unix.InotifyRmWatch(n.fd, uint32(wd)) //nolint:gosec // a watch descriptor is never negative
}

func (n *inotify) events() <-chan notifyEvent { return n.ch }

func (n *inotify) err() error {
	select {
	case <-n.done:
		return n.readErr
	default:
		return nil
	}
}

func (n *inotify) close() error {
	var err error
	n.closeOnce.Do(func() {
		close(n.stop)
		err = n.file.Close()
		<-n.done
	})
	if err != nil {
		return fmt.Errorf("close inotify: %w", err)
	}
	return nil
}

// read reads the events until close, and sends each the watch folder acts
// on.
func (n *inotify) read() {
	defer close(n.done)
	defer close(n.ch)
	buf := make([]byte, readBufferSize)
	for {
		k, err := n.file.Read(buf)
		if err != nil {
			select {
			case <-n.stop:
			default:
				n.readErr = fmt.Errorf("read inotify events: %w", err)
			}
			return
		}
		for _, ev := range parseEvents(buf[:k]) {
			select {
			case n.ch <- ev:
			case <-n.stop:
				return
			}
		}
	}
}

// parseEvents turns the raw events of one read into the events the watch
// folder acts on.
func parseEvents(buf []byte) []notifyEvent {
	var evs []notifyEvent
	for len(buf) >= unix.SizeofInotifyEvent {
		wd := int(int32(binary.NativeEndian.Uint32(buf[0:4]))) //nolint:gosec // the kernel's int32
		mask := binary.NativeEndian.Uint32(buf[4:8])
		nameLen := int(binary.NativeEndian.Uint32(buf[12:16]))
		end := unix.SizeofInotifyEvent + nameLen
		if end > len(buf) {
			break
		}
		name := strings.TrimRight(string(buf[unix.SizeofInotifyEvent:end]), "\x00")
		buf = buf[end:]
		if kind := eventKindOf(mask); kind != 0 {
			evs = append(evs, notifyEvent{wd: wd, kind: kind, name: name})
		}
	}
	return evs
}

// eventKindOf returns the kind of an event by its mask, 0 for one the
// watch folder does not act on.
func eventKindOf(mask uint32) eventKind {
	dir := mask&unix.IN_ISDIR != 0
	switch {
	case mask&unix.IN_Q_OVERFLOW != 0:
		return overflow
	case mask&unix.IN_IGNORED != 0:
		return watchGone
	case dir && mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0:
		return dirCreated
	case dir && mask&unix.IN_MOVED_FROM != 0:
		return dirMovedAway
	case !dir && mask&(unix.IN_CLOSE_WRITE|unix.IN_MOVED_TO) != 0:
		return fileWritten
	default:
		return 0
	}
}

// watchLimit returns the limit of the inotify watches of a user, as the
// system has it, or why it cannot be read.
func watchLimit() string {
	data, err := os.ReadFile(maxWatchesFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "unknown"
		}
		return "unknown: " + err.Error()
	}
	return strings.TrimSpace(string(data))
}
