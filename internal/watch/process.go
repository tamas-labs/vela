package watch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/torrentmeta"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// The extensions a processed file gets with ProcessedRename.
const (
	addedSuffix  = ".added"
	failedSuffix = ".failed"
)

// pendingFile is a file waiting to be processed: it is due at due, and
// processed once two looks in a row find the same size and modification
// time. If the torrent client cannot be reached then, it goes on waiting.
type pendingFile struct {
	due     time.Time
	looked  bool // size and mod are from a look
	size    int64
	mod     time.Time
	retried bool // it was processed while the torrent client was down
}

// enqueue makes rel wait for processing, from now on: a file waiting
// already starts its wait again, as it has just changed. If too many wait,
// rel is left for a scan once they are done. It reports whether rel waits.
func (l *loop) enqueue(rel string) bool {
	due := time.Now().Add(l.w.opts.stableDelay)
	if p, ok := l.pending[rel]; ok {
		p.due, p.looked = due, false
		l.arm()
		return true
	}
	if len(l.pending) >= l.w.opts.maxPending {
		if !l.dropped {
			l.w.logger.Warn("watch folder has too many files waiting, the others are left for a scan once these are done",
				"waiting", len(l.pending))
		}
		l.dropped = true
		return false
	}
	l.pending[rel] = &pendingFile{due: due}
	l.arm()
	return true
}

// arm sets the timer to the first file due.
func (l *loop) arm() {
	var first time.Time
	for _, p := range l.pending {
		if first.IsZero() || p.due.Before(first) {
			first = p.due
		}
	}
	l.timer.Stop()
	if !first.IsZero() {
		l.timer.Reset(time.Until(first))
	}
}

// processDue looks at the files due: one whose size or modification time
// changed since the last look waits again, one that kept them is processed.
func (l *loop) processDue(ctx context.Context) {
	now := time.Now()
	for _, rel := range sortedKeys(l.pending) {
		if ctx.Err() != nil {
			return
		}
		p := l.pending[rel]
		if p.due.After(now) {
			continue
		}
		fi, err := l.w.root.Lstat(rel)
		if err != nil || !fi.Mode().IsRegular() {
			delete(l.pending, rel) // gone, or replaced by something else
			continue
		}
		if !p.looked || fi.Size() != p.size || !fi.ModTime().Equal(p.mod) {
			p.looked, p.size, p.mod = true, fi.Size(), fi.ModTime()
			p.due = now.Add(l.w.opts.stableDelay)
			continue
		}
		if l.process(ctx, rel, fi) {
			delete(l.pending, rel)
			continue
		}
		if !p.retried {
			l.w.logger.Warn("watch folder cannot add a torrent while the torrent client is not available, trying again",
				"path", rel)
		} else {
			l.w.logger.Debug("watch folder cannot add a torrent: the torrent client is still not available", "path", rel)
		}
		p.retried, p.due = true, time.Now().Add(l.w.opts.retryDelay)
	}
	if len(l.pending) == 0 && l.dropped && ctx.Err() == nil {
		l.dropped = false
		if l.recorded > l.atScan {
			l.fullScan(ctx, "files left out")
		}
	}
	l.arm()
}

// processed reports whether rel was processed with the size and the
// modification time of fi. If the store fails, it was not.
func (l *loop) processed(ctx context.Context, rel string, fi fs.FileInfo) bool {
	row, err := l.w.files.GetWatchFile(ctx, rel)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return false
	case err != nil:
		if ctx.Err() == nil {
			l.w.logger.Warn("watch folder cannot read a processed file", "path", rel, "err", err)
		}
		return false
	}
	return row.Size == fi.Size() && row.ModTime.Equal(fi.ModTime())
}

// errRetry means a file could not be processed for a reason that may pass,
// e.g. a failing store or service: it is not recorded, so a later scan
// processes it again.
var errRetry = errors.New("try again later")

// process adds the torrent of the file rel, fi its state when it was last
// looked at, and records the result. It reports whether it is done with the
// file: not while the torrent client cannot be reached, which passes without
// a change of the file or a scan to notice it.
func (l *loop) process(ctx context.Context, rel string, fi fs.FileInfo) bool {
	if l.processed(ctx, rel, fi) {
		return true
	}
	hash, result, err := l.add(ctx, rel, fi)
	switch {
	case ctx.Err() != nil:
		return true
	case errors.Is(err, engine.ErrUnavailable):
		return false
	case errors.Is(err, errRetry):
		l.w.logger.Warn("watch folder cannot process a file, a later scan tries again", "path", rel, "err", err)
		return true
	}
	l.finish(ctx, rel, fi, hash, result, err)
	return true
}

