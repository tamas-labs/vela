package service_test

import (
	"errors"
	"testing"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

func TestWatchFolderSettings(t *testing.T) {
	db := newStore(t)
	configured := service.WatchFolder{Enabled: true, RescanIntervalHours: 12, ProcessedAction: service.ProcessedRename}
	svc, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll, WatchFolder: configured})
	wantSettings(t, svc, service.Settings{MaxActiveDownloads: 1, AltSpeed: altOff(), WatchFolder: configured})

	// Only the fields the patch sets change.
	off, hours := false, 0
	got, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{
		WatchFolder: &service.WatchFolderPatch{Enabled: &off, RescanIntervalHours: &hours},
	})
	if err != nil {
		t.Fatalf("UpdateSettings() error = %v", err)
	}
	want := service.WatchFolder{ProcessedAction: service.ProcessedRename}
	if got.WatchFolder != want {
		t.Errorf("UpdateSettings() WatchFolder = %+v, want %+v", got.WatchFolder, want)
	}
	for key, value := range map[string]string{"WatchFolder.Enabled": "false", "WatchFolder.RescanIntervalHours": "0"} {
		if got, err := db.GetSetting(t.Context(), key); err != nil || got != value {
			t.Errorf("saved %s = %q, %v; want %q", key, got, err, value)
		}
	}
	if _, err := db.GetSetting(t.Context(), "WatchFolder.ProcessedAction"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("saved WatchFolder.ProcessedAction: error = %v, want ErrNotFound", err)
	}

	// The saved values hold after a restart with other options.
	keep := "keep"
	if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{
		WatchFolder: &service.WatchFolderPatch{ProcessedAction: &keep},
	}); err != nil {
		t.Fatalf("UpdateSettings(ProcessedAction keep) error = %v", err)
	}
	again, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll, WatchFolder: configured})
	wantSettings(t, again, service.Settings{MaxActiveDownloads: 1, AltSpeed: altOff(), WatchFolder: watchOff()})
}

func TestUpdateWatchFolderInvalid(t *testing.T) {
	hours := func(n int) service.SettingsPatch {
		return service.SettingsPatch{WatchFolder: &service.WatchFolderPatch{RescanIntervalHours: &n}}
	}
	action := func(a string) service.SettingsPatch {
		return service.SettingsPatch{WatchFolder: &service.WatchFolderPatch{ProcessedAction: &a}}
	}
	on := true
	for _, tt := range []struct {
		name  string
		patch service.SettingsPatch
		field string
	}{
		{"interval negative", hours(-1), "WatchFolder.RescanIntervalHours"},
		{"interval over a week", hours(169), "WatchFolder.RescanIntervalHours"},
		{"unknown action", action("delete"), "WatchFolder.ProcessedAction"},
		{"empty action", action(""), "WatchFolder.ProcessedAction"},
		// A valid field with an invalid one changes nothing either.
		{"enabled with an invalid action", service.SettingsPatch{
			WatchFolder: &service.WatchFolderPatch{Enabled: &on, ProcessedAction: new(string)},
		}, "WatchFolder.ProcessedAction"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := newStore(t)
			svc, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
			changed := svc.SettingsChanged()
			_, err := svc.UpdateSettings(t.Context(), tt.patch)
			var serr *service.SettingError
			if !errors.As(err, &serr) || serr.Field != tt.field || !errors.Is(err, engine.ErrInvalidInput) {
				t.Fatalf("UpdateSettings() error = %v, want a SettingError of %s", err, tt.field)
			}
			wantSettings(t, svc, service.Settings{MaxActiveDownloads: 1, AltSpeed: altOff(), WatchFolder: watchOff()})
			for _, key := range []string{"WatchFolder.Enabled", tt.field} {
				if _, err := db.GetSetting(t.Context(), key); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("saved %s after an invalid patch: error = %v, want ErrNotFound", key, err)
				}
			}
			select {
			case <-changed:
				t.Error("SettingsChanged closed after an invalid patch")
			default:
			}
		})
	}
}

func TestInvalidSavedWatchFolderIgnored(t *testing.T) {
	configured := service.WatchFolder{Enabled: true, RescanIntervalHours: 6, ProcessedAction: service.ProcessedRename}
	for key, values := range map[string][]string{
		"WatchFolder.Enabled":             {"yes", ""},
		"WatchFolder.RescanIntervalHours": {"-1", "169", "1.5"},
		"WatchFolder.ProcessedAction":     {"delete", "KEEP", ""},
	} {
		for _, value := range values {
			t.Run(key+" "+value, func(t *testing.T) {
				db := newStore(t)
				if err := db.SetSetting(t.Context(), key, value); err != nil {
					t.Fatal(err)
				}
				svc, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll, WatchFolder: configured})
				wantSettings(t, svc, service.Settings{MaxActiveDownloads: 1, AltSpeed: altOff(), WatchFolder: configured})
			})
		}
	}
}

func TestNewInvalidWatchFolder(t *testing.T) {
	for _, w := range []service.WatchFolder{
		{RescanIntervalHours: -1},
		{RescanIntervalHours: 200},
		{ProcessedAction: "move"},
	} {
		opts := service.Options{MaxActiveDownloads: 1, DownloadDir: t.TempDir(), WatchFolder: w}
		if _, err := service.New(t.Context(), fake.New(), newStore(t), opts); !errors.Is(err, engine.ErrInvalidInput) {
			t.Errorf("New(WatchFolder %+v) error = %v, want ErrInvalidInput", w, err)
		}
	}
}

// TestSettingsChanged checks that the channel is closed by each change of
// the settings, and that the next one is a new, open channel.
func TestSettingsChanged(t *testing.T) {
	svc, _ := queueService(t, 1, noPoll)
	first := svc.SettingsChanged()
	if svc.SettingsChanged() != first {
		t.Fatal("SettingsChanged returned another channel without a change")
	}
	select {
	case <-first:
		t.Fatal("SettingsChanged closed before a change")
	default:
	}
	on := true
	if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{WatchFolder: &service.WatchFolderPatch{Enabled: &on}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-first:
	default:
		t.Fatal("SettingsChanged not closed after a change")
	}
	second := svc.SettingsChanged()
	select {
	case <-second:
		t.Fatal("the next channel of SettingsChanged is closed")
	default:
	}
	// Any change closes it, not only one of the watch folder.
	n := 2
	if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{MaxActiveDownloads: &n}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-second:
	default:
		t.Fatal("SettingsChanged not closed after a change of another setting")
	}
}
