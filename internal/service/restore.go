package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/store"
)

// ErrNotRestored means a saved torrent could not be put back in the engine at
// startup, e.g. because its metainfo is damaged or its save directory is no
// longer valid. The service reports such a torrent in engine.StateError with
// the reason; only Remove works on it. Test for it with errors.Is.
var ErrNotRestored = errors.New("torrent could not be restored")

// restore puts the saved torrents back in the engine, in their order in the
// queue, before the poll loop starts. A torrent that cannot be restored is
// kept in StateError and the others go on. Only a failure to read the store
// is returned.
func (s *Service) restore(ctx context.Context) error {
	rows, err := s.store.ListTorrents(ctx)
	if err != nil {
		return fmt.Errorf("read the saved torrents: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	active, failed := 0, 0
	for _, row := range rows {
		if err := s.restoreLocked(ctx, row, &active); err != nil {
			failed++
			s.notRestoredLocked(ctx, row, err)
		}
	}
	s.logger.Info("torrents restored", "count", len(rows)-failed, "queued", len(s.queue), "failed", failed)
	return nil
}

// restoreLocked puts one saved torrent back in the engine, from its metainfo
// if it is saved, so that no peer is needed for the metadata, and otherwise
// from its magnet link. A paused torrent stays paused and a completed one
// seeds, unless the engine finds its files missing. The others take the free
// download slots in their order and queue after that; active counts the
// slots taken so far. The caller holds s.mu.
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
	req := engine.AddRequest{
		Magnet:   row.Magnet,
		SavePath: filepath.Join(s.dir, rel),
		// A completed torrent seeds at once and takes no slot; the others
		// wait paused until one is found for them below.
		Paused:    row.Paused || !completed,
		AddedAt:   row.AddedAt,
		Completed: completed,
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

	ent := &entry{
		dir:       slashDir(rel),
		paused:    row.Paused,
		hasMeta:   row.HasMetaInfo,
		completed: completed,
		lastErr:   row.LastError,
	}
	s.torrents[row.InfoHash] = ent
	if row.Paused || completed {
		return nil
	}
	// The engine may have every piece although the completion was not saved
	// yet: such a torrent seeds and takes no slot either.
	takesSlot := !complete(st)
	if takesSlot && *active >= s.maxActive {
		s.queueLocked(row.InfoHash, st.Name)
		return nil
	}
	if err := s.eng.Resume(ctx, row.InfoHash); err != nil {
		// It is paused in the engine, so the queue can try again.
		s.logger.Warn("start restored torrent", "hash", row.InfoHash, "err", err)
		s.queueLocked(row.InfoHash, st.Name)
		return nil
	}
	if takesSlot {
		*active++
	}
	return nil
}

// queueLocked puts a torrent that is paused in the engine at the end of the
// queue. The caller holds s.mu.
func (s *Service) queueLocked(hash engine.InfoHash, name string) {
	s.torrents[hash].queued = true
	s.queue = append(s.queue, hash)
	s.logger.Info("torrent queued", "hash", hash, "name", name, "position", len(s.queue))
}

// notRestoredLocked keeps a saved torrent that could not be restored: the
// service reports it in StateError with the reason, which is also saved as
// its last error. The caller holds s.mu.
func (s *Service) notRestoredLocked(ctx context.Context, row store.Torrent, err error) {
	reason := fmt.Errorf("%w: %w", ErrNotRestored, err).Error()
	s.logger.Error("torrent not restored", "hash", row.InfoHash, "name", row.Name, "err", err)
	ent := &entry{
		dir:     row.SavePath,
		lastErr: row.LastError,
		broken: &engine.Status{
			InfoHash: row.InfoHash,
			Name:     row.Name,
			State:    engine.StateError,
			AddedAt:  row.AddedAt,
			Error:    reason,
		},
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