// add adds the torrent of rel, and returns its info hash, if known, and
// the result. The error tells why the file is invalid; one matching
// errRetry means the file stays unprocessed.
func (l *loop) add(ctx context.Context, rel string, fi fs.FileInfo) (engine.InfoHash, Result, error) {
	// A fresh look: the torrent may have been added since the scan.
	if l.inContent(ctx, rel, 0) {
		return engine.InfoHash{}, ResultSkipped, nil
	}
	if fi.Size() > maxTorrentSize {
		return engine.InfoHash{}, ResultInvalid, fmt.Errorf("the file is larger than %d MiB", maxTorrentSize>>20)
	}
	data, err := l.read(rel)
	if err != nil {
		return engine.InfoHash{}, "", fmt.Errorf("%w: %w", errRetry, err)
	}
	mi, err := torrentmeta.Parse(data)
	if err != nil {
		return engine.InfoHash{}, ResultInvalid, err
	}
	_, err = l.w.svc.Get(ctx, mi.InfoHash)
	switch {
	case err == nil:
		return mi.InfoHash, ResultAlreadyExists, nil
	case !errors.Is(err, engine.ErrNotFound):
		return mi.InfoHash, "", fmt.Errorf("%w: %w", errRetry, err)
	}
	dir := path.Dir(rel)
	if dir == "." {
		dir = ""
	}
	_, err = l.w.svc.Add(ctx, service.Source{Torrent: data}, dir, false)
	l.contentAt = time.Time{} // the new torrent's content is known now
	switch {
	case err == nil:
		return mi.InfoHash, ResultAdded, nil
	case errors.Is(err, engine.ErrAlreadyExists):
		return mi.InfoHash, ResultAlreadyExists, nil
	case errors.Is(err, engine.ErrInvalidInput), errors.Is(err, service.ErrInvalidPath):
		return mi.InfoHash, ResultInvalid, err
	default:
		return mi.InfoHash, "", fmt.Errorf("%w: %w", errRetry, err)
	}
}

// read returns the content of rel, at most maxTorrentSize bytes of it: a
// file that grew since the look is read only that far, and invalid then.
func (l *loop) read(rel string) ([]byte, error) {
	f, err := l.w.root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read only: a close error loses nothing
	return io.ReadAll(io.LimitReader(f, maxTorrentSize))
}

// finish records the result of rel: in the store, so the file is not
// processed again, and in the log. With ProcessedRename it renames the file.
// The event comes last.
func (l *loop) finish(ctx context.Context, rel string, fi fs.FileInfo, hash engine.InfoHash, result Result, cause error) {
	now := time.Now().UTC()
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	if err := l.w.files.PutWatchFile(ctx, store.WatchFile{
		Path: rel, Size: fi.Size(), ModTime: fi.ModTime(), InfoHash: hash, Result: string(result), ProcessedAt: now,
	}); err != nil && ctx.Err() == nil {
		l.w.logger.Warn("watch folder cannot record a processed file, a later scan processes it again",
			"path", rel, "err", err)
	}
	l.recorded++
	attrs := []any{"path", rel, "result", string(result)}
	if !hash.IsZero() {
		attrs = append(attrs, "info_hash", hash.String())
	}
	switch result {
	case ResultAdded:
		l.w.logger.Info("watch folder added a torrent", attrs...)
	case ResultAlreadyExists:
		l.w.logger.Info("watch folder found a torrent already in the list", attrs...)
	case ResultSkipped:
		l.w.logger.Info("watch folder skipped a file in the content of a torrent", attrs...)
	default:
		l.w.logger.Warn("watch folder found an invalid file", append(attrs, "err", msg)...)
	}
	if l.set.ProcessedAction == service.ProcessedRename && result != ResultSkipped {
		l.rename(rel, result)
	}
	// Last, so that whoever sees the event finds the file under its new name.
	l.w.record(Event{Path: rel, InfoHash: hash, Result: result, Error: msg, Time: now})
}

// rename gives the processed file rel the extension of its result. A file
// with that name already there is not replaced: rel keeps its name.
func (l *loop) rename(rel string, result Result) {
	to := rel + addedSuffix
	if result == ResultInvalid {
		to = rel + failedSuffix
	}
	if _, err := l.w.root.Lstat(to); !errors.Is(err, fs.ErrNotExist) {
		l.w.logger.Warn("watch folder does not rename a processed file: the new name is taken",
			"path", rel, "new_path", to)
		return
	}
	if err := l.w.root.Rename(rel, to); err != nil {
		l.w.logger.Warn("watch folder cannot rename a processed file", "path", rel, "err", err)
	}
}
