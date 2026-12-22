package watch

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tamas-labs/vela/internal/service"
)

// readDirBatch is how many directory entries a scan reads at once.
const readDirBatch = 256

// contentMaxAge is how long the content of the known torrents is used for
// a new directory before it is read again. A file is processed with a fresh
// one.
const contentMaxAge = time.Second

// cleanupBatch is how many rows of the processed files a cleanup reads at
// once.
const cleanupBatch = 500

// loop is the state of the watch folder, owned by the goroutine of run.
type loop struct {
	w   *Watcher
	set service.WatchFolder // the settings acted on

	n      notifier       // nil while off, or without inotify
	byWD   map[int]string // the watched directories by descriptor, relative
	byPath map[string]int // and by path
	full   bool           // the watch limit was reached and warned of

	// The files waiting to be processed, and whether some were left out
	// because there were too many: a scan follows once these are done, if
	// any of them was recorded since the last scan. Otherwise every one
	// failed for a reason that may pass, and the next scan of the interval
	// or of a request tries again.
	pending  map[string]*pendingFile
	dropped  bool
	recorded int         // the files recorded, ever
	atScan   int         // recorded at the start of the last full scan
	timer    *time.Timer // fires when the first pending file is due

	ticker *time.Ticker // the rescan interval; nil if none

	content   map[string]bool // Dir/Name of the known torrents
	contentAt time.Time       // when content was read; zero to read it again
}

func newLoop(w *Watcher) *loop {
	t := time.NewTimer(time.Hour)
	t.Stop()
	return &loop{w: w, timer: t, pending: map[string]*pendingFile{}}
}

// eventsChan returns the channel of the changes, nil while there is none.
func (l *loop) eventsChan() <-chan notifyEvent {
	if l.n == nil {
		return nil
	}
	return l.n.events()
}

// tickerChan returns the channel of the rescan interval, nil while there
// is none.
func (l *loop) tickerChan() <-chan time.Time {
	if l.ticker == nil {
		return nil
	}
	return l.ticker.C
}

// reload reads the settings and acts on what changed.
func (l *loop) reload(ctx context.Context) {
	st, err := l.w.svc.Settings(ctx)
	if err != nil {
		if ctx.Err() == nil {
			l.w.logger.Warn("watch folder cannot read the settings", "err", err)
		}
		return
	}
	prev := l.set
	l.set = st.WatchFolder
	switch {
	case l.set.Enabled && !prev.Enabled:
		l.start(ctx)
	case !l.set.Enabled && prev.Enabled:
		l.stop()
		l.w.logger.Info("watch folder off")
	case l.set.Enabled && l.set.RescanIntervalHours != prev.RescanIntervalHours:
		l.resetTicker()
	}
}

// start turns the watching on and looks through the whole root.
func (l *loop) start(ctx context.Context) {
	l.w.logger.Info("watch folder on", "dir", l.w.dir,
		"rescan_interval_hours", l.set.RescanIntervalHours, "processed_action", string(l.set.ProcessedAction))
	l.byWD, l.byPath, l.full = map[int]string{}, map[string]int{}, false
	n, err := l.w.opts.newNotifier()
	switch {
	case errors.Is(err, errUnsupported):
		l.w.logger.Info("watch folder finds new files only by its rescans", "err", err)
	case err != nil:
		l.w.logger.Warn("watch folder cannot watch, it finds new files only by its rescans", "err", err)
	default:
		l.n = n
	}
	l.resetTicker()
	l.fullScan(ctx, "start")
}

// stop turns the watching off: it closes every watch and forgets the
// pending files.
func (l *loop) stop() {
	if l.n != nil {
		if err := l.n.close(); err != nil {
			l.w.logger.Warn("watch folder", "err", err)
		}
		l.n = nil
	}
	l.byWD, l.byPath = nil, nil
	clear(l.pending)
	l.dropped = false
	l.timer.Stop()
	if l.ticker != nil {
		l.ticker.Stop()
		l.ticker = nil
	}
}

// resetTicker starts the rescan interval of the settings again.
func (l *loop) resetTicker() {
	if l.ticker != nil {
		l.ticker.Stop()
		l.ticker = nil
	}
	if h := l.set.RescanIntervalHours; h > 0 {
		l.ticker = time.NewTicker(time.Duration(h) * l.w.opts.hour)
	}
}

