package service

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/store"
)

// ErrNotRestored means a saved torrent could not be put back in the engine at
// startup, e.g. because its metainfo is damaged or its save directory is no
// longer valid. The service reports such a torrent in engine.StateError with
// the reason; only Remove works on it. Test for it with errors.Is.
var ErrNotRestored = errors.New("torrent could not be restored")

// ErrRemovePending means a removed torrent is out of the engine, but its
// saved row could not be deleted yet. The service reports such a torrent in
// engine.StateError with the reason and deletes the row later, at the latest
// at the next start; only Remove works on it. Test for it with errors.Is.
var ErrRemovePending = errors.New("removal not finished")

// errWaiting is the reason of a saved torrent that waits for the torrent
// client, which was not available when its turn came at startup; see
// waitLocked. It is not saved: it passes.
var errWaiting = errors.New("the torrent client was not available at startup, trying again")

// restore puts the saved torrents back in the engine, in their order in the
// queue, before the poll loop starts. A torrent that cannot be restored is
// kept in StateError and the others go on; the removal of a torrent the user
// removed is finished instead. If the torrent client becomes unavailable
// meanwhile, the torrents left wait, and the poll loop goes on with them.
// Only a failure to read the store is returned.
func (s *Service) restore(ctx context.Context) error {
	rows, err := s.store.ListTorrents(ctx)
	if err != nil {
		return fmt.Errorf("read the saved torrents: %w", err)
	}
	s.lock()
	s.restoreSpaceLocked(rows)
	s.unlock()
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.restoreRowsLocked(ctx, rows)
	return nil
}

// restoreWaitingLocked goes on with a restore that the torrent client did not
// let end, once it is available again. The rows are read again, as Move may
// have changed their order.
func (s *Service) restoreWaitingLocked(ctx context.Context) {
	if !s.restoring || !s.eng.Available() {
		return
	}
	rows, err := s.store.ListTorrents(ctx)
	if err != nil {
		s.logger.Warn("read the saved torrents", "err", err)
		return
	}
	s.restoreRowsLocked(ctx, rows)
}

// restoreRowsLocked restores the torrents of rows that the service does not
// have yet, or that wait. Then it tells an engine that keeps its torrents
// itself that these were all. It sets restoring if the torrent client did not
// let it end. It takes mu for one torrent at a time, so Get and List do not
// wait for all of them.
func (s *Service) restoreRowsLocked(ctx context.Context, rows []store.Torrent) {
	rows = slices.DeleteFunc(rows, func(row store.Torrent) bool {
		ent, ok := s.torrents[row.InfoHash]
		return ok && !ent.waiting
	})
	s.restoring = true
	s.endSavedSpacePausesLocked(ctx, rows)
	active, err := s.activeLocked(ctx)
	if err != nil {
		s.waitLocked(rows, err)
		return
	}
	restored, failed, removed := 0, 0, 0
	for i, row := range rows {
		s.mu.Lock()
		if row.Removing {
			err = s.finishRemovalLocked(ctx, row)
		} else {
			err = s.restoreLocked(ctx, row, &active)
		}
		// What passes is not an error of the torrent.
		waits := err != nil && (errors.Is(err, engine.ErrUnavailable) || ctx.Err() != nil)
		if err != nil && !waits {
			failed++
			s.notRestoredLocked(ctx, row, err)
		}
		s.mu.Unlock()
		switch {
		case waits:
			s.waitLocked(rows[i:], err)
			return
		case err != nil:
		case row.Removing:
			removed++
		default:
			restored++
		}
	}
	if len(rows) > 0 || len(s.torrents) == 0 {
		s.logger.Info("torrents restored", "count", restored, "queued", len(s.queue), "failed", failed,
			"removed", removed, "low_disk_space", s.lowSpace.Load())
	}
	if r, ok := s.eng.(engine.Reconciler); ok {
		if err := r.Restored(ctx); err != nil {
			s.logger.Warn("end the restore in the torrent client", "err", err)
			if errors.Is(err, engine.ErrUnavailable) {
				return
			}
		}
	}
	s.restoring = false
}

// waitLocked keeps the torrents of rows for when the torrent client is
// available again: until then they are reported in StateError, and nothing of
// that is saved. err is why it is not. It takes mu.
func (s *Service) waitLocked(rows []store.Torrent, err error) {
	s.logger.Warn("the torrent client is not available, the saved torrents left are restored once it is",
		"waiting", len(rows), "err", err)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range rows {
		ent := savedEntry(row)
		ent.waiting = true
		what := ErrNotRestored
		if row.Removing {
			what = ErrRemovePending
		}
		ent.broken = &engine.Status{
			InfoHash: row.InfoHash,
			Name:     row.Name,
			State:    engine.StateError,
			AddedAt:  row.AddedAt,
			Error:    fmt.Errorf("%w: %w", what, errWaiting).Error(),
		}
		s.torrents[row.InfoHash] = ent
	}
}

