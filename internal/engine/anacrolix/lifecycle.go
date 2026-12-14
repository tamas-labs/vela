package anacrolix

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/tamas-labs/vela/internal/engine"
)

// partFileSuffix is the suffix of a file the storage has not completed yet.
const partFileSuffix = ".part"

// lookupLocked returns the torrent with hash; the caller holds e.mu.
func (e *Engine) lookupLocked(hash engine.InfoHash) (*entry, error) {
	if e.closed {
		return nil, errClosed
	}
	ent, ok := e.torrents[hash]
	if !ok {
		return nil, fmt.Errorf("%w: %s", engine.ErrNotFound, hash)
	}
	return ent, nil
}

// Pause stops downloading and uploading and drops every peer connection of
// the torrent; no new ones are made until Resume. Pausing a paused torrent
// does nothing.
func (e *Engine) Pause(ctx context.Context, hash engine.InfoHash) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// The client calls happen under e.mu, so that concurrent Pause and
	// Resume calls apply in the same order as the flag changes.
	e.mu.Lock()
	defer e.mu.Unlock()
	ent, err := e.lookupLocked(hash)
	if err != nil {
		return err
	}
	if ent.paused {
		return nil
	}
	ent.paused = true
	ent.meter = rateMeter{}
	stopTorrent(ent.t)
	e.logger.Info("torrent paused", "hash", hash)
	return nil
}

// Resume restarts downloading and uploading. It also clears a storage error,
// so a torrent stopped by one tries again. Resuming a running torrent does
// nothing.
func (e *Engine) Resume(ctx context.Context, hash engine.InfoHash) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ent, err := e.lookupLocked(hash)
	if err != nil {
		return err
	}
	if !ent.paused && ent.err == "" {
		return nil
	}
	ent.paused = false
	ent.err = ""
	ent.meter = rateMeter{}
	ent.t.SetMaxEstablishedConns(e.maxConns)
	ent.t.AllowDataUpload()
	ent.t.AllowDataDownload()
	e.logger.Info("torrent resumed", "hash", hash)
	return nil
}

// stopTorrent stops the data transfer of t and closes its connections.
func stopTorrent(t *torrent.Torrent) {
	t.DisallowDataDownload()
	t.DisallowDataUpload()
	t.SetMaxEstablishedConns(0)
}

// Remove takes the torrent out of the client. With deleteFiles it also
// deletes the torrent's files, its part files and the directories inside
// the torrent that are left empty, and drops its records from the piece
// completion database, which would otherwise keep growing. Without
// deleteFiles the records stay, so the torrent added again is complete at
// once.
// It never deletes the save path itself nor anything outside it. If a file
// cannot be deleted, the torrent is still removed and the error is returned.
func (e *Engine) Remove(ctx context.Context, hash engine.InfoHash, deleteFiles bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	ent, err := e.lookupLocked(hash)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	delete(e.torrents, hash)
	e.order = slices.DeleteFunc(e.order, func(other *entry) bool { return other == ent })
	info := ent.t.Info()
	// Drop closes the torrent's files before they are deleted.
	ent.t.Drop()
	e.dirs.delete(metainfo.Hash(hash))
	e.mu.Unlock()

	e.logger.Info("torrent removed", "hash", hash, "delete_files", deleteFiles)
	if !deleteFiles {
		return nil
	}
	var errs []error
	if info != nil {
		errs = append(errs, deleteTorrentFiles(ent.savePath, info))
	}
	if deleter, ok := e.completion.(storage.PieceCompletionTorrentDeleter); ok {
		if err := deleter.DeleteTorrent(metainfo.Hash(hash)); err != nil {
			errs = append(errs, fmt.Errorf("forget completed pieces: %w", err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("remove torrent %s: %w", hash, err)
	}
	return nil
}

// deleteTorrentFiles deletes the files of info under savePath, the way the
// file storage names them, and then the directories inside the torrent that
// are left empty. Every path is resolved through an os.Root, so neither a
// "../" in the torrent nor a symbolic link on disk can lead outside savePath.
func deleteTorrentFiles(savePath string, info *metainfo.Info) error {
	root, err := os.OpenRoot(savePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open save path: %w", err)
	}
	defer root.Close() //nolint:errcheck // only used for removals

	var errs []error
	dirs := make(map[string]bool)
	for _, f := range info.UpvertedFiles() {
		comps := append([]string{info.BestName()}, f.BestPath()...)
		rel, err := storage.ToSafeFilePath(comps...)
		if err != nil || rel == "." {
			errs = append(errs, fmt.Errorf("refusing to delete %q: not inside the save path", filepath.Join(comps...)))
			continue
		}
		for _, name := range []string{rel, rel + partFileSuffix} {
			if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, fmt.Errorf("delete %s: %w", name, err))
			}
		}
		for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
			dirs[dir] = true
		}
	}

	// Deepest first, so a parent is empty once its children are gone. A
	// directory with other files in it stays.
	sorted := slices.SortedFunc(maps.Keys(dirs), func(a, b string) int {
		return cmp.Or(
			cmp.Compare(strings.Count(b, string(filepath.Separator)), strings.Count(a, string(filepath.Separator))),
			strings.Compare(a, b),
		)
	})
	for _, dir := range sorted {
		err := root.Remove(dir)
		if err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
			continue
		}
		errs = append(errs, fmt.Errorf("delete directory %s: %w", dir, err))
	}
	return errors.Join(errs...)
}