// notifierStopped handles the end of the events: the reading failed. The
// watch folder goes on with its rescans.
func (l *loop) notifierStopped() {
	err := l.n.err()
	_ = l.n.close() // the reading has stopped; nothing more to release
	l.n = nil
	l.byWD, l.byPath = map[int]string{}, map[string]int{}
	l.w.logger.Warn("watch folder stopped watching, it finds new files only by its rescans", "err", err)
}

// handle acts on one change.
func (l *loop) handle(ctx context.Context, ev notifyEvent) {
	dir, ok := l.byWD[ev.wd]
	switch ev.kind {
	case overflow:
		l.w.logger.Warn("watch folder lost changes, scanning the download root")
		l.fullScan(ctx, "overflow")
		return
	case watchGone:
		if ok {
			delete(l.byWD, ev.wd)
			if l.byPath[dir] == ev.wd {
				delete(l.byPath, dir)
			}
		}
		return
	}
	if !ok {
		return // a watch removed, its events still coming
	}
	rel := join(dir, ev.name)
	switch ev.kind {
	case fileWritten:
		if isTorrentName(ev.name) {
			l.enqueue(rel)
		}
	case dirCreated:
		if hiddenFolder(ev.name) || l.inContent(ctx, rel, contentMaxAge) {
			return
		}
		// The directory may have filled up before its watch was set.
		l.scan(ctx, rel)
	case dirMovedAway:
		l.unwatch(rel)
	}
}

// unwatch stops watching rel and the directories under it.
func (l *loop) unwatch(rel string) {
	prefix := rel + "/"
	for p, wd := range l.byPath {
		if p == rel || strings.HasPrefix(p, prefix) {
			l.n.remove(wd)
			delete(l.byPath, p)
			delete(l.byWD, wd)
		}
	}
}

// fullScan looks through the whole root, then deletes the rows of the
// processed files that are gone.
func (l *loop) fullScan(ctx context.Context, reason string) {
	l.w.scanning.Store(true)
	defer l.w.scanning.Store(false)
	start := time.Now()
	l.atScan = l.recorded
	l.contentAt = time.Time{}
	st := l.scan(ctx, ".")
	if ctx.Err() != nil {
		return
	}
	removed := l.cleanup(ctx)
	l.w.logger.Info("watch folder scanned", "reason", reason, "folders", st.dirs, "torrent_files", st.files,
		"queued", st.queued, "watches", len(l.byWD), "rows_removed", removed,
		"duration", time.Since(start).Round(time.Millisecond))
	// A rescan asked for while this one ran is done by it.
	select {
	case <-l.w.rescan:
	default:
	}
}

// scanStats counts what a scan found.
type scanStats struct {
	dirs, files, queued int
}

// scan looks through rel and the directories under it: it watches each and
// queues the .torrent files not processed yet. It reads the directories in
// batches and keeps only the directories left to read, not the files.
func (l *loop) scan(ctx context.Context, rel string) scanStats {
	var st scanStats
	if l.inContent(ctx, rel, contentMaxAge) {
		return st
	}
	stack := []string{rel}
	for len(stack) > 0 {
		if ctx.Err() != nil {
			return st
		}
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		st.dirs++
		// First the watch, then the listing: a file that arrives in
		// between is not missed.
		l.watch(dir)
		if err := l.readDir(ctx, dir, &stack, &st); err != nil && ctx.Err() == nil {
			l.w.logger.Warn("watch folder cannot read a folder", "path", slashRoot(dir), "err", err)
		}
	}
	return st
}

