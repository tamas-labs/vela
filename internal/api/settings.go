package api

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/service"
)

// Settings is what the settings endpoints need of the service.
type Settings interface {
	// Settings returns the current settings.
	Settings(ctx context.Context) (service.Settings, error)
	// UpdateSettings changes the settings the patch sets, all or nothing,
	// and returns them all. An invalid value is a *service.SettingError.
	UpdateSettings(ctx context.Context, p service.SettingsPatch) (service.Settings, error)
	// AltSpeedActive reports whether the alternative rate limits apply now,
	// for /stats.
	AltSpeedActive(ctx context.Context) (bool, error)
	// LowDiskSpaceActive reports whether the free space guard holds the
	// downloads back now, for /stats.
	LowDiskSpaceActive(ctx context.Context) (bool, error)
}

var _ Settings = (*service.Service)(nil)

// GetSettings answers with the current settings.
func (s *Server) GetSettings(ctx context.Context, _ gen.GetSettingsRequestObject) (gen.GetSettingsResponseObject, error) {
	st, err := s.settings.Settings(ctx)
	if err != nil {
		return nil, err
	}
	return gen.GetSettings200JSONResponse(settingsDTO(st)), nil
}

// UpdateSettings changes the settings the body has and answers with all of
// them. The body is decoded here, strictly: see decodeStrict.
func (s *Server) UpdateSettings(ctx context.Context, req gen.UpdateSettingsRequestObject) (gen.UpdateSettingsResponseObject, error) {
	if req.Body == nil {
		return nil, fmt.Errorf("%w: no body", engine.ErrInvalidInput)
	}
	var patch gen.SettingsPatch
	if err := decodeStrict(*req.Body, &patch); err != nil {
		return nil, err
	}
	st, err := s.settings.UpdateSettings(ctx, service.SettingsPatch{
		MaxActiveDownloads:   patch.MaxActiveDownloads,
		DownloadRateLimit:    patch.DownloadRateLimit,
		UploadRateLimit:      patch.UploadRateLimit,
		AltSpeed:             altSpeedPatch(patch.AltSpeed),
		SeedRatioLimit:       patch.SeedRatioLimit,
		SeedTimeLimitMinutes: patch.SeedTimeLimitMinutes,
		WatchFolder:          watchFolderPatch(patch.WatchFolder),

		AutoRedownloadMissing: patch.AutoRedownloadMissing,
		MinFreeSpaceBytes:     patch.MinFreeSpaceBytes,
	})
	if err != nil {
		return nil, err
	}
	return gen.UpdateSettings200JSONResponse(settingsDTO(st)), nil
}

// altSpeedPatch returns the change of the alternative rate limits for the
// service, nil if p is. The service checks the days and the times, so an
// unknown day is refused with the field's name like any invalid value.
func altSpeedPatch(p *gen.AltSpeedPatch) *service.AltSpeedPatch {
	if p == nil {
		return nil
	}
	out := &service.AltSpeedPatch{
		Enabled:           p.Enabled,
		DownloadRateLimit: p.DownloadRateLimit,
		UploadRateLimit:   p.UploadRateLimit,
		From:              p.From,
		To:                p.To,
	}
	if p.Days != nil {
		days := make([]string, len(*p.Days))
		for i, d := range *p.Days {
			days[i] = string(d)
		}
		out.Days = &days
	}
	return out
}

// watchFolderPatch returns the change of the watch folder for the
// service, nil if p is. The service checks the action, so an unknown one is
// refused with the field's name like any invalid value.
func watchFolderPatch(p *gen.WatchFolderPatch) *service.WatchFolderPatch {
	if p == nil {
		return nil
	}
	out := &service.WatchFolderPatch{Enabled: p.Enabled, RescanIntervalHours: p.RescanIntervalHours}
	if p.ProcessedAction != nil {
		a := string(*p.ProcessedAction)
		out.ProcessedAction = &a
	}
	return out
}

// settingsDTO returns the settings as the API reports them.
func settingsDTO(st service.Settings) gen.Settings {
	a := st.AltSpeed
	names := a.Days.Names()
	days := make([]gen.Weekday, len(names))
	for i, n := range names {
		days[i] = gen.Weekday(n)
	}
	return gen.Settings{
		MaxActiveDownloads: st.MaxActiveDownloads,
		DownloadRateLimit:  st.DownloadRateLimit,
		UploadRateLimit:    st.UploadRateLimit,
		AltSpeed: gen.AltSpeed{
			Enabled:           a.Enabled,
			DownloadRateLimit: a.DownloadRateLimit,
			UploadRateLimit:   a.UploadRateLimit,
			Days:              days,
			From:              a.From.String(),
			To:                a.To.String(),
		},
		SeedRatioLimit:       st.SeedRatioLimit,
		SeedTimeLimitMinutes: st.SeedTimeLimitMinutes,
		WatchFolder: gen.WatchFolder{
			Enabled:             st.WatchFolder.Enabled,
			RescanIntervalHours: st.WatchFolder.RescanIntervalHours,
			ProcessedAction:     gen.ProcessedAction(st.WatchFolder.ProcessedAction),
		},
		AutoRedownloadMissing: st.AutoRedownloadMissing,
		MinFreeSpaceBytes:     st.MinFreeSpaceBytes,
	}
}

// settingName returns the API's name of a setting of the service: each
// dotted part with its first letter in lower case, e.g. MaxActiveDownloads
// is maxActiveDownloads, AltSpeed.From altSpeed.from.
func settingName(field string) string {
	parts := strings.Split(field, ".")
	for i, p := range parts {
		if p == "" {
			continue
		}
		r, size := utf8.DecodeRuneInString(p)
		parts[i] = string(unicode.ToLower(r)) + p[size:]
	}
	return strings.Join(parts, ".")
}
