package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/schedule"
	"github.com/tamas-labs/vela/internal/store"
)

// The range of MaxActiveDownloads.
const (
	minActiveDownloads = 1
	maxActiveDownloads = 20
)

// minSeedRatioLimit is the lowest SeedRatioLimit but 0, which is no limit.
const minSeedRatioLimit = 0.1

// maxRescanIntervalHours is the largest WatchFolder.RescanIntervalHours: a
// week.
const maxRescanIntervalHours = 168

// The store's keys of the settings: the names of the fields of Settings,
// which are those of the configuration too, those of AltSpeed after a dot.
// The values are text.
const (
	settingMaxActiveDownloads        = "MaxActiveDownloads"
	settingDownloadRateLimit         = "DownloadRateLimit"
	settingUploadRateLimit           = "UploadRateLimit"
	settingAltSpeedEnabled           = "AltSpeed.Enabled"
	settingAltSpeedDownloadRateLimit = "AltSpeed.DownloadRateLimit"
	settingAltSpeedUploadRateLimit   = "AltSpeed.UploadRateLimit"
	settingAltSpeedDays              = "AltSpeed.Days"
	settingAltSpeedFrom              = "AltSpeed.From"
	settingAltSpeedTo                = "AltSpeed.To"
	settingSeedRatioLimit            = "SeedRatioLimit"
	settingSeedTimeLimitMinutes      = "SeedTimeLimitMinutes"
	settingWatchFolderEnabled        = "WatchFolder.Enabled"
	settingWatchFolderRescanInterval = "WatchFolder.RescanIntervalHours"
	settingWatchFolderAction         = "WatchFolder.ProcessedAction"
	settingAutoRedownloadMissing     = "AutoRedownloadMissing"
	settingMinFreeSpaceBytes         = "MinFreeSpaceBytes"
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
	// AltSpeed are the rate limits by the time of day, in place of
	// DownloadRateLimit and UploadRateLimit.
	AltSpeed AltSpeed
	// SeedRatioLimit pauses a seeding torrent once it has uploaded this
	// many times its size; 0 is no limit, otherwise at least 0.1.
	SeedRatioLimit float64
	// SeedTimeLimitMinutes pauses a seeding torrent this many minutes after
	// its download completed; 0 is no limit.
	SeedTimeLimitMinutes int
	// WatchFolder are the settings of the watch folder, which the watch
	// package acts on.
	WatchFolder WatchFolder
	// AutoRedownloadMissing downloads the missing files of a completed
	// torrent again on its own; see Service.
	AutoRedownloadMissing bool
	// MinFreeSpaceBytes is the free space guard: below this many free bytes
	// on the volume of the download root, the downloads are paused; see
	// Service. 0 is off.
	MinFreeSpaceBytes int64
}

// WatchFolder are the settings of the watch folder: while it is enabled,
// the .torrent files copied anywhere under the download root are added.
type WatchFolder struct {
	Enabled bool
	// RescanIntervalHours is how often, in hours, the whole download root
	// is looked through for the files the watching missed, 0 to 168; 0 is
	// never.
	RescanIntervalHours int
	// ProcessedAction is what happens to a processed file.
	ProcessedAction ProcessedAction
}

// ProcessedAction is what the watch folder does with a .torrent file it
// processed.
type ProcessedAction string

// The values of ProcessedAction.
const (
	// ProcessedKeep leaves the file as it is.
	ProcessedKeep ProcessedAction = "keep"
	// ProcessedRename renames the file to .torrent.added, or to
	// .torrent.failed if it is not valid.
	ProcessedRename ProcessedAction = "rename"
)

// AltSpeed are the alternative rate limits: while they are enabled, on the
// days Days from From up to To on the clock of the service's zone, they
// apply in place of the global ones. A window past midnight (From after To)
// belongs to the day it starts on; From equal to To is the whole day.
type AltSpeed struct {
	Enabled bool
	// DownloadRateLimit and UploadRateLimit limit the rates of all the
	// torrents together while they apply, in bytes per second; 0 is no
	// limit.
	DownloadRateLimit int64
	UploadRateLimit   int64
	// Days are the days of the week they apply on, at least one.
	Days     schedule.Days
	From, To schedule.TimeOfDay
}

