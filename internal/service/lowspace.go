package service

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/store"
)

// spaceCheckInterval is how often the poll loop checks the free space for
// the free space guard.
const spaceCheckInterval = 30 * time.Second

// spaceBand is how much more free space than MinFreeSpaceBytes ends the free
// space guard: 1 GiB, so that a free space around the threshold does not
// turn it on and off again and again.
const spaceBand int64 = 1 << 30

// LowDiskSpaceActive reports whether the free space guard holds the
// downloads back now, for /stats.
func (s *Service) LowDiskSpaceActive(ctx context.Context) (bool, error) {
	_, end, err := s.begin(ctx)
	if err != nil {
		return false, err
	}
	defer end()
	return s.lowSpace.Load(), nil
}

// checkSpaceLocked turns the free space guard on or off by the free space,
// and acts on it: while it is on, it pauses the torrents that download;
// while it is off, it ends the pauses for low disk space, which a failure
// to save may have left. The caller holds mu too.
func (s *Service) checkSpaceLocked(ctx context.Context) {
	s.decideSpaceLocked()
	if s.lowSpace.Load() {
		s.pauseDownloadsLocked(ctx)
		return
	}
	s.endLowSpacePausesLocked(ctx)
}

// decideSpaceLocked turns the guard on once the free space is below
// MinFreeSpaceBytes, and off once it is more than spaceBand over it; in
// between it stays as it is. A MinFreeSpaceBytes of 0 turns it off. If the
// free space cannot be read, the guard stays as it is and a warning is
// logged, once for each new error; where the system cannot tell, the guard
// is off. The caller holds mu too.
func (s *Service) decideSpaceLocked() {
	limit := s.settings.MinFreeSpaceBytes
	on := s.lowSpace.Load()
	if limit == 0 {
		s.setLowSpace(false, "the free space guard is off", "min_free_space_bytes", limit)
		return
	}
	sp, err := s.freeSpace(s.dir)
	if err != nil {
		if msg := err.Error(); msg != s.spaceErr {
			s.spaceErr = msg
			if errors.Is(err, errors.ErrUnsupported) {
				s.logger.Warn("the free space guard does not work on this system", "err", err)
			} else {
				s.logger.Warn("cannot read the free space, the free space guard stays as it is",
					"low_disk_space", on, "err", err)
			}
		}
		if errors.Is(err, errors.ErrUnsupported) {
			s.setLowSpace(false, "the free space guard is off", "min_free_space_bytes", limit)
		}
		return
	}
	s.spaceErr = ""
	switch {
	case sp.Free < limit:
		s.setLowSpace(true, "free space is low, the downloads are paused",
			"free_bytes", sp.Free, "min_free_space_bytes", limit)
	case sp.Free-spaceBand > limit:
		s.setLowSpace(false, "free space is enough again, the downloads go on",
			"free_bytes", sp.Free, "min_free_space_bytes", limit)
	}
}

// setLowSpace turns the guard on or off, and logs msg with args if that
// changes it.
func (s *Service) setLowSpace(on bool, msg string, args ...any) {
	if s.lowSpace.Swap(on) == on {
		return
	}
	if on {
		s.logger.Warn(msg, args...)
		return
	}
	s.logger.Info(msg, args...)
}

// pauseDownloadsLocked pauses the running torrents in StateMetadata or
// StateDownloading for low disk space: queued, paused and seeding torrents
// are left as they are. A failure is logged, and the next check tries
// again, as it does if the torrent client cannot be reached now. The caller
// holds mu too.
func (s *Service) pauseDownloadsLocked(ctx context.Context) {
	if !s.eng.Available() || !s.anyRunningLocked() {
		return
	}
	sts, err := s.eng.List(ctx)
	if err != nil {
		s.logger.Warn("pause the downloads for low disk space", "err", err)
		return
	}
	for _, st := range sts {
		ent, ok := s.torrents[st.InfoHash]
		if !ok || ent.broken != nil || ent.stopped() || ent.queued || !isDownloading(st.State) {
			continue
		}
		s.pauseForLowSpaceLocked(ctx, st, ent)
	}
}

// pauseForLowSpaceLocked pauses a download for low disk space. The reason
// is saved first, so the torrent stays paused after a restart; if the
// engine then fails, it is cleared again. The caller holds mu too.
func (s *Service) pauseForLowSpaceLocked(ctx context.Context, st engine.Status, ent *entry) {
	hash := st.InfoHash
	if err := s.savePauseReason(ctx, hash, PauseLowDiskSpace, ent.seedExempt); err != nil {
		s.logger.Warn("pause the download for low disk space", "hash", hash, "err", err)
		return
	}
	if err := s.eng.Pause(ctx, hash); err != nil {
		if uerr := s.savePauseReason(context.WithoutCancel(ctx), hash, "", ent.seedExempt); uerr != nil {
			err = errors.Join(err, uerr)
		}
		s.logger.Warn("pause the download for low disk space", "hash", hash, "err", err)
		return
	}
	ent.pauseReason, ent.downloading = PauseLowDiskSpace, false
	s.logger.Info("download paused for low disk space", "hash", hash, "name", st.Name)
}

// endLowSpacePausesLocked ends the pauses for low disk space: such a
// torrent goes into the queue, and one the user paused since stays paused.
// Then the queue starts what it holds, in its order, while slots are free:
// also the torrents that waited in it while the guard was on. A failure to
// save is logged, and the next check tries again. The caller holds mu too.
func (s *Service) endLowSpacePausesLocked(ctx context.Context) {
	for hash, ent := range s.torrents {
		if ent.pauseReason != PauseLowDiskSpace || ent.broken != nil {
			continue
		}
		if err := s.savePauseReason(ctx, hash, "", ent.seedExempt); err != nil {
			s.logger.Warn("end the pause for low disk space", "hash", hash, "err", err)
			continue
		}
		ent.pauseReason = ""
		if ent.paused {
			continue
		}
		// Paused in the engine, as the queue holds a torrent.
		var name string
		if st, err := s.eng.Get(ctx, hash); err == nil {
			name = st.Name
		}
		s.queueLocked(hash, name)
	}
	s.startQueuedLocked(ctx)
}

// restoreSpaceLocked decides the guard before the saved torrents are put
// back: it was on if a torrent was saved paused for low disk space, and the
// free space turns it on or off from there. The caller holds mu too.
func (s *Service) restoreSpaceLocked(rows []store.Torrent) {
	s.lowSpace.Store(slices.ContainsFunc(rows, savedLowSpace))
	s.decideSpaceLocked()
}

// savedLowSpace reports whether a saved torrent is paused for low disk space.
func savedLowSpace(row store.Torrent) bool {
	return !row.Removing && row.PauseReason == string(PauseLowDiskSpace)
}

// endSavedSpacePausesLocked ends the saved pauses for low disk space in rows,
// torrents about to be restored, if the guard is off: the restore starts
// them in their order. A failure to save is logged, and the first check of
// the poll loop tries again.
func (s *Service) endSavedSpacePausesLocked(ctx context.Context, rows []store.Torrent) {
	if s.lowSpace.Load() {
		return
	}
	for i, row := range rows {
		if !savedLowSpace(row) {
			continue
		}
		if err := s.savePauseReason(ctx, row.InfoHash, "", row.SeedLimitExempt); err != nil {
			s.logger.Warn("end the pause for low disk space", "hash", row.InfoHash, "err", err)
			continue
		}
		rows[i].PauseReason = ""
	}
}