// finishRemovalLocked finishes the removal of a saved torrent that the user
// removed before the daemon stopped: it is not put back in the engine, its
// files are deleted if the user asked for that, and its row is deleted. A
// torrent client that keeps its torrents itself may still have it, so it is
// taken out there. If the row cannot be deleted, the poll loop tries again.
// The only error it returns is that the torrent client is not available, or
// ctx is done: the row stays then. The caller holds mu too.
func (s *Service) finishRemovalLocked(ctx context.Context, row store.Torrent) error {
	_, keeps := s.eng.(engine.Reconciler)
	if keeps || (row.DeleteFiles && row.HasMetaInfo) {
		if err := s.takeOutLocked(ctx, row); errors.Is(err, engine.ErrUnavailable) || ctx.Err() != nil {
			return cmp.Or(err, ctx.Err())
		} else if err != nil {
			s.logger.Warn("take a removed torrent out of the engine", "hash", row.InfoHash, "name", row.Name,
				"delete_files", row.DeleteFiles, "err", err)
		}
	}
	delete(s.torrents, row.InfoHash)
	if err := s.store.DeleteTorrent(ctx, row.InfoHash); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.removePendingLocked(row.InfoHash, savedEntry(row), engine.Status{Name: row.Name, AddedAt: row.AddedAt}, err)
		return nil
	}
	s.logger.Info("removal finished", "hash", row.InfoHash, "name", row.Name)
	return nil
}

// takeOutLocked takes a removed torrent out of the engine, with its files if
// the user asked for that, which the engine may not have done before the
// daemon stopped. Only the engine knows the files, so the torrent goes into
// it paused, from its saved metainfo, and out again; the save directory is
// checked first, as Remove checks it. Without metainfo the files are known
// only to a torrent client that kept the torrent.
func (s *Service) takeOutLocked(ctx context.Context, row store.Torrent) error {
	rel, err := cleanDir(row.SavePath)
	if err != nil {
		return err
	}
	if _, err := s.checkDir(rel); err != nil {
		return err
	}
	req := engine.AddRequest{
		Magnet:   row.Magnet,
		SavePath: filepath.Join(s.dir, rel),
		Paused:   true,
		AddedAt:  row.AddedAt,
	}
	if row.HasMetaInfo {
		full, err := s.store.GetTorrent(ctx, row.InfoHash)
		if err != nil {
			return fmt.Errorf("read the saved metainfo: %w", err)
		}
		req.Magnet, req.Torrent = "", full.MetaInfo
	}
	st, err := s.eng.Add(ctx, req)
	if errors.Is(err, engine.ErrAlreadyExists) {
		// From a try that ended between the two; if not, Remove fails.
		st.InfoHash, err = row.InfoHash, nil
	}
	if err != nil {
		return fmt.Errorf("add to the engine: %w", err)
	}
	if st.InfoHash != row.InfoHash {
		err := fmt.Errorf("the saved metainfo is of another torrent, %s", st.InfoHash)
		if rerr := s.eng.Remove(ctx, st.InfoHash, false); rerr != nil {
			err = errors.Join(err, fmt.Errorf("take it out of the engine: %w", rerr))
		}
		return err
	}
	if err := s.eng.Remove(ctx, row.InfoHash, row.DeleteFiles); err != nil {
		return fmt.Errorf("remove torrent: %w", err)
	}
	return nil
}

