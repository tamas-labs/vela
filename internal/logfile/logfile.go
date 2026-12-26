// Package logfile writes the log of the daemon to a file of limited size,
// keeping a few older files compressed.
package logfile

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"sync"
)

const (
	// maxSize is the size a log file may reach, in bytes. With maxBackups
	// older files the log stays within 60 MB, even if none is compressed.
	maxSize = 10_000_000
	// maxBackups is how many older files are kept.
	maxBackups = 5
	// fileMode lets the group of the directory read the log.
	fileMode fs.FileMode = 0o640
	// copyBuffer is the size of the buffer an older file is read through.
	copyBuffer = 32 << 10
)

// errStopped ends a compression when the File is closed.
var errStopped = errors.New("log file closed")

// File is a log file that is rotated by size: before a write would take it
// over the limit, it is renamed to <path>.1, the older files move up by one,
// the oldest is deleted, and a new file is started. The older files are
// compressed in the background to <path>.N.gz; one that could not be stays as
// it is, and counts towards the limit too. It is safe for concurrent use.
type File struct {
	path    string
	maxSize int64
	backups int

	fallbackMu sync.Mutex // a compression reports without holding mu
	fallback   io.Writer

	mu       sync.Mutex // guards the fields below
	f        *os.File   // nil once closed
	size     int64
	rotateAt int64 // the size to rotate at: maxSize, more after a failed rotation

	stop       chan struct{}  // closed by Close: ends a running compression
	compressor sync.WaitGroup // the compression, at most one at a time
}

// Open opens the log file at path for appending, creating it if missing; its
// directory must exist. What cannot be written to the file, for example
// because the disk is full, goes to fallback instead, and so do the errors of
// the rotation.
func Open(path string, fallback io.Writer) (*File, error) {
	return open(path, fallback, maxSize, maxBackups)
}

// open is Open with the limits given.
func open(path string, fallback io.Writer, maxSize int64, backups int) (*File, error) {
	// Checked before opening: opening a named pipe would block.
	if fi, err := os.Stat(path); err == nil && !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, size, err := openAppend(path)
	if err != nil {
		return nil, err
	}
	l := &File{
		path:     path,
		fallback: fallback,
		maxSize:  maxSize,
		backups:  backups,
		f:        f,
		size:     size,
		rotateAt: maxSize,
		stop:     make(chan struct{}),
	}
	// A compression that was interrupted, by a stop or a crash.
	if _, err := os.Stat(l.backup(1)); err == nil {
		l.startCompression()
	}
	return l, nil
}

// openAppend opens the file at path for appending and returns its size.
func openAppend(path string) (*os.File, int64, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, fileMode)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, errors.Join(err, f.Close())
	}
	if fi.Size() == 0 {
		// The umask may have taken the group's right away. A log with a
		// narrower mode is better than none, so an error does not matter.
		_ = f.Chmod(fileMode)
	}
	return f, fi.Size(), nil
}

// Write appends p, one or more whole lines, to the file, rotating it first if
// p would take it over the limit. If the file cannot be written, p goes to
// the fallback.
func (l *File) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return l.toFallback(p)
	}
	if l.size > 0 && l.size+int64(len(p)) > l.rotateAt {
		if err := l.rotate(); err != nil {
			l.report("rotate", err)
			// Go on with the same file, and do not try again at every line.
			l.rotateAt = l.size + l.maxSize/10
		}
	}
	n, err := l.f.Write(p)
	if err != nil {
		if n > 0 {
			// Drop the half line, so that the next one starts on its own.
			if l.f.Truncate(l.size) != nil {
				l.size += int64(n)
			}
		}
		return l.toFallback(p)
	}
	l.size += int64(n)
	return n, nil
}

// Close closes the file. A running compression is stopped, and done again at
// the next Open. What is written afterwards goes to the fallback.
func (l *File) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	close(l.stop)
	l.compressor.Wait()
	err := l.f.Close()
	l.f = nil
	return err
}

// report writes an error of the log file itself to the fallback.
func (l *File) report(step string, err error) {
	_, _ = l.toFallback(fmt.Appendf(nil, "vela: log file: %s: %v\n", step, err)) // nowhere left to tell it
}

func (l *File) toFallback(p []byte) (int, error) {
	l.fallbackMu.Lock()
	defer l.fallbackMu.Unlock()
	return l.fallback.Write(p)
}

// backup returns the path of the nth older file, not compressed.
func (l *File) backup(n int) string {
	return l.path + "." + strconv.Itoa(n)
}

// rotate starts a new file. If it fails, l.f is still the current file.
func (l *File) rotate() error {
	// The last compression works on <path>.1, which is about to move. It is
	// long done, unless the log fills up within seconds.
	l.compressor.Wait()

	if err := l.shift(); err != nil {
		return err
	}
	// Missing if someone deleted it: a new one is started all the same.
	if err := ignoreMissing(os.Rename(l.path, l.backup(1))); err != nil {
		return err
	}
	f, size, err := openAppend(l.path)
	if err != nil {
		return errors.Join(err, ignoreMissing(os.Rename(l.backup(1), l.path)))
	}
	if err := l.f.Close(); err != nil {
		l.report("close", err)
	}
	l.f, l.size, l.rotateAt = f, size, l.maxSize
	l.startCompression()
	return nil
}

// shift deletes the oldest file and moves the others up by one, compressed or
// not.
func (l *File) shift() error {
	for _, ext := range []string{"", ".gz"} {
		if err := ignoreMissing(os.Remove(l.backup(l.backups) + ext)); err != nil {
			return err
		}
	}
	for n := l.backups - 1; n >= 1; n-- {
		for _, ext := range []string{"", ".gz"} {
			if err := ignoreMissing(os.Rename(l.backup(n)+ext, l.backup(n+1)+ext)); err != nil {
				return err
			}
		}
	}
	return nil
}

func ignoreMissing(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// startCompression compresses <path>.1 in the background. No other
// compression may be running.
func (l *File) startCompression() {
	path := l.backup(1)
	l.compressor.Go(func() {
		if err := compress(path, l.stop); err != nil && !errors.Is(err, errStopped) {
			l.report("compress "+path, err)
		}
	})
}

// compress replaces the file at path with path.gz, unless stop is closed
// first; a missing file is nothing to do. The original is deleted only once the compressed file is on the
// disk, so an interrupted compression loses nothing.
func compress(path string, stop <-chan struct{}) (err error) {
	src, err := os.Open(path)
	if err != nil {
		return ignoreMissing(err)
	}
	defer src.Close() //nolint:errcheck // read only: a close error loses nothing

	tmp := path + ".gz.tmp"
	if err := ignoreMissing(os.Remove(tmp)); err != nil {
		return err
	}
	dst, _, err := openAppend(tmp)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, ignoreMissing(os.Remove(tmp)))
		}
	}()

	zw := gzip.NewWriter(dst)
	_, err = io.CopyBuffer(zw, stoppableReader{src, stop}, make([]byte, copyBuffer))
	if err == nil {
		err = zw.Close()
	}
	if err == nil {
		err = dst.Sync()
	}
	if err := errors.Join(err, dst.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, path+".gz"); err != nil {
		return err
	}
	return os.Remove(path)
}

// stoppableReader reads r until stop is closed, then fails with errStopped.
type stoppableReader struct {
	r    io.Reader
	stop <-chan struct{}
}

func (s stoppableReader) Read(p []byte) (int, error) {
	select {
	case <-s.stop:
		return 0, errStopped
	default:
		return s.r.Read(p)
	}
}
