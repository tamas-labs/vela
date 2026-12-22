package service_test

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/schedule"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// alt returns enabled alternative limits of 100 down and 50 up on the
// days given, from from up to to.
func alt(t *testing.T, days, from, to string) service.AltSpeed {
	t.Helper()
	d, err := schedule.ParseDays(strings.Split(days, ","))
	if err != nil {
		t.Fatal(err)
	}
	f, err := schedule.ParseTimeOfDay(from)
	if err != nil {
		t.Fatal(err)
	}
	e, err := schedule.ParseTimeOfDay(to)
	if err != nil {
		t.Fatal(err)
	}
	return service.AltSpeed{Enabled: true, DownloadRateLimit: 100, UploadRateLimit: 50, Days: d, From: f, To: e}
}

// wantAltActive checks what AltSpeedActive reports.
func wantAltActive(t *testing.T, svc *service.Service, want bool) {
	t.Helper()
	if got, err := svc.AltSpeedActive(t.Context()); err != nil || got != want {
		t.Errorf("AltSpeedActive() = %v, %v; want %v", got, err, want)
	}
}

// globalLimits and altLimits are the limits of the tests: the global ones
// of the options, and those of alt.
func globalLimits() engine.RateLimits { return engine.RateLimits{Download: 1000, Upload: 500} }
func altLimits() engine.RateLimits    { return engine.RateLimits{Download: 100, Upload: 50} }

// TestAltSpeedSchedule runs the poll loop through a window: the limits
// switch at its start and end, and the engine is called only then. The
// bubble's clock starts on Saturday 1 January 2000, 00:00 UTC.
func TestAltSpeedSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := newLimitEngine(t)
		var logs syncBuffer
		svc, _ := newServiceWith(t, eng, newStore(t), service.Options{
			MaxActiveDownloads: 1, DownloadRateLimit: 1000, UploadRateLimit: 500,
			AltSpeed: alt(t, "sat", "00:05", "00:10"), Location: time.UTC,
			PollInterval: pollInterval, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
		})
		wantLimits(t, eng, globalLimits())
		wantAltActive(t, svc, false)

		time.Sleep(5*time.Minute - pollInterval)
		nextPoll() // 00:05
		wantLimits(t, eng, altLimits())
		wantAltActive(t, svc, true)

		time.Sleep(5*time.Minute - pollInterval)
		synctest.Wait() // 00:09:59
		wantAltActive(t, svc, true)
		nextPoll() // 00:10
		wantLimits(t, eng, globalLimits())
		wantAltActive(t, svc, false)

		if n := eng.setLimitCalls(); n != 3 {
			t.Errorf("SetRateLimits calls = %d, want 3: New, the start and the end", n)
		}
		for _, want := range []string{"alternative rate limits apply", "alternative rate limits no longer apply"} {
			if strings.Count(logs.String(), want) != 1 {
				t.Errorf("log %q, want %q once", logs.String(), want)
			}
		}
	})
}

// TestAltSpeedActiveAtStart checks that New sets the alternative limits if
// they apply at once, before the first round of the poll loop.
func TestAltSpeedActiveAtStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := newLimitEngine(t)
		svc, _ := newServiceWith(t, eng, newStore(t), service.Options{
			MaxActiveDownloads: 1, DownloadRateLimit: 1000, UploadRateLimit: 500,
			AltSpeed: alt(t, "fri", "22:00", "06:00"), Location: time.UTC, PollInterval: noPoll,
		})
		// Saturday 00:00 is in Friday's window past midnight.
		wantLimits(t, eng, altLimits())
		wantAltActive(t, svc, true)
	})
}