// window is the time window of a.
func (a AltSpeed) window() schedule.Window {
	return schedule.Window{Days: a.Days, From: a.From, To: a.To}
}

// SettingsPatch is a change of the settings: a nil field leaves the setting
// as it is.
type SettingsPatch struct {
	MaxActiveDownloads *int
	DownloadRateLimit  *int64
	UploadRateLimit    *int64
	AltSpeed           *AltSpeedPatch
	// SeedRatioLimit and SeedTimeLimitMinutes change the seed limits.
	SeedRatioLimit       *float64
	SeedTimeLimitMinutes *int
	WatchFolder          *WatchFolderPatch
	// AutoRedownloadMissing turns the download of missing files on or off.
	AutoRedownloadMissing *bool
	// MinFreeSpaceBytes changes the threshold of the free space guard.
	MinFreeSpaceBytes *int64
}

// WatchFolderPatch is a change of the settings of the watch folder: a nil
// field leaves the setting as it is. ProcessedAction is keep or rename.
type WatchFolderPatch struct {
	Enabled             *bool
	RescanIntervalHours *int
	ProcessedAction     *string
}

// AltSpeedPatch is a change of the alternative rate limits: a nil field
// leaves the setting as it is. Days are names (mon, tue, wed, thu, fri,
// sat, sun), From and To times of day as hh:mm; see schedule.ParseDays and
// schedule.ParseTimeOfDay.
type AltSpeedPatch struct {
	Enabled           *bool
	DownloadRateLimit *int64
	UploadRateLimit   *int64
	Days              *[]string
	From, To          *string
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

// parseBool reads a saved true or false.
func parseBool(value string) (bool, error) {
	b, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%q is not true or false", value)
	}
	return b, nil
}

// parseDays reads saved days, their names separated by commas.
func parseDays(value string) (schedule.Days, error) {
	return schedule.ParseDays(strings.Split(value, ","))
}

// checkDays returns a *SettingError if d has no day.
func checkDays(d schedule.Days) error {
	if d == 0 {
		return &SettingError{Field: settingAltSpeedDays, Err: errors.New("no day given, want at least one")}
	}
	return nil
}

// checkTimeOfDay returns a *SettingError for field if t is not a time of
// day.
func checkTimeOfDay(field string, t schedule.TimeOfDay) error {
	if !t.Valid() {
		return &SettingError{Field: field, Err: fmt.Errorf("%d minutes is not a time of day", t)}
	}
	return nil
}

// checkSeedRatioLimit returns a *SettingError if r is neither 0 nor a
// number of at least minSeedRatioLimit.
func checkSeedRatioLimit(r float64) error {
	if r != 0 && (!(r >= minSeedRatioLimit) || math.IsInf(r, 1)) {
		return &SettingError{
			Field: settingSeedRatioLimit,
			Err:   fmt.Errorf("%v is invalid, want 0 (no limit) or at least %v", r, minSeedRatioLimit),
		}
	}
	return nil
}

// parseSeedRatioLimit reads a saved SeedRatioLimit.
func parseSeedRatioLimit(value string) (float64, error) {
	r, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a number", value)
	}
	return r, checkSeedRatioLimit(r)
}

// checkSeedTimeLimit returns a *SettingError if n is negative.
func checkSeedTimeLimit(n int) error {
	if n < 0 {
		return &SettingError{Field: settingSeedTimeLimitMinutes, Err: fmt.Errorf("%d is negative; 0 is no limit", n)}
	}
	return nil
}

// parseSeedTimeLimit reads a saved SeedTimeLimitMinutes.
func parseSeedTimeLimit(value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%q is not a whole number", value)
	}
	return n, checkSeedTimeLimit(n)
}