// restoreLocked puts one saved torrent back in the engine, from its metainfo
// if it is saved, so that no peer is needed for the metadata, and otherwise
// from its magnet link. A torrent paused by the user or by the service stays
// paused and a completed one seeds, unless the engine finds its files
// missing. The others take the free
// download slots in their order and queue after that, all of them while the
// free space guard is on; active counts the slots taken so far. The caller holds mu too.
func (s *Service) restoreLocked(ctx context.Context, row store.Torrent, active *int) error {
	// The directory is checked as in Add: it may have been replaced by a
	// symbolic link or a file since.
	rel, err := cleanDir(row.SavePath)
	if err != nil {
		return err
	}
	if err := s.makeDir(rel); err != nil {
		return err
	}
	completed := !row.CompletedAt.IsZero()
	stopped := row.Paused || row.PauseReason != ""
	req := engine.AddRequest{
		Magnet:   row.Magnet,
		SavePath: filepath.Join(s.dir, rel),
		// A completed torrent seeds at once and takes no slot; the others
		// wait paused until one is found for them below.
		Paused:    stopped || !completed,
		AddedAt:   row.AddedAt,
		Completed: completed,
		// Skipped before anything starts; the check of a completed torrent
		// looks only at the selected files.
		SkipFiles: row.SkipFiles,
	}
	if row.HasMetaInfo {
		// ListTorrents leaves the metainfo out, so only one is in memory at
		// a time.
		full, err := s.store.GetTorrent(ctx, row.InfoHash)
		if err != nil {
			return fmt.Errorf("read the saved metainfo: %w", err)
		}
		req.Magnet, req.Torrent = "", full.MetaInfo
	}
	st, err := s.eng.Add(ctx, req)
	if err != nil {
		return fmt.Errorf("add to the engine: %w", err)
	}
	if st.InfoHash != row.InfoHash {
		err := fmt.Errorf("the saved metainfo is of another torrent, %s", st.InfoHash)
		if rerr := s.eng.Remove(ctx, st.InfoHash, false); rerr != nil {
			err = errors.Join(err, fmt.Errorf("take it out of the engine: %w", rerr))
		}
		return err
	}

	ent := savedEntry(row)
	ent.dir = slashDir(rel)
	ent.hasMeta = row.HasMetaInfo
	// The engine's first reading is the base of the count.
	ent.engUploaded = st.BytesUploaded
	// A torrent client that kept the torrent may have uploaded while the
	// daemon did not run.
	ent.uploaded = max(ent.uploaded, st.BytesUploaded)
	s.torrents[row.InfoHash] = ent
	if stopped || completed || st.State == engine.StateError {
		return nil
	}
	// The engine may have every piece although the completion was not saved
	// yet: such a torrent seeds and takes no slot either.
	takesSlot := !complete(st)
	if takesSlot && (*active >= s.settings.MaxActiveDownloads || s.lowSpace.Load()) {
		s.queueLocked(row.InfoHash, st.Name)
		return nil
	}
	if err := s.eng.Resume(ctx, row.InfoHash); err != nil {
		// It is paused in the engine, so the queue can try again.
		s.logger.Warn("start restored torrent", "hash", row.InfoHash, "err", err)
		s.queueLocked(row.InfoHash, st.Name)
		return nil
	}
	ent.downloading = takesSlot
	if takesSlot {
		*active++
	}
	return nil
}

// savedEntry returns the entry of a saved torrent with what the store keeps
// of it: the place in the order, the pause and its reason, the completion,
// the last error, the uploaded bytes, the exemption from the seed limits and
// the skipped files.
func savedEntry(row store.Torrent) *entry {
	return &entry{
		dir:         row.SavePath,
		queuePos:    row.QueuePos,
		paused:      row.Paused,
		completedAt: row.CompletedAt,
		lastErr:     row.LastError,
		uploaded:    row.UploadedBytes,
		uploadSaved: row.UploadedBytes,
		pauseReason: PauseReason(row.PauseReason),
		seedExempt:  row.SeedLimitExempt,
		skipFiles:   row.SkipFiles,
	}
}

// queueLocked puts a torrent that is paused in the engine in the queue, at
// its place by QueuePos. The caller holds mu too.
func (s *Service) queueLocked(hash engine.InfoHash, name string) {
	s.torrents[hash].queued = true
	at, _ := slices.BinarySearchFunc(s.queue, hash, s.compareQueuePos)
	s.queue = slices.Insert(s.queue, at, hash)
	s.logger.Info("torrent queued", "hash", hash, "name", name, "position", at+1, "waiting", len(s.queue))
}

// compareQueuePos orders torrents by QueuePos, and those with the same one,
// after a removal, by info hash, as List does.
func (s *Service) compareQueuePos(a, b engine.InfoHash) int {
	return cmp.Or(cmp.Compare(s.torrents[a].queuePos, s.torrents[b].queuePos), bytes.Compare(a[:], b[:]))
}

// notRestoredLocked keeps a saved torrent that could not be restored: the
// service reports it in StateError with the reason, which is also saved as
// its last error. The caller holds mu too.
func (s *Service) notRestoredLocked(ctx context.Context, row store.Torrent, err error) {
	reason := fmt.Errorf("%w: %w", ErrNotRestored, err).Error()
	s.logger.Error("torrent not restored", "hash", row.InfoHash, "name", row.Name, "err", err)
	ent := savedEntry(row)
	ent.broken = &engine.Status{
		InfoHash: row.InfoHash,
		Name:     row.Name,
		State:    engine.StateError,
		AddedAt:  row.AddedAt,
		Error:    reason,
	}
	s.torrents[row.InfoHash] = ent
	if reason == row.LastError {
		return
	}
	if err := s.store.SetError(ctx, row.InfoHash, reason); err != nil {
		s.logger.Warn("save torrent error", "hash", row.InfoHash, "err", err)
		return
	}
	ent.lastErr = reason
}