// TestUpdateAltSpeedAtOnce checks that a change of the alternative limits
// takes effect at once, without waiting for the poll loop.
func TestUpdateAltSpeedAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := newStore(t)
		eng := newLimitEngine(t)
		svc, _ := newServiceWith(t, eng, db, service.Options{
			MaxActiveDownloads: 1, DownloadRateLimit: 1000, UploadRateLimit: 500,
			Location: time.UTC, PollInterval: noPoll,
		})
		wantAltActive(t, svc, false)

		on, down, up := true, int64(100), int64(50)
		days, from, to := []string{"sun", "sat"}, "00:00", "00:00"
		got, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{AltSpeed: &service.AltSpeedPatch{
			Enabled: &on, DownloadRateLimit: &down, UploadRateLimit: &up, Days: &days, From: &from, To: &to,
		}})
		if err != nil {
			t.Fatalf("UpdateSettings() error = %v", err)
		}
		want := service.AltSpeed{Enabled: true, DownloadRateLimit: 100, UploadRateLimit: 50, Days: 1<<time.Saturday | 1<<time.Sunday}
		if got.AltSpeed != want {
			t.Errorf("UpdateSettings().AltSpeed = %+v, want %+v", got.AltSpeed, want)
		}
		wantLimits(t, eng, altLimits())
		wantAltActive(t, svc, true)
		for key, value := range map[string]string{
			"AltSpeed.Enabled":           "true",
			"AltSpeed.DownloadRateLimit": "100",
			"AltSpeed.UploadRateLimit":   "50",
			"AltSpeed.Days":              "sat,sun",
			"AltSpeed.From":              "00:00",
			"AltSpeed.To":                "00:00",
		} {
			if saved, err := db.GetSetting(t.Context(), key); err != nil || saved != value {
				t.Errorf("saved %s = %q, %v; want %q", key, saved, err, value)
			}
		}

		// A field alone: the others stay.
		weekdays := []string{"mon"}
		got, err = svc.UpdateSettings(t.Context(), service.SettingsPatch{AltSpeed: &service.AltSpeedPatch{Days: &weekdays}})
		if err != nil {
			t.Fatal(err)
		}
		want.Days = 1 << time.Monday
		if got.AltSpeed != want {
			t.Errorf("UpdateSettings(Days).AltSpeed = %+v, want %+v", got.AltSpeed, want)
		}
		wantLimits(t, eng, globalLimits())
		wantAltActive(t, svc, false)

		// Back on Saturday, then off.
		weekdays = []string{"sat"}
		if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{AltSpeed: &service.AltSpeedPatch{Days: &weekdays}}); err != nil {
			t.Fatal(err)
		}
		wantLimits(t, eng, altLimits())
		off := false
		if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{AltSpeed: &service.AltSpeedPatch{Enabled: &off}}); err != nil {
			t.Fatal(err)
		}
		wantLimits(t, eng, globalLimits())
		wantAltActive(t, svc, false)

		// A change of the global limits while the alternative ones apply
		// is saved, and applies once they end.
		on = true
		if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{AltSpeed: &service.AltSpeedPatch{Enabled: &on}}); err != nil {
			t.Fatal(err)
		}
		global := int64(2000)
		if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{DownloadRateLimit: &global}); err != nil {
			t.Fatal(err)
		}
		wantLimits(t, eng, altLimits())
		if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{AltSpeed: &service.AltSpeedPatch{Enabled: &off}}); err != nil {
			t.Fatal(err)
		}
		wantLimits(t, eng, engine.RateLimits{Download: 2000, Upload: 500})
	})
}

// TestAltSpeedPersists checks that the saved alternative limits hold after
// a restart over the configured ones, field by field.
func TestAltSpeedPersists(t *testing.T) {
	db := newStore(t)
	svc, _ := newServiceWith(t, newLimitEngine(t), db, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
	from, up := "22:00", int64(7)
	if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{AltSpeed: &service.AltSpeedPatch{From: &from, UploadRateLimit: &up}}); err != nil {
		t.Fatal(err)
	}
	configured := alt(t, "mon", "08:00", "23:00")
	again, _ := newServiceWith(t, newLimitEngine(t), db, service.Options{MaxActiveDownloads: 1, AltSpeed: configured, PollInterval: noPoll})
	want := configured
	want.From, want.UploadRateLimit = 22*60, 7
	wantSettings(t, again, service.Settings{MaxActiveDownloads: 1, AltSpeed: want, WatchFolder: watchOff()})
}

