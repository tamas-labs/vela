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

// restore puts the saved torrents back in the engine, in their order in the
// queue, before the poll loop starts. A torrent that cannot be restored is
// kept in StateError and the others go on; the removal of a torrent the user
// removed is finished instead. Only a failure to read the store is returned.
func (s *Service) restore(ctx context.Context) error {
	rows, err := s.store.ListTorrents(ctx)
	if err != nil {
		return fmt.Errorf("read the saved torrents: %w", err)
	}
	s.lock()
	defer s.unlock()
	s.restoreSpaceLocked(ctx, rows)
	active, restored, failed := 0, 0, 0
	for _, row := range rows {
		if row.Removing {
			s.finishRemovalLocked(ctx, row)
			continue
		}
		if err := s.restoreLocked(ctx, row, &active); err != nil {
			failed++
			s.notRestoredLocked(ctx, row, err)
			continue
		}
		restored++
	}
	s.logger.Info("torrents restored", "count", restored, "queued", len(s.queue), "failed", failed,
		"removed", len(rows)-restored-failed, "low_disk_space", s.lowSpace.Load())
	return nil
}

// finishRemovalLocked finishes the removal of a saved torrent that the user
// removed before the daemon stopped: it is not put back in the engine, its
// files are deleted if the user asked for that, and its row is deleted. If
// the row cannot be deleted, the poll loop tries again. The caller holds
// mu too.
func (s *Service) finishRemovalLocked(ctx context.Context, row store.Torrent) {
	if row.DeleteFiles {
		if err := s.deleteFilesLocked(ctx, row); err != nil {
			s.logger.Warn("delete the files of a removed torrent", "hash", row.InfoHash, "name", row.Name, "err", err)
		}
	}
	if err := s.store.DeleteTorrent(ctx, row.InfoHash); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.removePendingLocked(row.InfoHash, savedEntry(row), engine.Status{Name: row.Name, AddedAt: row.AddedAt}, err)
		return
	}
	s.logger.Info("removal finished", "hash", row.InfoHash, "name", row.Name)
}

// deleteFilesLocked deletes the files of a removed torrent, which the engine
// may not have done before the daemon stopped. Only the engine knows the
// files, so the torrent goes into it paused, from its saved metainfo, and
// out again with its files; the save directory is checked first, as Remove
// checks it. Without metainfo the files are not known and stay.
func (s *Service) deleteFilesLocked(ctx context.Context, row store.Torrent) error {
	if !row.HasMetaInfo {
		return nil
	}
	rel, err := cleanDir(row.SavePath)
	if err != nil {
		return err
	}
	if _, err := s.checkDir(rel); err != nil {
		return err
	}
	full, err := s.store.GetTorrent(ctx, row.InfoHash)
	if err != nil {
		return fmt.Errorf("read the saved metainfo: %w", err)
	}
	st, err := s.eng.Add(ctx, engine.AddRequest{
		Torrent:  full.MetaInfo,
		SavePath: filepath.Join(s.dir, rel),
		Paused:   true,
		AddedAt:  row.AddedAt,
	})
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
	if err := s.eng.Remove(ctx, row.InfoHash, true); err != nil {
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
	s.torrents[row.InfoHash] = ent
	if stopped || completed {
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
