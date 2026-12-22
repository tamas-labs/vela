package service_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// limitEngine is the fake engine that records the calls of SetRateLimits
// and Add in order, and fails SetRateLimits while failLimits is set.
type limitEngine struct {
	*fake.Engine
	failLimits atomic.Bool

	mu    sync.Mutex
	calls []string
}

func newLimitEngine(t *testing.T) *limitEngine {
	t.Helper()
	e := &limitEngine{Engine: fake.New()}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func (e *limitEngine) record(call string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, call)
}

func (e *limitEngine) SetRateLimits(ctx context.Context, limits engine.RateLimits) error {
	if e.failLimits.Load() {
		return errInjected
	}
	e.record("SetRateLimits")
	return e.Engine.SetRateLimits(ctx, limits)
}

func (e *limitEngine) Add(ctx context.Context, req engine.AddRequest) (engine.Status, error) {
	e.record("Add")
	return e.Engine.Add(ctx, req)
}

// setLimitCalls returns how many times SetRateLimits succeeded.
func (e *limitEngine) setLimitCalls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, c := range e.calls {
		if c == "SetRateLimits" {
			n++
		}
	}
	return n
}

// wantLimits checks the limits the engine has.
func wantLimits(t *testing.T, eng interface{ RateLimits() engine.RateLimits }, want engine.RateLimits) {
	t.Helper()
	if got := eng.RateLimits(); got != want {
		t.Errorf("engine rate limits = %+v, want %+v", got, want)
	}
}

