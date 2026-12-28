package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/store"
)

// Pause stops a torrent until Resume. A queued torrent leaves the queue; a
// downloading one frees its slot for the next in the queue. The pause is
// saved first, so it holds after a restart; if the engine then fails, the
// saved flag is put back. Pausing a paused torrent is not an error. It
// returns an error matching engine.ErrNotFound for an unknown torrent, and
// one matching ErrNotRestored for a torrent that could not be restored.
func (s *Service) Pause(ctx context.Context, hash engine.InfoHash) error {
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
	if err := s.savePaused(ctx, hash, true); err != nil {
		return err
	}
	if ent.queued {
		// The engine holds it paused already.
		s.dequeueLocked(hash)
		ent.queued, ent.paused = false, true
		return nil
	}
	if err := s.eng.Pause(ctx, hash); err != nil {
		return s.undoPaused(ctx, hash, ent.paused, fmt.Errorf("pause torrent: %w", err))
	}
	ent.paused = true
	s.startQueuedLocked(ctx)
	return nil
}

// Resume restarts a paused torrent, or a torrent stopped by an error. A
// complete torrent goes back to seeding at once; one that still has data to
// download is queued if MaxActiveDownloads torrents are already downloading.
// A torrent that a seed limit paused seeds without the seed limits from then
// on, after a restart too. While the free space guard is on, one with data
// to download is queued, also one the guard paused. The end of the pause is saved first; if the
// engine then fails, what was saved is put back. Resuming a running or
// queued torrent is not an error. It returns an error matching
// engine.ErrNotFound for an unknown torrent, and one matching
// ErrNotRestored for a torrent that could not be restored.
func (s *Service) Resume(ctx context.Context, hash engine.InfoHash) error {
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
	if ent.queued {
		return nil
	}
	st, err := s.eng.Get(ctx, hash)
	if err != nil {
		return fmt.Errorf("resume torrent: %w", err)
	}
	wasPaused := ent.paused
	// reason is the service's pause, which Resume ends too.
	reason := ent.pauseReason
	seedLimited := reason == PauseSeedLimit
	if !wasPaused && reason == "" && st.State != engine.StateError {
		return nil
	}
	if wasPaused {
		if err := s.savePaused(ctx, hash, false); err != nil {
			return err
		}
	}
	if reason != "" {
		if err := s.savePauseReason(ctx, hash, "", seedLimited || ent.seedExempt); err != nil {
			if wasPaused {
				return s.undoPaused(ctx, hash, true, err)
			}
			return err
		}
	}
	// fail puts back what was saved above.
	fail := func(err error) error {
		if reason != "" {
			if uerr := s.savePauseReason(context.WithoutCancel(ctx), hash, reason, ent.seedExempt); uerr != nil {
				err = errors.Join(err, fmt.Errorf("undo: %w", uerr))
			}
		}
		if !wasPaused {
			return err
		}
		return s.undoPaused(ctx, hash, true, err)
	}
	// resumed notes what was saved above.
	resumed := func() {
		ent.paused, ent.pauseReason = false, ""
		if seedLimited {
			ent.seedExempt = true
		}
	}

	if !complete(st) {
		active, err := s.activeLocked(ctx)
		if err != nil {
			return fail(err)
		}
		if active >= s.settings.MaxActiveDownloads || s.lowSpace.Load() {
			if !wasPaused && reason == "" {
				// Stopped by an error: hold it in the engine until its turn.
				if err := s.eng.Pause(ctx, hash); err != nil {
					return fail(fmt.Errorf("queue torrent: %w", err))
				}
			}
			resumed()
			s.queueLocked(hash, st.Name)
			s.clearErrorLocked(ctx, hash, ent)
			return nil
		}
	}
	if err := s.eng.Resume(ctx, hash); err != nil {
		return fail(fmt.Errorf("resume torrent: %w", err))
	}
	resumed()
	if seedLimited {
		s.logger.Info("torrent resumed after a seed limit, it seeds without the seed limits", "hash", hash, "name", st.Name)
	}
	ent.downloading = !complete(st)
	s.clearErrorLocked(ctx, hash, ent)
	return nil
}