// readDir reads one directory: it pushes its subdirectories on stack and
// queues its .torrent files.
func (l *loop) readDir(ctx context.Context, dir string, stack *[]string, st *scanStats) error {
	f, err := l.w.root.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // read only: a close error loses nothing
	for {
		entries, err := f.ReadDir(readDirBatch)
		for _, e := range entries {
			rel := join(dir, e.Name())
			switch {
			case e.IsDir():
				if !hiddenFolder(e.Name()) && !l.inContent(ctx, rel, contentMaxAge) {
					*stack = append(*stack, rel)
				}
			case e.Type().IsRegular() && isTorrentName(e.Name()):
				st.files++
				if l.candidate(ctx, rel, e) {
					st.queued++
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// candidate queues a .torrent file a scan found, unless it was processed
// with its current size and modification time, or is in the content of a
// known torrent. It reports whether it queued the file.
func (l *loop) candidate(ctx context.Context, rel string, e fs.DirEntry) bool {
	if l.inContent(ctx, rel, contentMaxAge) {
		return false
	}
	fi, err := e.Info()
	if err != nil {
		return false // gone since the listing
	}
	if l.processed(ctx, rel, fi) {
		return false
	}
	return l.enqueue(rel)
}

// watch watches the directory rel, unless it is watched already, there is
// no inotify, or the watch limit was reached. Reaching the limit is warned
// of once; the rescans find the files of the directories past it.
func (l *loop) watch(rel string) {
	if l.n == nil || l.full {
		return
	}
	if _, ok := l.byPath[rel]; ok {
		return
	}
	wd, err := l.n.add(filepath.Join(l.w.dir, filepath.FromSlash(rel)))
	switch {
	case errors.Is(err, syscall.ENOSPC):
		l.full = true
		l.w.logger.Warn("inotify watch limit reached: folders past it are found only by the rescans of the watch folder",
			"watches", len(l.byWD), "max_user_watches", l.w.opts.watchLimit(),
			"fix", "raise the limit as root, e.g. sysctl fs.inotify.max_user_watches=65536; on DSM in a triggered task at boot-up in the Task Scheduler, then turn the watch folder off and on, or restart vela")
	case err != nil:
		l.w.logger.Warn("watch folder cannot watch a folder", "path", slashRoot(rel), "err", err)
	default:
		l.byWD[wd] = rel
		l.byPath[rel] = wd
	}
}

// cleanup deletes the rows of the processed files that are gone, a batch
// at a time, and returns how many.
func (l *loop) cleanup(ctx context.Context) int {
	removed := 0
	after := ""
	for {
		paths, err := l.w.files.WatchFilePaths(ctx, after, cleanupBatch)
		if err != nil {
			if ctx.Err() == nil {
				l.w.logger.Warn("watch folder cannot list the processed files", "err", err)
			}
			return removed
		}
		if len(paths) == 0 {
			return removed
		}
		for _, p := range paths {
			if _, err := l.w.root.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err := l.w.files.DeleteWatchFile(ctx, p); err != nil {
				if ctx.Err() == nil {
					l.w.logger.Warn("watch folder cannot forget a processed file", "path", p, "err", err)
				}
				return removed
			}
			removed++
		}
		after = paths[len(paths)-1]
	}
}

// inContent reports whether rel is in the content of a known torrent: it
// or a directory above it is the Dir/Name of one. The content is read again
// if it is older than maxAge.
func (l *loop) inContent(ctx context.Context, rel string, maxAge time.Duration) bool {
	if l.contentAt.IsZero() || time.Since(l.contentAt) > maxAge {
		l.readContent(ctx)
	}
	for p := rel; p != "." && p != "/" && p != ""; p = path.Dir(p) {
		if l.content[p] {
			return true
		}
	}
	return false
}

// readContent reads the Dir/Name of every known torrent. If the service
// fails, the content read last stays.
func (l *loop) readContent(ctx context.Context) {
	ts, err := l.w.svc.List(ctx)
	if err != nil {
		if ctx.Err() == nil {
			l.w.logger.Warn("watch folder cannot list the torrents", "err", err)
		}
		return
	}
	content := make(map[string]bool, len(ts))
	for _, t := range ts {
		if t.Name == "" || t.Name == "." || t.Name == ".." || strings.ContainsAny(t.Name, `/\`) {
			continue
		}
		content[path.Join(t.Dir, t.Name)] = true
	}
	l.content, l.contentAt = content, time.Now()
}

// join returns the path of name in dir, both relative to the root and
// slash-separated; "." is the root.
func join(dir, name string) string {
	if dir == "." {
		return name
	}
	return dir + "/" + name
}

// slashRoot returns rel for a log, "" for the root.
func slashRoot(rel string) string {
	if rel == "." {
		return ""
	}
	return rel
}

// isTorrentName reports whether a file name ends in .torrent, in any case.
func isTorrentName(name string) bool {
	const ext = ".torrent"
	return len(name) > len(ext) && strings.EqualFold(name[len(name)-len(ext):], ext)
}

// hiddenFolder reports whether a scan leaves out a directory: hidden ones
// (a leading dot) and the system directories of Synology DSM (a leading @,
// such as @eaDir, and #recycle). The folder list of the API leaves out the
// same.
func hiddenFolder(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "@") || name == "#recycle"
}
