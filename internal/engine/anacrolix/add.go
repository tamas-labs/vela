package anacrolix

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/tamas-labs/vela/internal/engine"
)

// entry is a torrent the engine has added.
type entry struct {
	t        *torrent.Torrent
	hash     engine.InfoHash
	savePath string
	addedAt  time.Time
	// displayName is the name from the magnet link, used until the metadata
	// is there.
	displayName string

	// Guarded by Engine.mu.
	meter  rateMeter
	err    string // the storage error that stopped the torrent
	paused bool
	// verifying is set while Verify's check runs; verifyAgain asks it to
	// start over once it ends.
	verifying   bool
	verifyAgain bool
	// skip marks the skipped files, by their index in Files; nil if none
	// is. The slice is replaced, never changed, so a snapshot can keep it.
	skip []bool
	// pendingSkip is the AddRequest.SkipFiles of a magnet link, until the
	// metadata is there.
	pendingSkip []int
}

// saveDirs maps info hashes to save paths for the file storage. It has its
// own lock because the storage calls dir while the client holds its locks.
type saveDirs struct {
	mu sync.RWMutex
	m  map[metainfo.Hash]string
}

func newSaveDirs() *saveDirs {
	return &saveDirs{m: make(map[metainfo.Hash]string)}
}

func (d *saveDirs) set(hash metainfo.Hash, dir string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.m[hash] = dir
}

func (d *saveDirs) delete(hash metainfo.Hash) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.m, hash)
}

// dir is the storage's TorrentDirMaker: a torrent's files go under its save
// path. Add registers the path before the torrent reaches the client, so the
// fallback to the storage's base directory is not expected to happen.
func (d *saveDirs) dir(baseDir string, _ *metainfo.Info, hash metainfo.Hash) string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if dir, ok := d.m[hash]; ok {
		return dir
	}
	return baseDir
}

// Add adds a torrent from a magnet link or .torrent file. It returns at once:
// a magnet link is in the metadata state until a peer sends the metadata, and
// the download starts after that. Files are saved under req.SavePath. With
// req.Paused the torrent is added as if Pause had been called right away.
//
// With req.Completed the selected files (see req.SkipFiles) are checked once
// the metadata is there: for a .torrent file before Add returns. If one is
// missing, the torrent is stopped by an error that only Resume clears, and
// nothing is downloaded until then.
// A complete torrent seeds at once: the piece completion database says which
// pieces are there, so nothing is hashed again.
func (e *Engine) Add(ctx context.Context, req engine.AddRequest) (engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return engine.Status{}, err
	}
	if err := req.Validate(); err != nil {
		return engine.Status{}, err
	}
	spec, info, err := parseRequest(req)
	if err != nil {
		return engine.Status{}, err
	}
	hash := engine.InfoHash(spec.InfoHash)
	savePath := filepath.Clean(req.SavePath)
	addedAt := req.AddedAt
	if addedAt.IsZero() {
		addedAt = time.Now()
	}
	// The files of a .torrent file are checked now, outside the lock; those
	// of a magnet link once the metadata is there.
	var skip []bool
	var missing error
	if info != nil {
		if skip, err = skipMarks(countListed(info), req.SkipFiles); err != nil {
			return engine.Status{}, err
		}
		if req.Completed {
			missing = missingFiles(savePath, info, skip)
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return engine.Status{}, engine.ErrClosed
	}
	if _, ok := e.torrents[hash]; ok {
		return engine.Status{}, fmt.Errorf("%w: %s", engine.ErrAlreadyExists, hash)
	}

	if req.Paused {
		// No data moves from the start; the connections are closed below.
		spec.DisallowDataDownload = true
		spec.DisallowDataUpload = true
	}
	if missing != nil {
		// What is missing is not downloaded again; Resume allows it.
		spec.DisallowDataDownload = true
	}
	e.dirs.set(spec.InfoHash, savePath)
	t, isNew, err := e.client.AddTorrentSpec(spec)
	if err != nil {
		e.dirs.delete(spec.InfoHash)
		return engine.Status{}, fmt.Errorf("add torrent %s: %w", hash, err)
	}
	if !isNew {
		// Every torrent goes through e.torrents, so this means a bug.
		return engine.Status{}, fmt.Errorf("%w: %s is in the client but not in the engine", engine.ErrAlreadyExists, hash)
	}

	ent := &entry{
		t:           t,
		hash:        hash,
		savePath:    savePath,
		addedAt:     addedAt,
		displayName: spec.DisplayName,
		paused:      req.Paused,
		skip:        skip,
	}
	if info == nil {
		ent.pendingSkip = slices.Clone(req.SkipFiles)
	}
	if missing != nil {
		ent.err = missing.Error()
		e.logger.Error("torrent stopped", "hash", hash, "err", missing)
	}
	if req.Paused {
		stopTorrent(t)
	}
	e.torrents[hash] = ent
	e.order = append(e.order, ent)
	// Replaces the client's default, which only logs and stops the download.
	t.SetOnWriteChunkError(func(err error) { e.setError(ent, err) })
	checkLater := req.Completed && info == nil
	e.wg.Go(func() { e.downloadWhenReady(ent, checkLater) })
	e.logger.Info("torrent added", "hash", hash, "name", ent.name(), "save_path", savePath)
	return ent.status(ent.snapshot()), nil
}

// downloadWhenReady starts the download of the selected files once the
// metadata is there, first skipping the AddRequest.SkipFiles of a magnet
// link; with checkFiles it first checks that the selected files of a
// completed torrent are all there, and stops the torrent if not. Until the
// files get their priorities no piece is wanted, so nothing is downloaded
// before the check. It returns when the torrent is closed, at the latest
// when the client closes.
func (e *Engine) downloadWhenReady(ent *entry, checkFiles bool) {
	select {
	case <-ent.t.GotInfo():
	case <-ent.t.Closed():
		return
	}
	files := listedFiles(ent.t)
	e.mu.Lock()
	if ent.pendingSkip != nil {
		ent.skip = pendingMarks(len(files), ent.pendingSkip)
		ent.pendingSkip = nil
	}
	skip := ent.skip
	e.mu.Unlock()
	if checkFiles {
		if err := missingFiles(ent.savePath, ent.t.Info(), skip); err != nil {
			e.setError(ent, err)
		}
	}
	// What SetFileSelection set meanwhile counts.
	e.mu.Lock()
	setPriorities(files, ent.skip)
	e.mu.Unlock()
}

// pendingMarks returns the marks of skipMarks for the AddRequest.SkipFiles of
// a magnet link once its n files are known: an index out of range is
// ignored, and if every file would be skipped, none is.
func pendingMarks(n int, skip []int) []bool {
	skip = slices.DeleteFunc(slices.Clone(skip), func(i int) bool { return i < 0 || i >= n })
	marks, err := skipMarks(n, skip)
	if err != nil {
		return nil
	}
	return marks
}

// countListed returns how many files of info Files lists: all but the
// padding.
func countListed(info *metainfo.Info) int {
	n := 0
	for _, f := range info.UpvertedFiles() {
		if !isPadding(f) {
			n++
		}
	}
	return n
}

// name is the torrent's name from the metadata, or until then from the
// magnet link.
func (ent *entry) name() string {
	if info := ent.t.Info(); info != nil {
		return info.BestName()
	}
	return ent.displayName
}
