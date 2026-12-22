package fake

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/torrentmeta"
)

// partFileSuffix is the suffix the real engine gives a file it has not
// completed yet.
const partFileSuffix = ".part"

// missingFiles checks that every file is under savePath with at least its
// length, under its own name or as a part file, the way the real engine
// does. It returns an error matching engine.ErrFilesMissing that names the
// first file that is not. The paths are resolved through an os.Root, so a
// torrent cannot make the fake look outside savePath.
func missingFiles(savePath string, files []torrentmeta.File) error {
	root, err := os.OpenRoot(savePath)
	if err != nil {
		return fmt.Errorf("%w: %w", engine.ErrFilesMissing, err)
	}
	defer root.Close() //nolint:errcheck // only used for Stat

	for _, f := range files {
		if f.Length == 0 {
			continue
		}
		rel := filepath.Join(f.Path...)
		fi, err := root.Stat(rel)
		if errors.Is(err, fs.ErrNotExist) {
			fi, err = root.Stat(rel + partFileSuffix)
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("%w: %s", engine.ErrFilesMissing, filepath.ToSlash(rel))
		case err != nil:
			return fmt.Errorf("%w: %w", engine.ErrFilesMissing, err)
		case !fi.Mode().IsRegular():
			return fmt.Errorf("%w: %s is not a regular file", engine.ErrFilesMissing, filepath.ToSlash(rel))
		case fi.Size() < f.Length:
			return fmt.Errorf("%w: %s has %d of its %d bytes", engine.ErrFilesMissing, filepath.ToSlash(rel), fi.Size(), f.Length)
		}
	}
	return nil
}
