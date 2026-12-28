package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

// missingCheckInterval is how often the files of the completed torrents are
// checked while AutoRedownloadMissing is on.
const missingCheckInterval = time.Hour

// minMountCheck is the fewest checked torrents for which files missing from
// more than half of them stop the download: below it, the deleted files of
// one or two torrents are downloaded again.
const minMountCheck = 3

// checkMissingLoop checks the files of the completed torrents while
// AutoRedownloadMissing is on: at once, every missingCheckInterval, and when
// UpdateSettings turns it on. It returns when Close is called, after the
// torrent the check is at. Its calls run on abort, as those of the poll
// loop. Between the checks it takes no lock: an operation that holds one
// does not hold it up.
func (s *Service) checkMissingLoop() {
	defer close(s.missingDone)
	ctx := s.abort
	ticker := time.NewTicker(missingCheckInterval)
	defer ticker.Stop()
	if s.autoRedownload.Load() {
		s.checkMissing(ctx)
	}
	for {
		select {
		case <-s.stop:
			return
		case <-s.checkNow:
		case <-ticker.C:
		}
		if s.autoRedownload.Load() {
			s.checkMissing(ctx)
		}
	}
}

// autoRedownloadChangedLocked notes whether AutoRedownloadMissing is on, and
// asks the loop for a check at once if it was just turned on. The caller
// holds mu.
func (s *Service) autoRedownloadChangedLocked(prev bool) {
	on := s.settings.AutoRedownloadMissing
	s.autoRedownload.Store(on)
	if !on || prev {
		return
	}
	select {
	case s.checkNow <- struct{}{}:
	default:
		// A check is asked for already.
	}
}

// stopping reports whether Close has been called.
func (s *Service) stopping() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// missingTorrent is a torrent with missing files.
type missingTorrent struct {
	hash  engine.InfoHash
	name  string
	files int // how many of its selected files are missing
}

// checkMissing checks the selected files of the completed torrents and
// downloads those with a missing file again, unless the download root is
// gone or files are missing from too many: then it only warns. A failure is
// logged; the next check tries again.
func (s *Service) checkMissing(ctx context.Context) {
	if err := s.checkRoot(); err != nil {
		s.logger.Warn("the download root is missing or cannot be read, probably not mounted; no torrent is downloaded again",
			"dir", s.dir, "err", err)
		return
	}
	ts, err := s.List(ctx)
	if err != nil {
		if !errors.Is(err, ErrShuttingDown) {
			s.logger.Warn("check missing files", "err", err)
		}
		return
	}
	var missing []missingTorrent
	checked := 0
	for _, t := range ts {
		if !mayMissFiles(t) {
			continue
		}
		if s.stopping() || ctx.Err() != nil {
			return
		}
		n, ok := s.missingFiles(ctx, t)
		if !ok {
			continue
		}
		checked++
		if n > 0 {
			missing = append(missing, missingTorrent{hash: t.InfoHash, name: t.Name, files: n})
		}
	}
	s.logger.Debug("missing files checked", "torrents", checked, "with_missing_files", len(missing))
	if len(missing) == 0 {
		return
	}
	if checked >= minMountCheck && 2*len(missing) > checked {
		s.logger.Warn("files are missing from most of the completed torrents, probably a volume that is not mounted; none is downloaded again",
			"dir", s.dir, "torrents", checked, "with_missing_files", len(missing))
		return
	}
	for _, m := range missing {
		s.logger.Info("downloading missing files again", "hash", m.hash, "name", m.name, "missing_files", m.files)
		if err := s.Redownload(ctx, m.hash); err != nil {
			if errors.Is(err, ErrShuttingDown) {
				return
			}
			s.logger.Warn("download missing files again", "hash", m.hash, "name", m.name, "err", err)
		}
	}
}

// checkRoot checks that the download root is there and can be read, by its
// path: the open root would still lead to a directory that was unmounted or
// replaced since.
func (s *Service) checkRoot() error {
	fi, err := os.Stat(s.dir)
	if err != nil {
		return fmt.Errorf("check the download root: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("the download root %s is not a directory", s.dir)
	}
	f, err := os.Open(s.dir)
	if err != nil {
		return fmt.Errorf("open the download root: %w", err)
	}
	_, err = f.Readdirnames(1)
	cerr := f.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read the download root: %w", err)
	}
	if cerr != nil {
		return fmt.Errorf("close the download root: %w", cerr)
	}
	return nil
}

// mayMissFiles reports whether the files of t are checked: it completed, or
// the engine found its files missing when it was restored. One that
// downloads, or waits to, gets its files anyway.
func mayMissFiles(t Torrent) bool {
	switch t.State {
	case engine.StateMetadata, engine.StateDownloading, engine.StateQueued:
		return false
	}
	return !t.CompletedAt.IsZero() ||
		t.State == engine.StateError && strings.HasPrefix(t.Error, engine.ErrFilesMissing.Error())
}

// missingFiles counts the selected files of t that are not under its save
// directory with their full size; empty files are not checked, as the
// storage may never create them. It reports false if t could not be checked:
// it has no files to check, e.g. it was not restored or is gone since, or a
// file could not be looked at.
func (s *Service) missingFiles(ctx context.Context, t Torrent) (int, bool) {
	files, err := s.Files(ctx, t.InfoHash)
	if err != nil {
		if !errors.Is(err, engine.ErrNotFound) && !errors.Is(err, ErrShuttingDown) && !errors.Is(err, engine.ErrUnavailable) {
			s.logger.Warn("list the files to check", "hash", t.InfoHash, "name", t.Name, "err", err)
		}
		return 0, false
	}
	n, checked := 0, false
	for _, f := range files {
		if !f.Selected || f.Size == 0 {
			continue
		}
		checked = true
		fi, err := s.root.Stat(filepath.FromSlash(path.Join(t.Dir, f.Path)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			n++
		case err != nil:
			s.logger.Warn("check a file of the torrent", "hash", t.InfoHash, "name", t.Name, "file", f.Path, "err", err)
			return 0, false
		case !fi.Mode().IsRegular() || fi.Size() < f.Size:
			n++
		}
	}
	return n, checked
}