// Move puts a torrent at place pos of the order of the torrents (QueuePos),
// from 1: the others from pos on move one place down, and every torrent is
// numbered again without gaps; a pos past the last place puts it last. The
// queue starts the torrents in this order, so a queued torrent moved to the
// front starts at the next free slot. A running download is not stopped.
// It returns an error matching engine.ErrInvalidInput for a pos less than
// 1, engine.ErrNotFound for an unknown torrent, and one matching
// ErrNotRestored for a torrent that could not be restored.
func (s *Service) Move(ctx context.Context, hash engine.InfoHash, pos int64) error {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	if pos < 1 {
		return fmt.Errorf("%w: queue position %d is less than 1", engine.ErrInvalidInput, pos)
	}
	s.lock()
	defer s.unlock()
	if _, err := s.runningLocked(hash); err != nil {
		return err
	}
	order, err := s.store.MoveTorrent(ctx, hash, pos)
	if errors.Is(err, store.ErrNotFound) {
		err = fmt.Errorf("%w: %w", engine.ErrNotFound, err)
	}
	if err != nil {
		return fmt.Errorf("move torrent: %w", err)
	}
	for i, h := range order {
		if ent, ok := s.torrents[h]; ok {
			ent.queuePos = int64(i + 1)
		}
	}
	slices.SortFunc(s.queue, s.compareQueuePos)
	s.logger.Info("torrent moved", "hash", hash, "position", s.torrents[hash].queuePos)
	return nil
}

// Redownload checks every piece of a torrent on the disk again and
// downloads the missing and damaged ones, e.g. after files of a completed
// torrent were deleted; see engine.Engine.Verify. It works on a torrent in
// StateError and on a seeding one alike, and returns before the check ends.
//
// The saved completion time and last error are cleared first: with the
// completion time kept, a restart before the download ends would find the
// files missing and stop the torrent again. If the engine then fails, both
// are put back. The torrent gets a download slot through the queue: it waits
// if MaxActiveDownloads torrents are already downloading, or while the free
// space guard is on. A torrent the user, a seed limit or the guard paused
// stays paused, and a queued one stays queued; the check runs either way. It returns an error matching engine.ErrNotFound
// for an unknown torrent, and one matching ErrNotRestored for a torrent that
// could not be restored.
func (s *Service) Redownload(ctx context.Context, hash engine.InfoHash) error {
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
	completedAt, lastErr := ent.completedAt, ent.lastErr
	if err := s.saveRedownload(ctx, hash, time.Time{}, ""); err != nil {
		return err
	}
	ent.completedAt, ent.lastErr = time.Time{}, ""
	// fail puts back what was saved before.
	fail := func(err error) error {
		ent.completedAt, ent.lastErr = completedAt, lastErr
		if uerr := s.saveRedownload(context.WithoutCancel(ctx), hash, completedAt, lastErr); uerr != nil {
			return errors.Join(err, fmt.Errorf("undo: %w", uerr))
		}
		return err
	}

	running := !ent.stopped() && !ent.queued
	queue := false
	if running {
		active, err := s.activeLocked(ctx)
		if err != nil {
			return fail(err)
		}
		if ent.downloading {
			// It holds its slot already.
			active--
		}
		queue = active >= s.settings.MaxActiveDownloads || s.lowSpace.Load()
	}
	if err := s.eng.Verify(ctx, hash); err != nil {
		return fail(fmt.Errorf("check torrent: %w", err))
	}
	if !running {
		return nil
	}
	if queue {
		if err := s.eng.Pause(ctx, hash); err != nil {
			// The check runs; the download goes over the limit until it ends.
			s.logger.Warn("queue the torrent to download again", "hash", hash, "err", err)
			ent.downloading = true
			return nil
		}
		st, _ := s.eng.Get(ctx, hash)
		s.queueLocked(hash, st.Name)
		return nil
	}
	// Until the check ends the torrent counts as downloading.
	ent.downloading = true
	return nil
}

