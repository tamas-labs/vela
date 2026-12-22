package service_test

import (
	"errors"
	"testing"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/schedule"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// setLimit sets MaxActiveDownloads through UpdateSettings.
func setLimit(t *testing.T, svc *service.Service, n int) {
	t.Helper()
	got, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{MaxActiveDownloads: &n})
	if err != nil {
		t.Fatalf("UpdateSettings(MaxActiveDownloads %d) error = %v", n, err)
	}
	if got.MaxActiveDownloads != n {
		t.Fatalf("UpdateSettings(MaxActiveDownloads %d) = %+v", n, got)
	}
}

// altOff is the AltSpeed of the zero Options: off, on every day, the whole
// day.
func altOff() service.AltSpeed {
	return service.AltSpeed{Days: schedule.AllDays}
}

// watchOff is the watch folder of a service whose options leave it out.
func watchOff() service.WatchFolder {
	return service.WatchFolder{ProcessedAction: service.ProcessedKeep}
}

// wantSettings checks the settings the service reports.
func wantSettings(t *testing.T, svc *service.Service, want service.Settings) {
	t.Helper()
	got, err := svc.Settings(t.Context())
	if err != nil || got != want {
		t.Errorf("Settings() = %+v, %v; want %+v", got, err, want)
	}
}

func TestSettingsDefaults(t *testing.T) {
	svc, _ := queueService(t, 4, noPoll)
	wantSettings(t, svc, service.Settings{MaxActiveDownloads: 4, AltSpeed: altOff(), WatchFolder: watchOff()})
}

func TestUpdateSettingsEmptyPatch(t *testing.T) {
	db := newStore(t)
	svc, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 2, PollInterval: noPoll})
	got, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{})
	if err != nil || got != (service.Settings{MaxActiveDownloads: 2, AltSpeed: altOff(), WatchFolder: watchOff()}) {
		t.Fatalf("UpdateSettings({}) = %+v, %v; want the current settings", got, err)
	}
	if _, err := db.GetSetting(t.Context(), "MaxActiveDownloads"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("saved setting after an empty patch: error = %v, want ErrNotFound", err)
	}
}

// TestUpdateSettingsInvalid checks that an invalid value names its field,
// and that nothing changes: neither the store nor the running settings.
func TestUpdateSettingsInvalid(t *testing.T) {
	for _, n := range []int{0, -1, 21} {
		db := newStore(t)
		svc, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 2, PollInterval: noPoll})
		_, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{MaxActiveDownloads: &n})
		var serr *service.SettingError
		if !errors.As(err, &serr) || serr.Field != "MaxActiveDownloads" || !errors.Is(err, engine.ErrInvalidInput) {
			t.Fatalf("UpdateSettings(MaxActiveDownloads %d) error = %v, want a SettingError of MaxActiveDownloads matching ErrInvalidInput", n, err)
		}
		if want := "MaxActiveDownloads: " + serr.Err.Error(); err.Error() != want {
			t.Errorf("error message = %q, want %q", err, want)
		}
		wantSettings(t, svc, service.Settings{MaxActiveDownloads: 2, AltSpeed: altOff(), WatchFolder: watchOff()})
		if _, err := db.GetSetting(t.Context(), "MaxActiveDownloads"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("saved setting after an invalid patch: error = %v, want ErrNotFound", err)
		}
	}
}

func TestSettingErrorMessage(t *testing.T) {
	n := 25
	svc, _ := queueService(t, 1, noPoll)
	_, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{MaxActiveDownloads: &n})
	if want := "MaxActiveDownloads: 25 is out of range 1-20"; err == nil || err.Error() != want {
		t.Errorf("UpdateSettings() error = %v, want %q", err, want)
	}
}

// TestUpdateSettingsPersists checks that a value saved by UpdateSettings
// holds after a restart, also when it equals the configured one: it is
// saved, so it holds when the configuration changes.
func TestUpdateSettingsPersists(t *testing.T) {
	db := newStore(t)
	svc, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 3, PollInterval: noPoll})
	setLimit(t, svc, 3)
	again, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 5, PollInterval: noPoll})
	wantSettings(t, again, service.Settings{MaxActiveDownloads: 3, AltSpeed: altOff(), WatchFolder: watchOff()})
}
