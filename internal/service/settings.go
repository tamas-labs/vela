package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/store"
)

// The range of MaxActiveDownloads.
const (
	minActiveDownloads = 1
	maxActiveDownloads = 20
)

// The store's keys of the settings: the names of the fields of Settings,
// which are those of the configuration too. The values are text.
const (
	settingMaxActiveDownloads = "MaxActiveDownloads"
	settingDownloadRateLimit  = "DownloadRateLimit"
	settingUploadRateLimit    = "UploadRateLimit"
)

// Settings are the settings that can be changed at run time. The
// configuration gives their defaults; a value saved by UpdateSettings
// overrides the default, after a restart too.
type Settings struct {
	// MaxActiveDownloads is how many torrents may download at once, from 1
	// to 20. Seeding torrents do not count.
	MaxActiveDownloads int
	// DownloadRateLimit and UploadRateLimit limit the rates of all the
	// torrents together, in bytes per second; 0 is no limit.
	DownloadRateLimit int64
	UploadRateLimit   int64
}

// SettingsPatch is a change of the settings: a nil field leaves the setting
// as it is.
type SettingsPatch struct {
	MaxActiveDownloads *int
	DownloadRateLimit  *int64
	UploadRateLimit    *int64
}

// SettingError is an invalid value of a setting. It matches
// engine.ErrInvalidInput.
type SettingError struct {
	// Field is the name of the setting, a field of Settings, e.g.
	// MaxActiveDownloads.
	Field string
	// Err tells what is wrong with the value.
	Err error
}

func (e *SettingError) Error() string {
	return e.Field + ": " + e.Err.Error()
}

// Unwrap returns engine.ErrInvalidInput and Err.
func (e *SettingError) Unwrap() []error {
	return []error{engine.ErrInvalidInput, e.Err}
}

// checkMaxActiveDownloads returns a *SettingError if n is out of its range.
func checkMaxActiveDownloads(n int) error {
	if n < minActiveDownloads || n > maxActiveDownloads {
		return &SettingError{
			Field: settingMaxActiveDownloads,
			Err:   fmt.Errorf("%d is out of range %d-%d", n, minActiveDownloads, maxActiveDownloads),
		}
	}
	return nil
}

// parseMaxActiveDownloads reads a saved MaxActiveDownloads.
func parseMaxActiveDownloads(value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%q is not a whole number", value)
	}
	return n, checkMaxActiveDownloads(n)
}

// checkRateLimit returns a *SettingError for field if n is negative.
func checkRateLimit(field string, n int64) error {
	if n < 0 {
		return &SettingError{Field: field, Err: fmt.Errorf("%d is negative; 0 is no limit", n)}
	}
	return nil
}

// parseRateLimit returns the parser of a saved rate limit of field.
func parseRateLimit(field string) func(string) (int64, error) {
	return func(value string) (int64, error) {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%q is not a whole number", value)
		}
		return n, checkRateLimit(field, n)
	}
}

// validate returns the *SettingError of every invalid setting, joined.
func (s Settings) validate() error {
	return errors.Join(
		checkMaxActiveDownloads(s.MaxActiveDownloads),
		checkRateLimit(settingDownloadRateLimit, s.DownloadRateLimit),
		checkRateLimit(settingUploadRateLimit, s.UploadRateLimit),
	)
}

// apply returns the settings cur with p applied, and the values to save:
// the fields p sets, under their keys. A value p sets is saved even if it
// equals the current one, so it holds when the configuration changes. It
// returns a *SettingError for the first invalid value.
func (p SettingsPatch) apply(cur Settings) (Settings, map[string]string, error) {
	next := cur
	values := make(map[string]string)
	if p.MaxActiveDownloads != nil {
		n := *p.MaxActiveDownloads
		if err := checkMaxActiveDownloads(n); err != nil {
			return Settings{}, nil, err
		}
		next.MaxActiveDownloads = n
		values[settingMaxActiveDownloads] = strconv.Itoa(n)
	}
	for _, f := range []struct {
		key   string
		value *int64
		field *int64
	}{
		{settingDownloadRateLimit, p.DownloadRateLimit, &next.DownloadRateLimit},
		{settingUploadRateLimit, p.UploadRateLimit, &next.UploadRateLimit},
	} {
		if f.value == nil {
			continue
		}
		if err := checkRateLimit(f.key, *f.value); err != nil {
			return Settings{}, nil, err
		}
		*f.field = *f.value
		values[f.key] = strconv.FormatInt(*f.value, 10)
	}
	return next, values, nil
}