// saveRedownload saves the completion time and the last error of a torrent
// that is downloaded again, or puts them back.
func (s *Service) saveRedownload(ctx context.Context, hash engine.InfoHash, completedAt time.Time, lastErr string) error {
	if err := s.store.SetCompleted(ctx, hash, completedAt); err != nil {
		return fmt.Errorf("save the completion time: %w", err)
	}
	if err := s.store.SetError(ctx, hash, lastErr); err != nil {
		return fmt.Errorf("save the last error: %w", err)
	}
	return nil
}

// clearErrorLocked clears the saved last error of a torrent that was resumed,
// so it is not reported once the torrent runs again. The resume has
// succeeded by then, so a failure is only logged.
func (s *Service) clearErrorLocked(ctx context.Context, hash engine.InfoHash, ent *entry) {
	if ent.lastErr == "" {
		return
	}
	if err := s.store.SetError(ctx, hash, ""); err != nil {
		s.logger.Warn("clear torrent error", "hash", hash, "err", err)
		return
	}
	ent.lastErr = ""
}

// savePaused saves whether the user paused the torrent.
func (s *Service) savePaused(ctx context.Context, hash engine.InfoHash, paused bool) error {
	if err := s.store.SetPaused(ctx, hash, paused); err != nil {
		return fmt.Errorf("save the pause: %w", err)
	}
	return nil
}

// savePauseReason saves why the service paused the torrent, and whether the
// seed limits skip it.
func (s *Service) savePauseReason(ctx context.Context, hash engine.InfoHash, reason PauseReason, seedExempt bool) error {
	if err := s.store.SetPauseReason(ctx, hash, string(reason), seedExempt); err != nil {
		return fmt.Errorf("save the reason of the pause: %w", err)
	}
	return nil
}

// undoPaused saves paused again after the engine failed with err, so the
// store matches the engine, and returns err with any error of the undo.
func (s *Service) undoPaused(ctx context.Context, hash engine.InfoHash, paused bool, err error) error {
	if uerr := s.savePaused(context.WithoutCancel(ctx), hash, paused); uerr != nil {
		return errors.Join(err, fmt.Errorf("undo: %w", uerr))
	}
	return err
}

// Remove takes the torrent out of the engine, and of the queue if it waits
// there; see engine.Engine.Remove for deleteFiles. Then it deletes the saved
// torrent, also when the engine did not know it. A freed slot goes to the
// next torrent in the queue.
//
// With deleteFiles the save directory is checked again first, as Add checks
// it: if a directory in it has become a symbolic link since, the engine
// would delete the torrent's files where the link points, so Remove fails
// with an error matching ErrInvalidPath and the torrent stays.
//
// The removal is saved before the engine is touched. If the saved torrent
// then cannot be deleted, Remove returns the error, and the torrent stays in
// StateError with ErrRemovePending until the poll loop deletes it; if the
// daemon stops before that, the next start finishes the removal instead of
// putting the torrent back.
func (s *Service) Remove(ctx context.Context, hash engine.InfoHash, deleteFiles bool) error {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	s.lock()
	defer s.unlock()
	ent, err := s.lookupLocked(hash)
	if err != nil {
		return err
	}
	if ent.waiting {
		// The engine would not find it, but the torrent client may have it.
		return fmt.Errorf("remove torrent: %s: %w: %w", hash, errWaiting, engine.ErrUnavailable)
	}
	if deleteFiles {
		if err := s.checkSaveDir(ent); err != nil {
			return fmt.Errorf("delete the files of %s: %w", hash, err)
		}
	}
	if err := s.store.SetRemoving(ctx, hash, true, deleteFiles); err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("save the removal: %w", err)
	}
	st := s.statusLocked(ctx, hash, ent)
	var engErr error
	if err := s.eng.Remove(ctx, hash, deleteFiles); err != nil && !errors.Is(err, engine.ErrNotFound) {
		err = fmt.Errorf("remove torrent: %w", err)
		if _, gerr := s.eng.Get(context.WithoutCancel(ctx), hash); !errors.Is(gerr, engine.ErrNotFound) {
			// Still in the engine: it stays, and so does its row.
			if uerr := s.store.SetRemoving(context.WithoutCancel(ctx), hash, false, false); uerr != nil && !errors.Is(uerr, store.ErrNotFound) {
				err = errors.Join(err, fmt.Errorf("undo: %w", uerr))
			}
			return err
		}
		// Out of the engine, though not all its files may be deleted: the
		// removal goes on, and the error is returned at the end.
		engErr = err
	}
	delete(s.torrents, hash)
	s.dequeueLocked(hash)
	err = s.store.DeleteTorrent(ctx, hash)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.removePendingLocked(hash, ent, st, err)
		err = fmt.Errorf("delete the saved torrent: %w; it is tried again", err)
	} else {
		err = nil
	}
	s.startQueuedLocked(ctx)
	return errors.Join(engErr, err)
}

