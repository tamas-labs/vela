package anacrolix

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/tamas-labs/vela/internal/engine"
)

// errClosed is returned by the methods of a closed Engine.
var errClosed = errors.New("torrent engine is closed")

// entry is a torrent the engine has added.
type entry struct {
	t        *torrent.Torrent
	hash     engine.InfoHash
	savePath string
	addedAt  time.Time
	// displayName is the name from the magnet link, used until the metadata
	// is there.
	displayName string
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
// the download starts after that. Files are saved under req.SavePath.
//
// Adding a paused torrent is not supported yet.
func (e *Engine) Add(ctx context.Context, req engine.AddRequest) (engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return engine.Status{}, err
	}
	if err := req.Validate(); err != nil {
		return engine.Status{}, err
	}
	if req.Paused {
		return engine.Status{}, fmt.Errorf("add a paused torrent: %w", errors.ErrUnsupported)
	}
	spec, err := parseRequest(req)
	if err != nil {
		return engine.Status{}, err
	}
	hash := engine.InfoHash(spec.InfoHash)
	savePath := filepath.Clean(req.SavePath)

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return engine.Status{}, errClosed
	}
	if _, ok := e.torrents[hash]; ok {
		return engine.Status{}, fmt.Errorf("%w: %s", engine.ErrAlreadyExists, hash)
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
		addedAt:     time.Now(),
		displayName: spec.DisplayName,
	}
	e.torrents[hash] = ent
	e.wg.Go(func() { downloadWhenReady(t) })
	e.logger.Info("torrent added", "hash", hash, "name", ent.name(), "save_path", savePath)
	return ent.status(), nil
}

// downloadWhenReady starts the download once the metadata is there. It
// returns when the torrent is closed, at the latest when the client closes.
func downloadWhenReady(t *torrent.Torrent) {
	select {
	case <-t.GotInfo():
		t.DownloadAll()
	case <-t.Closed():
	}
}

// name is the torrent's name from the metadata, or until then from the
// magnet link.
func (ent *entry) name() string {
	if info := ent.t.Info(); info != nil {
		return info.BestName()
	}
	return ent.displayName
}

// status takes a snapshot of the torrent. The rates and the peer count come
// with issue 1.4.
func (ent *entry) status() engine.Status {
	st := engine.Status{
		InfoHash: ent.hash,
		Name:     ent.name(),
		SavePath: ent.savePath,
		AddedAt:  ent.addedAt,
	}
	if ent.t.Info() == nil {
		st.State = engine.StateMetadata
		return st
	}
	st.Size = ent.t.Length()
	st.BytesCompleted = ent.t.BytesCompleted()
	if st.Size > 0 {
		st.Progress = float64(st.BytesCompleted) / float64(st.Size)
	}
	if ent.t.Complete().Bool() {
		st.State = engine.StateSeeding
	} else {
		st.State = engine.StateDownloading
	}
	return st
}