// TestInvalidSavedAltSpeedIgnored checks that an invalid saved value is
// logged and the configured one is used.
func TestInvalidSavedAltSpeedIgnored(t *testing.T) {
	for key, value := range map[string]string{
		"AltSpeed.Enabled":           "yes",
		"AltSpeed.DownloadRateLimit": "-1",
		"AltSpeed.UploadRateLimit":   "x",
		"AltSpeed.Days":              "",
		"AltSpeed.From":              "8:00",
		"AltSpeed.To":                "24:00",
	} {
		t.Run(key, func(t *testing.T) {
			db := newStore(t)
			if err := db.SetSetting(t.Context(), key, value); err != nil {
				t.Fatal(err)
			}
			configured := alt(t, "mon", "08:00", "23:00")
			var logs syncBuffer
			svc, _ := newServiceWith(t, newLimitEngine(t), db, service.Options{
				MaxActiveDownloads: 1, AltSpeed: configured, PollInterval: noPoll, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
			})
			wantSettings(t, svc, service.Settings{MaxActiveDownloads: 1, AltSpeed: configured, WatchFolder: watchOff()})
			if !strings.Contains(logs.String(), "saved setting is invalid") || !strings.Contains(logs.String(), key) {
				t.Errorf("log %q, want the invalid %s", logs.String(), key)
			}
		})
	}
}

// TestUpdateAltSpeedInvalid checks that an invalid value names its field,
// and that nothing changes, not even the valid fields of the same patch.
func TestUpdateAltSpeedInvalid(t *testing.T) {
	neg, on := int64(-1), true
	noDays, badDay, twice := []string{}, []string{"mon", "holiday"}, []string{"sun", "sun"}
	badFrom, badTo := "7:00", "23:60"
	for _, tt := range []struct {
		field string
		patch service.AltSpeedPatch
		want  string
	}{
		{"AltSpeed.DownloadRateLimit", service.AltSpeedPatch{DownloadRateLimit: &neg}, "-1 is negative; 0 is no limit"},
		{"AltSpeed.UploadRateLimit", service.AltSpeedPatch{UploadRateLimit: &neg}, "-1 is negative; 0 is no limit"},
		{"AltSpeed.Days", service.AltSpeedPatch{Days: &noDays}, "no day given, want at least one"},
		{"AltSpeed.Days", service.AltSpeedPatch{Days: &badDay}, `"holiday" is not a day`},
		{"AltSpeed.Days", service.AltSpeedPatch{Days: &twice}, `"sun" is given twice`},
		{"AltSpeed.From", service.AltSpeedPatch{From: &badFrom}, `"7:00" is not a time of day`},
		{"AltSpeed.To", service.AltSpeedPatch{To: &badTo}, `"23:60" is not a time of day`},
	} {
		t.Run(tt.field+" "+tt.want, func(t *testing.T) {
			db := newStore(t)
			eng := newLimitEngine(t)
			svc, _ := newServiceWith(t, eng, db, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
			p := tt.patch
			p.Enabled = &on
			_, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{AltSpeed: &p})
			var serr *service.SettingError
			if !errors.As(err, &serr) || serr.Field != tt.field || !errors.Is(err, engine.ErrInvalidInput) {
				t.Fatalf("UpdateSettings() error = %v, want a SettingError of %s", err, tt.field)
			}
			if !strings.HasPrefix(err.Error(), tt.field+": ") || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want %s: ...%s", err, tt.field, tt.want)
			}
			wantSettings(t, svc, service.Settings{MaxActiveDownloads: 1, AltSpeed: altOff(), WatchFolder: watchOff()})
			if _, err := db.GetSetting(t.Context(), "AltSpeed.Enabled"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("saved AltSpeed.Enabled: error = %v, want ErrNotFound", err)
			}
		})
	}
}

// TestNewInvalidAltSpeed checks that New refuses invalid alternative limits
// in the options.
func TestNewInvalidAltSpeed(t *testing.T) {
	for name, a := range map[string]service.AltSpeed{
		"no days":        {Enabled: true},
		"negative":       {Days: schedule.AllDays, DownloadRateLimit: -1},
		"From past 24 h": {Days: schedule.AllDays, From: schedule.MinutesPerDay},
		"To negative":    {Days: schedule.AllDays, To: -1},
	} {
		_, err := service.New(t.Context(), newLimitEngine(t), newStore(t), service.Options{DownloadDir: t.TempDir(), MaxActiveDownloads: 1, AltSpeed: a})
		var serr *service.SettingError
		if !errors.As(err, &serr) || !strings.HasPrefix(serr.Field, "AltSpeed.") {
			t.Errorf("%s: New() error = %v, want a SettingError of AltSpeed", name, err)
		}
	}
}