// statusLocked returns the status of a torrent the service has, for the
// report of a removal that has not finished: the one of a torrent not in the
// engine, or the engine's.
func (s *Service) statusLocked(ctx context.Context, hash engine.InfoHash, ent *entry) engine.Status {
	if ent.broken != nil {
		return *ent.broken
	}
	st, err := s.eng.Get(ctx, hash)
	if err != nil {
		return engine.Status{InfoHash: hash}
	}
	return st
}

// removePendingLocked keeps a torrent that is out of the engine but whose
// saved row could not be deleted: it is reported in StateError with the
// reason, with what old knew of it, and the poll loop deletes the row. The
// caller holds mu too.
func (s *Service) removePendingLocked(hash engine.InfoHash, old *entry, st engine.Status, err error) {
	reason := fmt.Errorf("%w: %w", ErrRemovePending, err).Error()
	s.logger.Warn("removal not finished, trying again", "hash", hash, "name", st.Name, "err", err)
	s.torrents[hash] = &entry{
		dir:         old.dir,
		queuePos:    old.queuePos,
		paused:      old.paused,
		completedAt: old.completedAt,
		uploaded:    old.uploaded,
		removing:    true,
		broken: &engine.Status{
			InfoHash: hash,
			Name:     st.Name,
			State:    engine.StateError,
			AddedAt:  st.AddedAt,
			Error:    reason,
		},
	}
}

// finishRemovalsLocked deletes the saved rows of the removals that have not
// finished. A failure is logged when its reason changes, and tried again at
// the next poll. It takes mu only to change what Get and List report, not
// across the store calls.
func (s *Service) finishRemovalsLocked(ctx context.Context) {
	for hash, ent := range s.torrents {
		if !ent.removing {
			continue
		}
		if err := s.store.DeleteTorrent(ctx, hash); err != nil && !errors.Is(err, store.ErrNotFound) {
			if reason := fmt.Errorf("%w: %w", ErrRemovePending, err).Error(); reason != ent.broken.Error {
				s.mu.Lock()
				ent.broken.Error = reason
				s.mu.Unlock()
				s.logger.Warn("removal not finished, trying again", "hash", hash, "name", ent.broken.Name, "err", err)
			}
			continue
		}
		s.mu.Lock()
		delete(s.torrents, hash)
		s.mu.Unlock()
		s.logger.Info("removal finished", "hash", hash, "name", ent.broken.Name)
	}
}

// lookupLocked returns the entry of a torrent the service added.
func (s *Service) lookupLocked(hash engine.InfoHash) (*entry, error) {
	ent, ok := s.torrents[hash]
	if !ok {
		return nil, fmt.Errorf("%s: %w", hash, engine.ErrNotFound)
	}
	return ent, nil
}

