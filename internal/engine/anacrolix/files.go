package anacrolix

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/tamas-labs/vela/internal/engine"
)

// Files returns the files of the torrent without the padding files (BEP 47),
// which the storage does not write either. Until the metadata is there the
// list is empty: the client sets up the files after the info, and GotInfo is
// closed only then.
func (e *Engine) Files(ctx context.Context, hash engine.InfoHash) ([]engine.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	ent, err := e.lookupLocked(hash)
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case <-ent.t.GotInfo():
	default:
		return []engine.File{}, nil
	}
	e.mu.Lock()
	skip := ent.skip
	e.mu.Unlock()
	files := listedFiles(ent.t)
	list := make([]engine.File, len(files))
	for i, f := range files {
		list[i] = engine.File{Path: f.Path(), Size: f.Length(), BytesCompleted: f.BytesCompleted(), Selected: !skipped(skip, i)}
	}
	return list, nil
}

// SetFileSelection skips the files at the indexes of skip and selects the
// others: a skipped file gets the priority none, a selected one normal. The
// pieces a skipped file shares with a selected one keep the priority of the
// selected one, so they are downloaded, with the part of the skipped file in
// them. Nothing downloaded is deleted.
func (e *Engine) SetFileSelection(ctx context.Context, hash engine.InfoHash, skip []int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ent, err := e.lookupLocked(hash)
	if err != nil {
		return err
	}
	select {
	case <-ent.t.GotInfo():
	default:
		return fmt.Errorf("select the files of %s: %w", hash, engine.ErrMetadataPending)
	}
	files := listedFiles(ent.t)
	marks, err := skipMarks(len(files), skip)
	if err != nil {
		return err
	}
	// The selection given now replaces that of Add, should the metadata
	// have only just come.
	ent.skip, ent.pendingSkip = marks, nil
	setPriorities(files, marks)
	e.logger.Info("file selection changed", "hash", hash, "files", len(files), "skipped", len(skip))
	return nil
}

// isPadding reports whether f is a padding file (BEP 47), which the storage
// does not write.
func isPadding(f metainfo.FileInfo) bool {
	return strings.ContainsRune(f.Attr, 'p')
}

// listedFiles returns the files of t that Files lists: all but the padding.
// The metadata must be there.
func listedFiles(t *torrent.Torrent) []*torrent.File {
	all := t.Files()
	files := make([]*torrent.File, 0, len(all))
	for _, f := range all {
		if !isPadding(f.FileInfo()) {
			files = append(files, f)
		}
	}
	return files
}

// skipMarks returns, for n files, which ones skip skips; nil if it skips
// none. An index out of range, or skipping every file, is ErrInvalidInput.
func skipMarks(n int, skip []int) ([]bool, error) {
	if len(skip) == 0 {
		return nil, nil
	}
	marks := make([]bool, n)
	for _, i := range skip {
		if i < 0 || i >= n {
			return nil, fmt.Errorf("%w: file index %d is out of range: the torrent has %d files", engine.ErrInvalidInput, i, n)
		}
		marks[i] = true
	}
	if !slices.Contains(marks, false) {
		return nil, fmt.Errorf("%w: every file is skipped", engine.ErrInvalidInput)
	}
	return marks, nil
}

// skipped reports whether skip, from skipMarks, skips the file at index i.
func skipped(skip []bool, i int) bool {
	return skip != nil && skip[i]
}

// setPriorities gives the files of listedFiles their priority: none for a
// skipped one, normal for the others. The padding files keep none: their
// pieces belong to the files they pad.
func setPriorities(files []*torrent.File, skip []bool) {
	for i, f := range files {
		prio := torrent.PiecePriorityNormal
		if skipped(skip, i) {
			prio = torrent.PiecePriorityNone
		}
		f.SetPriority(prio)
	}
}

// selectedProgress returns the size of the files that skip selects, and how
// much of them is complete.
func selectedProgress(t *torrent.Torrent, skip []bool) (size, completed int64) {
	for i, f := range listedFiles(t) {
		if !skipped(skip, i) {
			size += f.Length()
			completed += f.BytesCompleted()
		}
	}
	return size, completed
}

// missingFiles checks that every file of info that skip selects is under
// savePath with at least its length, under its own name or, if the storage
// has not renamed it yet, as a part file; the padding files are not written,
// so they are not checked. It returns an error matching
// engine.ErrFilesMissing that names the first file that is not there. Every
// path is resolved through an os.Root, as in deleteTorrentFiles.
func missingFiles(savePath string, info *metainfo.Info, skip []bool) error {
	root, err := os.OpenRoot(savePath)
	if err != nil {
		return fmt.Errorf("%w: %w", engine.ErrFilesMissing, err)
	}
	defer root.Close() //nolint:errcheck // only used for Stat

	i := -1
	for _, f := range info.UpvertedFiles() {
		if isPadding(f) {
			continue
		}
		i++
		if f.Length == 0 || skipped(skip, i) {
			// The storage may never create an empty file.
			continue
		}
		rel, err := storage.ToSafeFilePath(append([]string{info.BestName()}, f.BestPath()...)...)
		if err != nil {
			return fmt.Errorf("%w: %w", engine.ErrFilesMissing, err)
		}
		size, err := fileSize(root, rel)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("%w: %s", engine.ErrFilesMissing, filepath.ToSlash(rel))
		case err != nil:
			return fmt.Errorf("%w: %w", engine.ErrFilesMissing, err)
		case size < f.Length:
			return fmt.Errorf("%w: %s has %d of its %d bytes", engine.ErrFilesMissing, filepath.ToSlash(rel), size, f.Length)
		}
	}
	return nil
}

// fileSize returns the size of the file rel, or of its part file if it does
// not exist.
func fileSize(root *os.Root, rel string) (int64, error) {
	fi, err := root.Stat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		fi, err = root.Stat(rel + partFileSuffix)
		if errors.Is(err, fs.ErrNotExist) {
			return 0, err
		}
	}
	if err != nil {
		return 0, err
	}
	if !fi.Mode().IsRegular() {
		return 0, fmt.Errorf("%s is not a regular file", filepath.ToSlash(rel))
	}
	return fi.Size(), nil
}
