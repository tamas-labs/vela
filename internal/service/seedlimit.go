package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

// seedInterval is how often the poll loop checks the seed limits and saves
// the uploaded bytes that changed.
const seedInterval = time.Minute

// PauseReason says why a torrent in engine.StatePaused is paused.
type PauseReason string

// The reasons of a pause.
const (
	// PauseUser: the user paused the torrent.
	PauseUser PauseReason = "user"
	// PauseSeedLimit: the torrent reached a seed limit while seeding.
	PauseSeedLimit PauseReason = "seedLimit"
	// PauseLowDiskSpace: the free space guard paused the download, as the
	// volume of the download root had less free space than
	// Settings.MinFreeSpaceBytes.
	PauseLowDiskSpace PauseReason = "lowDiskSpace"
)

// pauseReasonIn returns the reason of the pause of a torrent in state: the
// user's pause overrides the service's. It is empty outside StatePaused.
func (e *entry) pauseReasonIn(state engine.State) PauseReason {
	switch {
	case state != engine.StatePaused:
		return ""
	case e.paused || e.pauseReason == "":
		// A paused torrent the service did not pause was paused by the
		// user: added paused, or with its pause not noted yet.
		return PauseUser
	default:
		return e.pauseReason
	}
}

// stopped reports whether the user or the service paused the torrent: the
// queue does not start it, and it takes no download slot.
func (e *entry) stopped() bool {
	return e.paused || e.pauseReason != ""
}

// countUpload adds what the engine's upload counter of the torrent grew by
// since the last reading to uploaded. The first reading, of Add or of the
// restore, is the base. A counter lower than the last reading started over,
// so all of it is new. The caller holds opMu and mu.
func (e *entry) countUpload(st engine.Status) {
	n := st.BytesUploaded
	grew := n - e.engUploaded
	if grew < 0 {
		grew = n
	}
	e.uploaded += grew
	e.engUploaded = n
}

// seedLimitApplies reports whether the seed limits apply to the torrent: it
// runs, has completed, and is not exempt.
func (e *entry) seedLimitApplies() bool {
	return !e.stopped() && !e.queued && e.broken == nil && !e.seedExempt && !e.completedAt.IsZero()
}

// seedLimitReached returns the seed limit that a torrent of size bytes
// reached, having uploaded uploaded bytes and seeded for seeding since its
// download completed, as attributes for the log; nil if it reached none. A
// limit of 0 is off.
func seedLimitReached(ratioLimit float64, minutesLimit int, uploaded, size int64, seeding time.Duration) []any {
	if ratioLimit > 0 && size > 0 {
		if ratio := float64(uploaded) / float64(size); ratio >= ratioLimit {
			return []any{"limit", "ratio", "ratio", ratio, "seed_ratio_limit", ratioLimit}
		}
	}
	if minutesLimit > 0 {
		// In whole minutes, so no limit overflows a time.Duration.
		if minutes := int64(seeding / time.Minute); minutes >= int64(minutesLimit) {
			return []any{"limit", "time", "seed_minutes", minutes, "seed_time_limit_minutes", minutesLimit}
		}
	}
	return nil
}

// checkSeedLimitsLocked pauses the seeding torrents that reached a seed
// limit at now. It asks the engine only when a limit is set and a torrent
// is subject to it. A failure is logged and tried again at the next check,
// as it is if the torrent client cannot be reached now.
// The caller holds mu too.
func (s *Service) checkSeedLimitsLocked(ctx context.Context, now time.Time) {
	ratioLimit, minutesLimit := s.settings.SeedRatioLimit, s.settings.SeedTimeLimitMinutes
	if ratioLimit == 0 && minutesLimit == 0 {
		return
	}
	if !s.eng.Available() || !s.anySeedLimitedLocked() {
		return
	}
	sts, err := s.eng.List(ctx)
	if err != nil {
		s.logger.Warn("check the seed limits", "err", err)
		return
	}
	for _, st := range sts {
		ent, ok := s.torrents[st.InfoHash]
		if !ok || !ent.seedLimitApplies() || st.State != engine.StateSeeding {
			continue
		}
		ent.countUpload(st)
		if reached := seedLimitReached(ratioLimit, minutesLimit, ent.uploaded, st.Size, now.Sub(ent.completedAt)); reached != nil {
			s.pauseForSeedLimitLocked(ctx, st, ent, reached)
		}
	}
}

// anySeedLimitedLocked reports whether the seed limits apply to a torrent.
func (s *Service) anySeedLimitedLocked() bool {
	for _, ent := range s.torrents {
		if ent.seedLimitApplies() {
			return true
		}
	}
	return false
}

// pauseForSeedLimitLocked pauses a torrent that reached a seed limit. The
// reason is saved first, so the torrent stays paused after a restart; if
// the engine then fails, it is cleared again. The caller holds mu too.
func (s *Service) pauseForSeedLimitLocked(ctx context.Context, st engine.Status, ent *entry, reached []any) {
	hash := st.InfoHash
	if err := s.store.SetPauseReason(ctx, hash, string(PauseSeedLimit), false); err != nil {
		s.logger.Warn("save the pause for a seed limit", "hash", hash, "err", err)
		return
	}
	if err := s.eng.Pause(ctx, hash); err != nil {
		err = fmt.Errorf("pause torrent: %w", err)
		if uerr := s.store.SetPauseReason(context.WithoutCancel(ctx), hash, "", false); uerr != nil {
			err = errors.Join(err, fmt.Errorf("undo: %w", uerr))
		}
		s.logger.Warn("pause for a seed limit", "hash", hash, "err", err)
		return
	}
	ent.pauseReason = PauseSeedLimit
	s.logger.Info("seed limit reached, torrent paused", append([]any{"hash", hash, "name", st.Name}, reached...)...)
}

// saveUploadedLocked saves the uploaded bytes of the torrents whose count
// changed since the last save, in one transaction. A failure is logged and
// tried again at the next save.
func (s *Service) saveUploadedLocked(ctx context.Context) {
	changed := make(map[engine.InfoHash]int64)
	for hash, ent := range s.torrents {
		if ent.broken == nil && ent.uploaded != ent.uploadSaved {
			changed[hash] = ent.uploaded
		}
	}
	if len(changed) == 0 {
		return
	}
	if err := s.store.SetUploaded(ctx, changed); err != nil {
		s.logger.Warn("save the uploaded bytes", "torrents", len(changed), "err", err)
		return
	}
	for hash, n := range changed {
		s.torrents[hash].uploadSaved = n
	}
	s.logger.Debug("uploaded bytes saved", "torrents", len(changed))
}

// countUploadsLocked reads the upload counters of the engine into the
// entries.
func (s *Service) countUploadsLocked(sts []engine.Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range sts {
		if ent, ok := s.torrents[st.InfoHash]; ok && ent.broken == nil {
			ent.countUpload(st)
		}
	}
}

// saveLastUploads counts and saves the uploaded bytes one last time, when
// the poll loop and the operations have returned.
func (s *Service) saveLastUploads(ctx context.Context) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if sts, err := s.eng.List(ctx); err != nil {
		s.logger.Warn("read the uploaded bytes", "err", err)
	} else {
		s.countUploadsLocked(sts)
	}
	s.saveUploadedLocked(ctx)
}
