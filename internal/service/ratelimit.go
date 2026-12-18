package service

import (
	"context"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

// altSpeedActive reports whether the alternative rate limits alt apply at
// now, on the wall clock of loc: they are enabled and now is in their
// window. See schedule.Window.Contains for the days the clock changes.
func altSpeedActive(now time.Time, alt AltSpeed, loc *time.Location) bool {
	return alt.Enabled && alt.window().Contains(now, loc)
}

// rateLimitsLocked returns the rate limits that apply now: the alternative
// ones while they are active, the global ones otherwise. This is the one
// place that decides them. It notes and logs when the alternative ones start
// or stop applying.
func (s *Service) rateLimitsLocked() engine.RateLimits {
	alt := s.settings.AltSpeed
	active := altSpeedActive(time.Now(), alt, s.loc)
	if s.altActive.Swap(active) != active {
		if active {
			s.logger.Info("alternative rate limits apply", "download", alt.DownloadRateLimit, "upload", alt.UploadRateLimit)
		} else {
			s.logger.Info("alternative rate limits no longer apply", "download", s.settings.DownloadRateLimit, "upload", s.settings.UploadRateLimit)
		}
	}
	if active {
		return engine.RateLimits{Download: alt.DownloadRateLimit, Upload: alt.UploadRateLimit}
	}
	return engine.RateLimits{
		Download: s.settings.DownloadRateLimit,
		Upload:   s.settings.UploadRateLimit,
	}
}

// applyRateLimitsLocked sets the rate limits that apply now on the engine,
// unless it has them already: the engine is called only when they change.
// New, UpdateSettings and every round of the poll loop call it, so the
// alternative limits start and stop within a round of their time. A failure
// is logged once, until the error changes, and the next round tries again.
func (s *Service) applyRateLimitsLocked(ctx context.Context) {
	want := s.rateLimitsLocked()
	if s.limitsSet && want == s.limits {
		return
	}
	if err := s.eng.SetRateLimits(ctx, want); err != nil {
		if msg := err.Error(); msg != s.limitsErr {
			s.limitsErr = msg
			s.logger.Warn("set the rate limits, trying again", "download", want.Download, "upload", want.Upload, "err", err)
		}
		return
	}
	s.limits, s.limitsSet, s.limitsErr = want, true, ""
	s.logger.Debug("rate limits set", "download", want.Download, "upload", want.Upload)
}

// AltSpeedActive reports whether the alternative rate limits apply now, as
// the service last decided: at the latest round of the poll loop or the
// latest change of the settings.
func (s *Service) AltSpeedActive(ctx context.Context) (bool, error) {
	_, end, err := s.begin(ctx)
	if err != nil {
		return false, err
	}
	defer end()
	return s.altActive.Load(), nil
}