// TestRateLimitsAtStart checks that New sets the configured limits on the
// engine before it restores the saved torrents, and that saved limits
// override the configured ones.
func TestRateLimitsAtStart(t *testing.T) {
	db := newStore(t)
	if _, err := db.CreateTorrent(t.Context(), store.Torrent{InfoHash: enginetest.Hash("saved"), Magnet: magnet("saved").Magnet, AddedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSetting(t.Context(), "UploadRateLimit", "2000"); err != nil {
		t.Fatal(err)
	}
	eng := newLimitEngine(t)
	svc, _ := newServiceWith(t, eng, db, service.Options{
		MaxActiveDownloads: 1, DownloadRateLimit: 1000, UploadRateLimit: 5000, PollInterval: noPoll,
	})
	wantLimits(t, eng, engine.RateLimits{Download: 1000, Upload: 2000})
	wantSettings(t, svc, service.Settings{MaxActiveDownloads: 1, DownloadRateLimit: 1000, UploadRateLimit: 2000, AltSpeed: altOff(), WatchFolder: watchOff()})
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if want := []string{"SetRateLimits", "Add"}; !slices.Equal(eng.calls, want) {
		t.Errorf("engine calls = %v, want %v: the limits before the restore", eng.calls, want)
	}
}

// TestUpdateRateLimits checks that a PATCH sets the limits on the engine at
// once, and that the engine is called only when they change.
func TestUpdateRateLimits(t *testing.T) {
	eng := newLimitEngine(t)
	svc, _ := newServiceWith(t, eng, newStore(t), service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
	if n := eng.setLimitCalls(); n != 1 {
		t.Fatalf("SetRateLimits calls after New = %d, want 1", n)
	}

	down, up := int64(1<<20), int64(512<<10)
	got, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{DownloadRateLimit: &down, UploadRateLimit: &up})
	if err != nil {
		t.Fatalf("UpdateSettings() error = %v", err)
	}
	if want := (service.Settings{MaxActiveDownloads: 1, DownloadRateLimit: down, UploadRateLimit: up, AltSpeed: altOff(), WatchFolder: watchOff()}); got != want {
		t.Errorf("UpdateSettings() = %+v, want %+v", got, want)
	}
	wantLimits(t, eng, engine.RateLimits{Download: down, Upload: up})

	// The same limits again, and another setting: no call.
	n := 2
	for _, p := range []service.SettingsPatch{{DownloadRateLimit: &down}, {MaxActiveDownloads: &n}} {
		if _, err := svc.UpdateSettings(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	if n := eng.setLimitCalls(); n != 2 {
		t.Errorf("SetRateLimits calls = %d, want 2: only New and the change", n)
	}

	// 0 lifts the limit.
	var zero int64
	if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{DownloadRateLimit: &zero}); err != nil {
		t.Fatal(err)
	}
	wantLimits(t, eng, engine.RateLimits{Upload: up})
}

func TestUpdateRateLimitsInvalid(t *testing.T) {
	for _, tc := range []struct {
		field string
		patch func(n *int64) service.SettingsPatch
	}{
		{"DownloadRateLimit", func(n *int64) service.SettingsPatch { return service.SettingsPatch{DownloadRateLimit: n} }},
		{"UploadRateLimit", func(n *int64) service.SettingsPatch { return service.SettingsPatch{UploadRateLimit: n} }},
	} {
		t.Run(tc.field, func(t *testing.T) {
			db := newStore(t)
			eng := newLimitEngine(t)
			svc, _ := newServiceWith(t, eng, db, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
			// With a valid change of the other limit: nothing is saved.
			n, other := int64(-1), int64(100)
			p := tc.patch(&n)
			if p.DownloadRateLimit == nil {
				p.DownloadRateLimit = &other
			} else {
				p.UploadRateLimit = &other
			}
			_, err := svc.UpdateSettings(t.Context(), p)
			var serr *service.SettingError
			if !errors.As(err, &serr) || serr.Field != tc.field {
				t.Fatalf("UpdateSettings(%s -1) error = %v, want a SettingError of %s", tc.field, err, tc.field)
			}
			if want := tc.field + ": -1 is negative; 0 is no limit"; err.Error() != want {
				t.Errorf("error = %q, want %q", err, want)
			}
			wantSettings(t, svc, service.Settings{MaxActiveDownloads: 1, AltSpeed: altOff(), WatchFolder: watchOff()})
			wantLimits(t, eng, engine.RateLimits{})
			for _, key := range []string{"DownloadRateLimit", "UploadRateLimit"} {
				if _, err := db.GetSetting(t.Context(), key); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("saved %s: error = %v, want ErrNotFound", key, err)
				}
			}
		})
	}
	if _, err := service.New(t.Context(), fake.New(), newStore(t), service.Options{DownloadDir: t.TempDir(), MaxActiveDownloads: 1, UploadRateLimit: -1}); err == nil {
		t.Error("New() with UploadRateLimit -1 error = nil, want an error")
	}
}

func TestInvalidSavedRateLimitIgnored(t *testing.T) {
	for _, value := range []string{"abc", "-5", "1.5"} {
		t.Run(value, func(t *testing.T) {
			db := newStore(t)
			if err := db.SetSetting(t.Context(), "DownloadRateLimit", value); err != nil {
				t.Fatal(err)
			}
			eng := newLimitEngine(t)
			newServiceWith(t, eng, db, service.Options{MaxActiveDownloads: 1, DownloadRateLimit: 300, PollInterval: noPoll})
			wantLimits(t, eng, engine.RateLimits{Download: 300})
		})
	}
}

// TestRateLimitsRetried checks that limits the engine refused are saved
// anyway, and that the poll loop sets them once the engine takes them.
func TestRateLimitsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := newStore(t)
		eng := newLimitEngine(t)
		eng.failLimits.Store(true)
		svc, _ := newServiceWith(t, eng, db, service.Options{MaxActiveDownloads: 1, PollInterval: pollInterval})

		down := int64(4096)
		got, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{DownloadRateLimit: &down})
		if err != nil || got.DownloadRateLimit != down {
			t.Fatalf("UpdateSettings() with a failing engine = %+v, %v; want the new limit saved", got, err)
		}
		if saved, err := db.GetSetting(t.Context(), "DownloadRateLimit"); err != nil || saved != "4096" {
			t.Errorf("saved limit = %q, %v; want 4096", saved, err)
		}
		nextPoll()
		if n := eng.setLimitCalls(); n != 0 {
			t.Fatalf("SetRateLimits succeeded %d times while failing", n)
		}

		eng.failLimits.Store(false)
		nextPoll()
		wantLimits(t, eng, engine.RateLimits{Download: down})
		nextPoll()
		if n := eng.setLimitCalls(); n != 1 {
			t.Errorf("SetRateLimits calls = %d, want 1: once the engine takes them, no more", n)
		}
	})
}
