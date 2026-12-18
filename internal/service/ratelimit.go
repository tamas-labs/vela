package service

import (
	"context"

	"github.com/tamas-labs/vela/internal/engine"
)

// rateLimits returns the rate limits that apply now. This is the one place
// that decides them; the limits by the time of day (issue 5.3) come in here.
func (s *Service) rateLimits() engine.RateLimits {
	return engine.RateLimits{
		Download: s.settings.DownloadRateLimit,
		Upload:   s.settings.UploadRateLimit,
	}
}

// applyRateLimitsLocked sets the rate limits that apply now on the engine,
// unless it has them already: the engine is called only when they change.
// New, UpdateSettings and every round of the poll loop call it. A failure is
// logged once, until the error changes, and the next round tries again.
func (s *Service) applyRateLimitsLocked(ctx context.Context) {
	want := s.rateLimits()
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