// checkRescanInterval returns a *SettingError if n is out of its range.
func checkRescanInterval(n int) error {
	if n < 0 || n > maxRescanIntervalHours {
		return &SettingError{
			Field: settingWatchFolderRescanInterval,
			Err:   fmt.Errorf("%d is out of range 0-%d; 0 is never", n, maxRescanIntervalHours),
		}
	}
	return nil
}

// parseRescanInterval reads a saved WatchFolder.RescanIntervalHours.
func parseRescanInterval(value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%q is not a whole number", value)
	}
	return n, checkRescanInterval(n)
}

// checkProcessedAction returns a *SettingError if a is neither keep nor
// rename.
func checkProcessedAction(a ProcessedAction) error {
	if a != ProcessedKeep && a != ProcessedRename {
		return &SettingError{
			Field: settingWatchFolderAction,
			Err:   fmt.Errorf("%q is invalid, want %s or %s", a, ProcessedKeep, ProcessedRename),
		}
	}
	return nil
}

// checkMinFreeSpace returns a *SettingError if n is negative.
func checkMinFreeSpace(n int64) error {
	if n < 0 {
		return &SettingError{Field: settingMinFreeSpaceBytes, Err: fmt.Errorf("%d is negative; 0 is off", n)}
	}
	return nil
}

// parseMinFreeSpace reads a saved MinFreeSpaceBytes.
func parseMinFreeSpace(value string) (int64, error) {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a whole number", value)
	}
	return n, checkMinFreeSpace(n)
}

// parseProcessedAction reads a saved WatchFolder.ProcessedAction.
func parseProcessedAction(value string) (ProcessedAction, error) {
	a := ProcessedAction(value)
	return a, checkProcessedAction(a)
}