// runningLocked returns the entry of a torrent that is in the engine: it
// fails for one that could not be restored or whose removal has not
// finished.
func (s *Service) runningLocked(hash engine.InfoHash) (*entry, error) {
	ent, err := s.lookupLocked(hash)
	if err != nil {
		return nil, err
	}
	switch {
	case ent.waiting:
		return nil, fmt.Errorf("%s: %w: %w", hash, errWaiting, engine.ErrUnavailable)
	case ent.removing:
		return nil, fmt.Errorf("%s: %w; only Remove works on it", hash, ErrRemovePending)
	case ent.broken != nil:
		return nil, fmt.Errorf("%s: %w; only Remove works on it", hash, ErrNotRestored)
	}
	return ent, nil
}

// dequeueLocked takes hash out of the queue.
func (s *Service) dequeueLocked(hash engine.InfoHash) {
	s.queue = slices.DeleteFunc(s.queue, func(h engine.InfoHash) bool { return h == hash })
}

// activeLocked counts the torrents that take a download slot: running (not
// queued, not paused by the user or the service) and in StateMetadata or
// StateDownloading. It asks the engine only about the torrents last seen downloading, as a
// download ends on its own but starts only through the service; so the
// seeding torrents cost nothing. One that starts downloading again on its
// own, after its files were damaged, counts from the next poll on.
func (s *Service) activeLocked(ctx context.Context) (int, error) {
	n := 0
	for hash, ent := range s.torrents {
		if !ent.downloading || ent.queued || ent.stopped() {
			continue
		}
		st, err := s.eng.Get(ctx, hash)
		if errors.Is(err, engine.ErrNotFound) {
			ent.downloading = false
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("count active downloads: %w", err)
		}
		ent.downloading = isDownloading(st.State)
		if ent.downloading {
			n++
		}
	}
	return n, nil
}

// isDownloading reports whether a torrent in state takes a download slot,
// unless it is paused or queued.
func isDownloading(state engine.State) bool {
	return state == engine.StateMetadata || state == engine.StateDownloading
}

// startQueuedLocked starts queued torrents, lowest QueuePos first, while there are
// free slots; while the free space guard is on, or the torrent client cannot
// be reached, it starts none. A failure is logged, not returned: the call
// that freed the slot has succeeded, and the next poll tries again. The
// caller holds mu too.
func (s *Service) startQueuedLocked(ctx context.Context) {
	if len(s.queue) == 0 || s.lowSpace.Load() || !s.eng.Available() {
		return
	}
	active, err := s.activeLocked(ctx)
	if err != nil {
		s.logger.Warn("download queue", "err", err)
		return
	}
	for active < s.settings.MaxActiveDownloads && len(s.queue) > 0 {
		hash := s.queue[0]
		if err := s.eng.Resume(ctx, hash); err != nil {
			if !errors.Is(err, engine.ErrNotFound) {
				s.logger.Warn("start queued torrent", "hash", hash, "err", err)
				return
			}
			// Gone from the engine: drop it and go on with the next.
			delete(s.torrents, hash)
		} else {
			ent := s.torrents[hash]
			ent.queued, ent.downloading = false, true
			active++
			s.logger.Info("torrent started from the queue", "hash", hash, "waiting", len(s.queue)-1)
		}
		s.queue = slices.Delete(s.queue, 0, 1)
	}
}

// poll does what the engine does not announce: it saves the metadata of
// magnet links, the completion of downloads and the errors that stop
// torrents, counts the uploaded bytes, and starts queued torrents when a
// download finishes or fails. It also deletes the saved rows that Remove
// could not, and goes on with a restore the torrent client did not let end.
// Once every seedInterval it checks the seed limits and saves the
// uploaded bytes, and once every spaceCheckInterval the free space. It
// returns when Close is called, after the round it is in. Its calls run on
// abort, so Close can cancel the round when it stops waiting. A round holds
// opMu, and mu only while it starts queued torrents or changes what Get and
// List report: they do not wait for its List and store writes.
func (s *Service) poll(interval time.Duration) {
	defer close(s.done)
	ctx := s.abort
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	seedTicker := time.NewTicker(seedInterval)
	defer seedTicker.Stop()
	spaceTicker := time.NewTicker(spaceCheckInterval)
	defer spaceTicker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			s.opMu.Lock()
			s.applyRateLimitsLocked(ctx)
			s.restoreWaitingLocked(ctx)
			s.watchLocked(ctx)
			s.mu.Lock()
			s.startQueuedLocked(ctx)
			s.mu.Unlock()
			s.finishRemovalsLocked(ctx)
			s.opMu.Unlock()
		case now := <-seedTicker.C:
			s.opMu.Lock()
			s.mu.Lock()
			s.checkSeedLimitsLocked(ctx, now)
			s.mu.Unlock()
			s.saveUploadedLocked(ctx)
			s.opMu.Unlock()
		case <-spaceTicker.C:
			s.lock()
			s.checkSpaceLocked(ctx)
			s.unlock()
		}
	}
}

