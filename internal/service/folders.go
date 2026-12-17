package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
)

// dirPerm is the mode of the directories Add creates, before the umask. It
// matches the directories anacrolix creates for the torrent's own files.
const dirPerm = 0o755

// cleanDir checks a directory given relative to the download root and
// returns it cleaned, with the OS separator; "." is the root. It accepts
// forward slashes, as the API sends them.
func cleanDir(dir string) (string, error) {
	switch {
	case dir == "":
		return ".", nil
	case strings.ContainsRune(dir, 0):
		return "", fmt.Errorf("%w: %q contains a NUL byte", ErrInvalidPath, dir)
	case strings.HasPrefix(dir, "/") || filepath.IsAbs(dir):
		return "", fmt.Errorf("%w: %q is absolute, want a path relative to the download root", ErrInvalidPath, dir)
	}
	rel := filepath.Clean(filepath.FromSlash(dir))
	if rel != "." && !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%w: %q leads outside the download root", ErrInvalidPath, dir)
	}
	return rel, nil
}

// slashDir is the form a cleaned directory is stored and reported in.
func slashDir(rel string) string {
	if rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

// checkDir checks the existing part of rel, a cleaned relative directory:
// every component that exists must be a directory and not a symbolic link.
// Symbolic links are refused even if they point inside the root, so the path
// the engine writes to is the path that was checked. It reports whether all
// of rel exists.
func (s *Service) checkDir(rel string) (bool, error) {
	if rel == "." {
		return true, nil
	}
	prefix := ""
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		prefix = filepath.Join(prefix, part)
		fi, err := s.root.Lstat(prefix)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return false, nil
		case err != nil:
			return false, fmt.Errorf("check %s: %w", slashDir(prefix), err)
		case fi.Mode()&fs.ModeSymlink != 0:
			return false, fmt.Errorf("%w: %s is a symbolic link", ErrInvalidPath, slashDir(prefix))
		case !fi.IsDir():
			return false, fmt.Errorf("%w: %s is not a directory", ErrInvalidPath, slashDir(prefix))
		}
	}
	return true, nil
}

// checkSaveDir checks the save directory of a torrent added earlier, as
// checkDir does. A directory missing since is not an error: there is nothing
// in it to delete.
func (s *Service) checkSaveDir(ent *entry) error {
	rel, err := cleanDir(ent.dir)
	if err != nil {
		return err
	}
	_, err = s.checkDir(rel)
	return err
}

// makeDir checks rel and creates its missing directories inside the root.
func (s *Service) makeDir(rel string) error {
	exists, err := s.checkDir(rel)
	if err != nil || exists {
		return err
	}
	// os.Root refuses to leave the root even if a symbolic link appears
	// between the check and this call.
	if err := s.root.MkdirAll(rel, dirPerm); err != nil {
		return fmt.Errorf("create %s in the download root: %w", slashDir(rel), err)
	}
	return nil
}

// Folder is a directory under the download root, as ListFolders reports it.
type Folder struct {
	// Name is the name of the directory.
	Name string
	// Path is the directory relative to the download root, with forward
	// slashes.
	Path string
	// HasChildren is set when the directory has a subfolder that
	// ListFolders would report.
	HasChildren bool
}

// ListFolders returns the directories in dir, a directory relative to the
// download root ("" is the root), sorted by name. It leaves out symbolic
// links, hidden directories (a leading dot) and the system directories of
// Synology DSM (a leading @, and #recycle). It looks into every directory it
// reports, up to the first subfolder it would report there: a directory that
// cannot be read has no children.
//
// It returns an error matching ErrInvalidPath if dir is not inside the root,
// and one matching fs.ErrNotExist if dir does not exist.
func (s *Service) ListFolders(ctx context.Context, dir string) ([]Folder, error) {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rel, err := cleanDir(dir)
	if err != nil {
		return nil, err
	}
	exists, err := s.checkDir(rel)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("list %s: %w", slashDir(rel), fs.ErrNotExist)
	}

	names, err := s.folderNames(ctx, rel, false)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", slashDir(rel), err)
	}
	slices.Sort(names)
	folders := make([]Folder, len(names))
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sub := filepath.Join(rel, name)
		children, err := s.folderNames(ctx, sub, true)
		if err != nil && ctx.Err() == nil {
			s.logger.Warn("cannot look into a folder", "path", slashDir(sub), "err", err)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		folders[i] = Folder{Name: name, Path: slashDir(sub), HasChildren: len(children) > 0}
	}
	return folders, nil
}

// folderNames returns the names of the directories in rel that ListFolders
// reports, in the order the file system gives them; with first set, it stops
// at the first one.
func (s *Service) folderNames(ctx context.Context, rel string, first bool) ([]string, error) {
	f, err := s.root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read only: a close error loses nothing

	// A download folder can hold many files: read the entries in batches,
	// keep only the folders, and stop between batches if ctx is done.
	names := []string{}
	for {
		entries, err := f.ReadDir(readDirBatch)
		for _, e := range entries {
			if e.IsDir() && !hiddenFolder(e.Name()) {
				names = append(names, e.Name())
				if first {
					return names, nil
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return names, nil
		}
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

// readDirBatch is how many directory entries ListFolders reads at once.
const readDirBatch = 256

// hiddenFolder reports whether ListFolders leaves out a directory name.
func hiddenFolder(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "@") || name == "#recycle"
}