// validate returns the *SettingError of every invalid setting, joined.
func (s Settings) validate() error {
	return errors.Join(
		checkMaxActiveDownloads(s.MaxActiveDownloads),
		checkRateLimit(settingDownloadRateLimit, s.DownloadRateLimit),
		checkRateLimit(settingUploadRateLimit, s.UploadRateLimit),
		checkRateLimit(settingAltSpeedDownloadRateLimit, s.AltSpeed.DownloadRateLimit),
		checkRateLimit(settingAltSpeedUploadRateLimit, s.AltSpeed.UploadRateLimit),
		checkDays(s.AltSpeed.Days),
		checkTimeOfDay(settingAltSpeedFrom, s.AltSpeed.From),
		checkTimeOfDay(settingAltSpeedTo, s.AltSpeed.To),
		checkSeedRatioLimit(s.SeedRatioLimit),
		checkSeedTimeLimit(s.SeedTimeLimitMinutes),
		checkRescanInterval(s.WatchFolder.RescanIntervalHours),
		checkProcessedAction(s.WatchFolder.ProcessedAction),
		checkMinFreeSpace(s.MinFreeSpaceBytes),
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
	rates := []struct {
		key   string
		value *int64
		field *int64
	}{
		{settingDownloadRateLimit, p.DownloadRateLimit, &next.DownloadRateLimit},
		{settingUploadRateLimit, p.UploadRateLimit, &next.UploadRateLimit},
	}
	if a := p.AltSpeed; a != nil {
		rates = append(rates, []struct {
			key   string
			value *int64
			field *int64
		}{
			{settingAltSpeedDownloadRateLimit, a.DownloadRateLimit, &next.AltSpeed.DownloadRateLimit},
			{settingAltSpeedUploadRateLimit, a.UploadRateLimit, &next.AltSpeed.UploadRateLimit},
		}...)
	}
	for _, f := range rates {
		if f.value == nil {
			continue
		}
		if err := checkRateLimit(f.key, *f.value); err != nil {
			return Settings{}, nil, err
		}
		*f.field = *f.value
		values[f.key] = strconv.FormatInt(*f.value, 10)
	}
	if p.AltSpeed != nil {
		if err := p.AltSpeed.apply(&next.AltSpeed, values); err != nil {
			return Settings{}, nil, err
		}
	}
	if p.SeedRatioLimit != nil {
		r := *p.SeedRatioLimit
		if err := checkSeedRatioLimit(r); err != nil {
			return Settings{}, nil, err
		}
		next.SeedRatioLimit = r
		values[settingSeedRatioLimit] = strconv.FormatFloat(r, 'g', -1, 64)
	}
	if p.SeedTimeLimitMinutes != nil {
		n := *p.SeedTimeLimitMinutes
		if err := checkSeedTimeLimit(n); err != nil {
			return Settings{}, nil, err
		}
		next.SeedTimeLimitMinutes = n
		values[settingSeedTimeLimitMinutes] = strconv.Itoa(n)
	}
	if p.WatchFolder != nil {
		if err := p.WatchFolder.apply(&next.WatchFolder, values); err != nil {
			return Settings{}, nil, err
		}
	}
	if p.AutoRedownloadMissing != nil {
		next.AutoRedownloadMissing = *p.AutoRedownloadMissing
		values[settingAutoRedownloadMissing] = strconv.FormatBool(*p.AutoRedownloadMissing)
	}
	if p.MinFreeSpaceBytes != nil {
		n := *p.MinFreeSpaceBytes
		if err := checkMinFreeSpace(n); err != nil {
			return Settings{}, nil, err
		}
		next.MinFreeSpaceBytes = n
		values[settingMinFreeSpaceBytes] = strconv.FormatInt(n, 10)
	}
	return next, values, nil
}

// apply sets the fields of w that p sets and adds them to values under
// their keys. It returns a *SettingError for the first invalid value.
func (p WatchFolderPatch) apply(w *WatchFolder, values map[string]string) error {
	if p.Enabled != nil {
		w.Enabled = *p.Enabled
		values[settingWatchFolderEnabled] = strconv.FormatBool(*p.Enabled)
	}
	if p.RescanIntervalHours != nil {
		n := *p.RescanIntervalHours
		if err := checkRescanInterval(n); err != nil {
			return err
		}
		w.RescanIntervalHours = n
		values[settingWatchFolderRescanInterval] = strconv.Itoa(n)
	}
	if p.ProcessedAction != nil {
		a := ProcessedAction(*p.ProcessedAction)
		if err := checkProcessedAction(a); err != nil {
			return err
		}
		w.ProcessedAction = a
		values[settingWatchFolderAction] = string(a)
	}
	return nil
}

// apply sets the fields of a that p sets, but the rate limits, and adds
// them to values under their keys. It returns a *SettingError for the
// first invalid value.
func (p AltSpeedPatch) apply(a *AltSpeed, values map[string]string) error {
	if p.Enabled != nil {
		a.Enabled = *p.Enabled
		values[settingAltSpeedEnabled] = strconv.FormatBool(*p.Enabled)
	}
	if p.Days != nil {
		d, err := schedule.ParseDays(*p.Days)
		if err != nil {
			return &SettingError{Field: settingAltSpeedDays, Err: err}
		}
		a.Days = d
		values[settingAltSpeedDays] = d.String()
	}
	for _, f := range []struct {
		key   string
		value *string
		field *schedule.TimeOfDay
	}{
		{settingAltSpeedFrom, p.From, &a.From},
		{settingAltSpeedTo, p.To, &a.To},
	} {
		if f.value == nil {
			continue
		}
		t, err := schedule.ParseTimeOfDay(*f.value)
		if err != nil {
			return &SettingError{Field: f.key, Err: err}
		}
		*f.field = t
		values[f.key] = t.String()
	}
	return nil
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
	a := &s.AltSpeed
	if err := errors.Join(
		loadSetting(ctx, st, settingAltSpeedEnabled, &a.Enabled, parseBool, logger),
		loadSetting(ctx, st, settingAltSpeedDownloadRateLimit, &a.DownloadRateLimit, parseRateLimit(settingAltSpeedDownloadRateLimit), logger),
		loadSetting(ctx, st, settingAltSpeedUploadRateLimit, &a.UploadRateLimit, parseRateLimit(settingAltSpeedUploadRateLimit), logger),
		loadSetting(ctx, st, settingAltSpeedDays, &a.Days, parseDays, logger),
		loadSetting(ctx, st, settingAltSpeedFrom, &a.From, schedule.ParseTimeOfDay, logger),
		loadSetting(ctx, st, settingAltSpeedTo, &a.To, schedule.ParseTimeOfDay, logger),
		loadSetting(ctx, st, settingSeedRatioLimit, &s.SeedRatioLimit, parseSeedRatioLimit, logger),
		loadSetting(ctx, st, settingSeedTimeLimitMinutes, &s.SeedTimeLimitMinutes, parseSeedTimeLimit, logger),
		loadSetting(ctx, st, settingWatchFolderEnabled, &s.WatchFolder.Enabled, parseBool, logger),
		loadSetting(ctx, st, settingWatchFolderRescanInterval, &s.WatchFolder.RescanIntervalHours, parseRescanInterval, logger),
		loadSetting(ctx, st, settingWatchFolderAction, &s.WatchFolder.ProcessedAction, parseProcessedAction, logger),
		loadSetting(ctx, st, settingAutoRedownloadMissing, &s.AutoRedownloadMissing, parseBool, logger),
		loadSetting(ctx, st, settingMinFreeSpaceBytes, &s.MinFreeSpaceBytes, parseMinFreeSpace, logger),
	); err != nil {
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
//   - the rate limits that apply now, the global or the alternative ones,
//     are set on the engine. If the engine fails, the new limits are still
//     saved and reported: the failure is logged, and the poll loop tries
//     again;
//   - lowered seed limits pause the seeding torrents that reached them at
//     once; raised or turned off, they restart none that a limit paused;
//   - turning AutoRedownloadMissing on checks the files of the completed
//     torrents at once, in the background;
//   - a changed MinFreeSpaceBytes checks the free space at once: the guard
//     may pause the downloads, or end and resume them; 0 ends it;
//   - the channel of SettingsChanged is closed, so the watch folder reads
//     its settings again.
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
	close(s.changed)
	s.changed = make(chan struct{})
	return next, nil
}

// SettingsChanged returns a channel that is closed when the settings next
// change: read the settings after taking it, and take a new one once it is
// closed. It does not wait for the operations, and works after Close too.
func (s *Service) SettingsChanged() <-chan struct{} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.changed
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
	if a := s.settings.AltSpeed; a != prev.AltSpeed {
		s.logger.Info("alternative rate limits changed", "enabled", a.Enabled,
			"download_rate_limit", a.DownloadRateLimit, "upload_rate_limit", a.UploadRateLimit,
			"days", a.Days.String(), "from", a.From.String(), "to", a.To.String())
	}
	s.applyRateLimitsLocked(ctx)
	if s.settings.SeedRatioLimit != prev.SeedRatioLimit || s.settings.SeedTimeLimitMinutes != prev.SeedTimeLimitMinutes {
		s.logger.Info("seed limits changed",
			"seed_ratio_limit", s.settings.SeedRatioLimit, "seed_time_limit_minutes", s.settings.SeedTimeLimitMinutes)
		s.checkSeedLimitsLocked(ctx, time.Now())
	}
	if w := s.settings.WatchFolder; w != prev.WatchFolder {
		s.logger.Info("watch folder settings changed", "enabled", w.Enabled,
			"rescan_interval_hours", w.RescanIntervalHours, "processed_action", string(w.ProcessedAction))
	}
	if on := s.settings.AutoRedownloadMissing; on != prev.AutoRedownloadMissing {
		s.logger.Info("download of missing files changed", "auto_redownload_missing", on)
	}
	s.autoRedownloadChangedLocked(prev.AutoRedownloadMissing)
	if n := s.settings.MinFreeSpaceBytes; n != prev.MinFreeSpaceBytes {
		s.logger.Info("free space guard changed", "min_free_space_bytes", n)
		s.checkSpaceLocked(ctx)
	}
}
