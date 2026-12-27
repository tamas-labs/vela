package qbittorrent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// Files returns the files of the torrent; qBittorrent leaves the padding
// files (BEP 47) out, and gives none until the metadata is there.
func (e *Engine) Files(ctx context.Context, hash engine.InfoHash) ([]engine.File, error) {
	ent, err := e.lookup(ctx, hash)
	if err != nil {
		return nil, err
	}
	id, err := e.currentID(ctx, ent)
	if err != nil {
		return nil, callError("list the files of", hash, err)
	}
	files, err := e.client.Files(ctx, id)
	if err != nil {
		return nil, callError("list the files of", hash, err)
	}
	list := make([]engine.File, len(files))
	for i, f := range files {
		list[i] = engine.File{
			Path:           f.Name,
			Size:           f.Size,
			BytesCompleted: completedBytes(f),
			Selected:       f.Priority != qbt.FilePriorityNone,
		}
	}
	return list, nil
}

// SetFileSelection skips the files at the indexes of skip and selects the
// others.
func (e *Engine) SetFileSelection(ctx context.Context, hash engine.InfoHash, skip []int) error {
	ent, err := e.begin(ctx, hash)
	if err != nil {
		return err
	}
	defer ent.op.Unlock()
	id, err := e.currentID(ctx, ent)
	if err != nil {
		return callError("select the files of", hash, err)
	}
	files, err := e.client.Files(ctx, id)
	if err != nil {
		return callError("select the files of", hash, err)
	}
	if len(files) == 0 {
		return fmt.Errorf("select the files of %s: %w", hash, engine.ErrMetadataPending)
	}
	marks, err := skipMarks(len(files), skip)
	if err != nil {
		return err
	}
	if err := e.setPriorities(ctx, id, files, marks); err != nil {
		return callError("select the files of", hash, err)
	}
	now := time.Now()
	e.update(ent, func(s *entryState) {
		s.selection = selectionOf(files, marks, now)
		if s.pending != nil {
			// The metadata has only just come: the selection given now
			// replaces that of Add.
			s.pending = &pendingWork{skip: slices.Clone(skip), completed: s.pending.completed}
		}
	})
	e.logger.Info("file selection changed", "hash", hash, "files", len(files), "skipped", len(skip))
	return nil
}

// setPriorities skips the files with a mark and selects the others; it sends
// only what changes. The files to select come first, so that the torrent is
// never without a selected file.
func (e *Engine) setPriorities(ctx context.Context, id engine.InfoHash, files []qbt.File, marks []bool) error {
	var add, drop []int
	for i, f := range files {
		switch selected := f.Priority != qbt.FilePriorityNone; {
		case marks[i] && selected:
			drop = append(drop, f.Index)
		case !marks[i] && !selected:
			add = append(add, f.Index)
		}
	}
	if len(add) > 0 {
		if err := e.client.SetFilePriority(ctx, id, add, qbt.FilePriorityNormal); err != nil {
			return err
		}
	}
	if len(drop) > 0 {
		return e.client.SetFilePriority(ctx, id, drop, qbt.FilePriorityNone)
	}
	return nil
}

// skipMarks returns which of n files skip skips. An index out of range, or
// skipping every file, is ErrInvalidInput.
func skipMarks(n int, skip []int) ([]bool, error) {
	marks := make([]bool, n)
	for _, i := range skip {
		if i < 0 || i >= n {
			return nil, fmt.Errorf("%w: file index %d is out of range: the torrent has %d files", engine.ErrInvalidInput, i, n)
		}
		marks[i] = true
	}
	if n > 0 && !slices.Contains(marks, false) {
		return nil, fmt.Errorf("%w: every file is skipped", engine.ErrInvalidInput)
	}
	return marks, nil
}

// pendingMarks is skipMarks for the AddRequest.SkipFiles of a magnet link
// once its n files are known: an index out of range is ignored, and if every
// file would be skipped, none is.
func pendingMarks(n int, skip []int) []bool {
	skip = slices.DeleteFunc(slices.Clone(skip), func(i int) bool { return i < 0 || i >= n })
	marks, err := skipMarks(n, skip)
	if err != nil {
		return make([]bool, n)
	}
	return marks
}

// completedBytes is how much of a file is downloaded: qBittorrent gives it
// as a fraction.
func completedBytes(f qbt.File) int64 {
	return min(max(int64(f.Progress*float64(f.Size)), 0), f.Size)
}

// selectionOf sums up the files without a mark.
func selectionOf(files []qbt.File, marks []bool, now time.Time) selection {
	sel := selection{at: now}
	for i, f := range files {
		if !marks[i] {
			sel.size += f.Size
			sel.completed += completedBytes(f)
		}
	}
	return sel
}

// missingFiles checks that every file without a mark is under savePath with
// at least its length. The error matches engine.ErrFilesMissing and names
// the first file that is not. Every path is resolved through an os.Root, so
// no name in a torrent leads out of savePath.
func missingFiles(savePath string, files []qbt.File, marks []bool) error {
	root, err := os.OpenRoot(savePath)
	if err != nil {
		return fmt.Errorf("%w: %w", engine.ErrFilesMissing, err)
	}
	defer root.Close() //nolint:errcheck // only used for Stat
	for i, f := range files {
		if marks[i] || f.Size == 0 {
			continue // an empty file may never be created
		}
		info, err := root.Stat(filepath.FromSlash(f.Name))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("%w: %s", engine.ErrFilesMissing, f.Name)
		case err != nil:
			return fmt.Errorf("%w: %w", engine.ErrFilesMissing, err)
		case !info.Mode().IsRegular():
			return fmt.Errorf("%w: %s is not a regular file", engine.ErrFilesMissing, f.Name)
		case info.Size() < f.Size:
			return fmt.Errorf("%w: %s has %d of its %d bytes", engine.ErrFilesMissing, f.Name, info.Size(), f.Size)
		}
	}
	return nil
}
