package anacrolix

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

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
	files := ent.t.Files()
	list := make([]engine.File, 0, len(files))
	for _, f := range files {
		if strings.ContainsRune(f.FileInfo().Attr, 'p') {
			continue
		}
		list = append(list, engine.File{Path: f.Path(), Size: f.Length(), BytesCompleted: f.BytesCompleted()})
	}
	return list, nil
}

// missingFiles checks that every file of info is under savePath with at
// least its length, under its own name or, if the storage has not renamed it
// yet, as a part file. It returns an error matching engine.ErrFilesMissing
// that names the first file that is not. Every path is resolved through an
// os.Root, as in deleteTorrentFiles.
func missingFiles(savePath string, info *metainfo.Info) error {
	root, err := os.OpenRoot(savePath)
	if err != nil {
		return fmt.Errorf("%w: %w", engine.ErrFilesMissing, err)
	}
	defer root.Close() //nolint:errcheck // only used for Stat

	for _, f := range info.UpvertedFiles() {
		if f.Length == 0 {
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