// watchLocked counts the uploaded bytes and saves what changed in the
// running torrents: the metainfo once the metadata is there, the completion
// time once, and a new error. Paused and queued torrents do not change, so
// with only those it does nothing. A failure is logged and tried again at
// the next poll. It runs without mu, and takes it only to note the uploaded
// bytes and the completion time, which Get and List read: they do not wait
// for its store writes.
func (s *Service) watchLocked(ctx context.Context) {
	if !s.anyRunningLocked() {
		return
	}
	sts, err := s.eng.List(ctx)
	if err != nil {
		s.logger.Warn("watch torrents", "err", err)
		return
	}
	s.countUploadsLocked(sts)
	for _, st := range sts {
		if ent, ok := s.torrents[st.InfoHash]; ok && ent.broken == nil {
			s.saveChangesLocked(ctx, ent, st)
		}
	}
}

// anyRunningLocked reports whether a torrent in the engine is neither paused
// nor queued.
func (s *Service) anyRunningLocked() bool {
	for _, ent := range s.torrents {
		if !ent.stopped() && !ent.queued && ent.broken == nil {
			return true
		}
	}
	return false
}

// saveChangesLocked saves what changed in one torrent since the last poll,
// and notes whether it still downloads.
func (s *Service) saveChangesLocked(ctx context.Context, ent *entry, st engine.Status) {
	hash := st.InfoHash
	ent.downloading = isDownloading(st.State)
	if !ent.hasMeta && st.Size > 0 && s.eng.Available() {
		// The metadata is there; the metainfo may still be on its way in a
		// test engine, so nil is tried again.
		mi, err := s.eng.MetaInfo(ctx, hash)
		switch {
		case err != nil:
			s.logger.Warn("read metainfo", "hash", hash, "err", err)
		case mi != nil:
			if err := s.store.SetMetainfo(ctx, hash, st.Name, mi); err != nil {
				s.logger.Warn("save metainfo", "hash", hash, "err", err)
			} else {
				ent.hasMeta = true
				s.logger.Info("metadata saved", "hash", hash, "name", st.Name)
			}
		}
	}
	if ent.completedAt.IsZero() && complete(st) {
		at := time.Now().UTC()
		if err := s.store.SetCompleted(ctx, hash, at); err != nil {
			s.logger.Warn("save completion", "hash", hash, "err", err)
		} else {
			// Get and List read it.
			s.mu.Lock()
			ent.completedAt = at
			s.mu.Unlock()
			s.logger.Info("download completed", "hash", hash, "name", st.Name)
		}
	}
	if st.State == engine.StateError && st.Error != ent.lastErr {
		if err := s.store.SetError(ctx, hash, st.Error); err != nil {
			s.logger.Warn("save torrent error", "hash", hash, "err", err)
		} else {
			ent.lastErr = st.Error
			s.logger.Warn("torrent stopped by an error", "hash", hash, "name", st.Name, "error", st.Error)
		}
	}
}

// complete reports whether every byte of a torrent with metadata is there:
// resumed, it seeds and takes no download slot.
func complete(st engine.Status) bool {
	return st.Size > 0 && st.BytesCompleted >= st.Size
}
