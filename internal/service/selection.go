package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

// SetFileSelection sets which files of a torrent are downloaded: those at
// the indexes of selected, in the order of Files, and no others. The
// selection is saved first, so it holds after a restart; if the engine then
// fails, what was saved is put back. A skipped file keeps what is already
// downloaded of it; see engine.Engine.SetFileSelection.
//
// Selecting a file that is not complete takes a completed torrent back to
// downloading: its completion time is cleared, otherwise the next start
// would find the file missing, and it gets a download slot through the
// queue, as Redownload does. A torrent the user or a seed limit paused stays
// paused.
//
// It returns an error matching engine.ErrInvalidInput for an empty list, a
// repeated index or one out of range, engine.ErrMetadataPending while a
// magnet link waits for its metadata, engine.ErrNotFound for an unknown
// torrent, and one matching ErrNotRestored for a torrent that could not be
// restored.
func (s *Service) SetFileSelection(ctx context.Context, hash engine.InfoHash, selected []int) error {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	s.lock()
	defer s.unlock()
	ent, err := s.runningLocked(hash)
	if err != nil {
		return err
	}
	files, err := s.eng.Files(ctx, hash)
	if err != nil {
		return fmt.Errorf("select files: %w", err)
	}
	if len(files) == 0 {
		return fmt.Errorf("select the files of %s: %w", hash, engine.ErrMetadataPending)
	}
	skip, err := skipList(len(files), selected)
	if err != nil {
		return err
	}
	// A completed torrent that gets a file to download is not complete any
	// more.
	reopened := false
	if !ent.completedAt.IsZero() {
		for _, i := range selected {
			if files[i].BytesCompleted < files[i].Size {
				reopened = true
				break
			}
		}
	}

	oldSkip, completedAt := ent.skipFiles, ent.completedAt
	if err := s.store.SetSkipFiles(ctx, hash, skip); err != nil {
		return fmt.Errorf("save the file selection: %w", err)
	}
	// fail puts back what was saved.
	fail := func(err error) error {
		uctx := context.WithoutCancel(ctx)
		if uerr := s.store.SetSkipFiles(uctx, hash, oldSkip); uerr != nil {
			err = errors.Join(err, fmt.Errorf("undo: %w", uerr))
		}
		if reopened {
			if uerr := s.store.SetCompleted(uctx, hash, completedAt); uerr != nil {
				err = errors.Join(err, fmt.Errorf("undo: %w", uerr))
			}
		}
		return err
	}
	if reopened {
		if err := s.store.SetCompleted(ctx, hash, time.Time{}); err != nil {
			return fail(fmt.Errorf("save the completion time: %w", err))
		}
	}
	if err := s.eng.SetFileSelection(ctx, hash, skip); err != nil {
		return fail(fmt.Errorf("select files: %w", err))
	}
	ent.skipFiles = skip
	s.logger.Info("file selection changed", "hash", hash, "selected", len(selected), "files", len(files))
	if !reopened {
		return nil
	}
	ent.completedAt = time.Time{}
	s.logger.Info("torrent downloads again: a file it lacks was selected", "hash", hash)
	s.takeSlotLocked(ctx, hash, ent)
	return nil
}

// skipList returns the indexes of n files that selected leaves out, in
// ascending order; nil if it selects every file. An empty selected, a
// repeated index or one out of range is an error matching
// engine.ErrInvalidInput.
func skipList(n int, selected []int) ([]int, error) {
	if len(selected) == 0 {
		return nil, fmt.Errorf("%w: select at least one file", engine.ErrInvalidInput)
	}
	marks := make([]bool, n)
	for _, i := range selected {
		switch {
		case i < 0 || i >= n:
			return nil, fmt.Errorf("%w: file index %d is out of range: the torrent has %d files", engine.ErrInvalidInput, i, n)
		case marks[i]:
			return nil, fmt.Errorf("%w: file index %d is given more than once", engine.ErrInvalidInput, i)
		}
		marks[i] = true
	}
	var skip []int
	for i, sel := range marks {
		if !sel {
			skip = append(skip, i)
		}
	}
	return skip, nil
}

// takeSlotLocked gives a running torrent that downloads again a download
// slot, or queues it if every slot is taken or the free space guard is on. A paused or queued torrent
// waits for its turn as it is. A failure to queue it is logged: the
// download then goes over the limit until it ends. The caller holds mu too.
func (s *Service) takeSlotLocked(ctx context.Context, hash engine.InfoHash, ent *entry) {
	if ent.stopped() || ent.queued || ent.downloading {
		return
	}
	st, err := s.eng.Get(ctx, hash)
	if err != nil || !isDownloading(st.State) {
		return
	}
	active, err := s.activeLocked(ctx)
	if err != nil {
		s.logger.Warn("download queue", "err", err)
		ent.downloading = true
		return
	}
	if active < s.settings.MaxActiveDownloads && !s.lowSpace.Load() {
		ent.downloading = true
		return
	}
	if err := s.eng.Pause(ctx, hash); err != nil {
		s.logger.Warn("queue the torrent to download again", "hash", hash, "err", err)
		ent.downloading = true
		return
	}
	s.queueLocked(hash, st.Name)
}