// loadSettings returns the settings saved in st, with def for those not
// saved. An invalid saved value, written by hand or by another version, is
// logged and def is used instead.
func loadSettings(ctx context.Context, st store.Store, def Settings, logger *slog.Logger) (Settings, error) {
	s := def
	if err := loadSetting(ctx, st, settingMaxActiveDownloads, &s.MaxActiveDownloads, parseMaxActiveDownloads, logger); err != nil {
		return Settings{}, err
	}
	if err := loadSetting(ctx, st, settingDownloadRateLimit, &s.DownloadRateLimit, parseRateLimit(settingDownloadRateLimit), logger); err != nil {
		return Settings{}, err
	}
	if err := loadSetting(ctx, st, settingUploadRateLimit, &s.UploadRateLimit, parseRateLimit(settingUploadRateLimit), logger); err != nil {
		return Settings{}, err
	}
	return s, nil
}

// loadSetting sets *v to the value saved under key, read with parse. With
// none saved, or an invalid one, *v stays.
func loadSetting[T comparable](ctx context.Context, st store.Store, key string, v *T, parse func(string) (T, error), logger *slog.Logger) error {
	value, err := st.GetSetting(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the saved setting %s: %w", key, err)
	}
	saved, err := parse(value)
	if err != nil {
		logger.Warn("saved setting is invalid, using the configured one",
			"setting", key, "saved", value, "configured", *v, "err", err)
		return nil
	}
	if saved != *v {
		logger.Info("using the saved setting", "setting", key, "saved", saved, "configured", *v)
	}
	*v = saved
	return nil
}

// Settings returns the current settings.
func (s *Service) Settings(ctx context.Context) (Settings, error) {
	_, end, err := s.begin(ctx)
	if err != nil {
		return Settings{}, err
	}
	defer end()
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.settings, nil
}

// UpdateSettings changes the settings p sets and returns them all. The
// change is all or nothing: if a value is invalid, it returns a
// *SettingError and nothing changes; if the store fails, nothing changes
// either. The new values are saved first, then they take effect at once:
//
//   - raising MaxActiveDownloads starts queued torrents; lowering it stops
//     no running download, the queue starts no new one until the active ones
//     drop below the new limit;
//   - the rate limits are set on the engine. If the engine fails, the new
//     limits are still saved and reported: the failure is logged, and the
//     poll loop tries again.
func (s *Service) UpdateSettings(ctx context.Context, p SettingsPatch) (Settings, error) {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return Settings{}, err
	}
	defer end()
	s.lock()
	defer s.unlock()
	next, values, err := p.apply(s.settings)
	if err != nil {
		return Settings{}, err
	}
	if err := s.store.SetSettings(ctx, values); err != nil {
		return Settings{}, fmt.Errorf("save the settings: %w", err)
	}
	prev := s.settings
	s.settings = next
	s.settingsChangedLocked(ctx, prev)
	return next, nil
}

// settingsChangedLocked lets the parts of the service that the settings
// steer know that they changed from prev. The caller holds mu too.
func (s *Service) settingsChangedLocked(ctx context.Context, prev Settings) {
	if n := s.settings.MaxActiveDownloads; n != prev.MaxActiveDownloads {
		s.logger.Info("download limit changed", "max_active_downloads", n)
		s.startQueuedLocked(ctx)
	}
	if s.settings.DownloadRateLimit != prev.DownloadRateLimit || s.settings.UploadRateLimit != prev.UploadRateLimit {
		s.logger.Info("rate limits changed",
			"download_rate_limit", s.settings.DownloadRateLimit, "upload_rate_limit", s.settings.UploadRateLimit)
	}
	s.applyRateLimitsLocked(ctx)
}
