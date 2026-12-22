package service_test

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// seedSize is the size of the torrents of the seed limit tests.
const seedSize = 1000

// addSeeding adds a .torrent file named name, of seedSize bytes, with its
// data under root, and makes it seed in the engine; the next round of the
// poll loop saves its completion.
func addSeeding(t *testing.T, svc *service.Service, eng *fake.Engine, root, name string) engine.InfoHash {
	t.Helper()
	data, hash := enginetest.Torrent(name, seedSize)
	if _, err := svc.Add(t.Context(), service.Source{Torrent: data}, "", false); err != nil {
		t.Fatalf("Add(%s) error = %v", name, err)
	}
	writeData(t, root, name, seedSize)
	if err := eng.Update(hash, func(st *engine.Status) {
		st.BytesCompleted, st.Progress, st.State = st.Size, 1, engine.StateSeeding
	}); err != nil {
		t.Fatal(err)
	}
	nextPoll()
	return hash
}

// setUploaded sets the engine's upload counter of the torrent.
func setUploaded(t *testing.T, eng *fake.Engine, hash engine.InfoHash, n int64) {
	t.Helper()
	if err := eng.Update(hash, func(st *engine.Status) { st.BytesUploaded = n }); err != nil {
		t.Fatal(err)
	}
}

// nextSeedCheck lets a minute pass: the poll loop checks the seed limits and
// saves the uploaded bytes once. Call it inside synctest.Test, on a service
// polling every pollInterval.
func nextSeedCheck() {
	time.Sleep(time.Minute)
	synctest.Wait()
}

// wantSeeding checks that the service reports the torrent seeding, with the
// uploaded bytes given.
func wantSeeding(t *testing.T, svc *service.Service, hash engine.InfoHash, uploaded int64) {
	t.Helper()
	got := get(t, svc, hash)
	if got.State != engine.StateSeeding || got.PauseReason != "" || got.UploadedBytes != uploaded {
		t.Errorf("torrent = %s, pause reason %q, %d bytes uploaded; want %s, no reason, %d bytes",
			got.State, got.PauseReason, got.UploadedBytes, engine.StateSeeding, uploaded)
	}
}

// wantSeedLimited checks that the service reports the torrent paused by a
// seed limit, not by the user, and that the store has the reason.
func wantSeedLimited(t *testing.T, svc *service.Service, db store.Store, hash engine.InfoHash) {
	t.Helper()
	got := get(t, svc, hash)
	if got.State != engine.StatePaused || got.PauseReason != service.PauseSeedLimit || got.Paused {
		t.Errorf("torrent = %s, pause reason %q, paused by the user %v; want %s, %q, false",
			got.State, got.PauseReason, got.Paused, engine.StatePaused, service.PauseSeedLimit)
	}
	row := saved(t, db, hash)
	if row.PauseReason != string(service.PauseSeedLimit) || row.Paused || row.SeedLimitExempt {
		t.Errorf("saved torrent: PauseReason %q, Paused %v, SeedLimitExempt %v; want %q, false, false",
			row.PauseReason, row.Paused, row.SeedLimitExempt, service.PauseSeedLimit)
	}
}

func TestSeedRatioLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs syncBuffer
		eng := fake.New()
		t.Cleanup(func() { _ = eng.Close() })
		db := newStore(t)
		svc, root := newServiceWith(t, eng, db, service.Options{
			MaxActiveDownloads: 1, PollInterval: pollInterval, SeedRatioLimit: 2,
			Logger: slog.New(slog.NewTextHandler(&logs, nil)),
		})
		hash := addSeeding(t, svc, eng, root, "ratio.bin")
		// A download uploads too; the limits are for seeding only.
		other := add(t, svc, "downloading")
		if err := eng.Update(other, func(st *engine.Status) {
			st.Size, st.State, st.BytesUploaded = seedSize, engine.StateDownloading, 10*seedSize
		}); err != nil {
			t.Fatal(err)
		}

		setUploaded(t, eng, hash, 2*seedSize-1)
		nextSeedCheck()
		wantSeeding(t, svc, hash, 2*seedSize-1)
		if got := saved(t, db, hash).UploadedBytes; got != 2*seedSize-1 {
			t.Errorf("saved UploadedBytes = %d, want %d", got, 2*seedSize-1)
		}

		setUploaded(t, eng, hash, 2*seedSize)
		nextPoll()
		// Counted at once, checked once a minute.
		wantSeeding(t, svc, hash, 2*seedSize)
		nextSeedCheck()
		wantSeedLimited(t, svc, db, hash)
		if got := state(t, svc, other); got != engine.StateDownloading {
			t.Errorf("state of the download = %s, want %s", got, engine.StateDownloading)
		}
		for _, want := range []string{`msg="seed limit reached, torrent paused"`, "limit=ratio", "ratio=2 ", "seed_ratio_limit=2"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("log does not contain %q:\n%s", want, logs.String())
			}
		}

		// It stays paused, and the download queue does not start it.
		nextSeedCheck()
		wantSeedLimited(t, svc, db, hash)
	})
}

// TestSeedTimeLimit runs on the clock of the bubble: the download completes
// a second after the start, and the checks run at every whole minute.
func TestSeedTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs syncBuffer
		eng := fake.New()
		t.Cleanup(func() { _ = eng.Close() })
		db := newStore(t)
		svc, root := newServiceWith(t, eng, db, service.Options{
			MaxActiveDownloads: 1, PollInterval: pollInterval, SeedTimeLimitMinutes: 2,
			Logger: slog.New(slog.NewTextHandler(&logs, nil)),
		})
		hash := addSeeding(t, svc, eng, root, "time.bin")
		completed := get(t, svc, hash).CompletedAt

		nextSeedCheck() // seeded for 59 seconds
		wantSeeding(t, svc, hash, 0)
		nextSeedCheck() // 1 minute 59 seconds
		wantSeeding(t, svc, hash, 0)
		nextSeedCheck() // 2 minutes 59 seconds
		wantSeedLimited(t, svc, db, hash)
		if seeded := time.Since(completed); seeded < 2*time.Minute || seeded > 3*time.Minute {
			t.Errorf("paused after seeding %v, want 2 to 3 minutes", seeded)
		}
		for _, want := range []string{"limit=time", "seed_minutes=2", "seed_time_limit_minutes=2"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("log does not contain %q:\n%s", want, logs.String())
			}
		}
	})
}

// TestSeedLimitResumeExempts checks that a torrent a seed limit paused
// stays paused after a restart, and that once resumed by hand it seeds
// without the limits, after a restart too.
func TestSeedLimitResumeExempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon(t)
		d.opts = service.Options{SeedRatioLimit: 1}
		svc, eng := d.start(1)
		hash := addSeeding(t, svc, eng, d.root, "exempt.bin")
		setUploaded(t, eng, hash, seedSize)
		nextSeedCheck()
		wantSeedLimited(t, svc, d.db, hash)

		svc, _ = d.start(1)
		wantSeedLimited(t, svc, d.db, hash)
		if got := get(t, svc, hash).UploadedBytes; got != seedSize {
			t.Errorf("UploadedBytes after the restart = %d, want %d", got, seedSize)
		}
		nextSeedCheck()
		wantSeedLimited(t, svc, d.db, hash)

		if err := svc.Resume(t.Context(), hash); err != nil {
			t.Fatalf("Resume() error = %v", err)
		}
		wantSeeding(t, svc, hash, seedSize)
		if row := saved(t, d.db, hash); row.PauseReason != "" || !row.SeedLimitExempt || row.Paused {
			t.Errorf("saved torrent after Resume: PauseReason %q, SeedLimitExempt %v, Paused %v; want empty, true, false",
				row.PauseReason, row.SeedLimitExempt, row.Paused)
		}
		nextSeedCheck()
		wantSeeding(t, svc, hash, seedSize)

		svc, eng = d.start(1)
		setUploaded(t, eng, hash, 5*seedSize)
		nextSeedCheck()
		wantSeeding(t, svc, hash, 6*seedSize)
	})
}

// keepingEngine is the fake engine with the upload counters of qBittorrent:
// they stay when the engine starts again. kept is shared by the engines of
// the restarts.
type keepingEngine struct {
	*fake.Engine
	kept map[engine.InfoHash]int64
}

// Add adds the torrent with the counter it had.
func (k *keepingEngine) Add(ctx context.Context, req engine.AddRequest) (engine.Status, error) {
	st, err := k.Engine.Add(ctx, req)
	if err != nil {
		return st, err
	}
	if err := k.Update(st.InfoHash, func(s *engine.Status) { s.BytesUploaded = k.kept[st.InfoHash] }); err != nil {
		return st, err
	}
	return k.Get(ctx, st.InfoHash)
}

// TestUploadedSurvivesRestart counts the uploaded bytes across restarts,
// with an engine that starts its counter from zero, as anacrolix does, and
// with one that keeps it, as qBittorrent does: none is lost or counted
// twice. The last count before a stop is saved by Close.
func TestUploadedSurvivesRestart(t *testing.T) {
	for _, keeps := range []bool{false, true} {
		name := "engine starts from zero"
		if keeps {
			name = "engine keeps its counter"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := newDaemon(t)
				kept := map[engine.InfoHash]int64{}
				if keeps {
					d.wrap = func(e *fake.Engine) engine.Engine { return &keepingEngine{Engine: e, kept: kept} }
				}
				svc, eng := d.start(1)
				hash := addSeeding(t, svc, eng, d.root, "count.bin")
				upload := func(eng *fake.Engine, n int64) {
					setUploaded(t, eng, hash, n)
					kept[hash] = n
				}

				upload(eng, 300)
				nextSeedCheck()
				if got := saved(t, d.db, hash).UploadedBytes; got != 300 {
					t.Errorf("saved UploadedBytes = %d, want 300", got)
				}
				upload(eng, 350)
				nextPoll()
				d.stop()
				if got := saved(t, d.db, hash).UploadedBytes; got != 350 {
					t.Errorf("UploadedBytes saved by Close = %d, want 350", got)
				}

				svc, eng = d.start(1)
				wantSeeding(t, svc, hash, 350)
				base := int64(0)
				if keeps {
					base = 350
				}
				upload(eng, base+50)
				nextPoll()
				wantSeeding(t, svc, hash, 400)
				nextSeedCheck()
				if got := saved(t, d.db, hash).UploadedBytes; got != 400 {
					t.Errorf("saved UploadedBytes = %d, want 400", got)
				}
			})
		})
	}
}

// TestUserPauseOverridesSeedLimit pauses by hand a torrent that a seed limit
// paused: the user's pause is reported, and Resume ends both.
func TestUserPauseOverridesSeedLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := fake.New()
		t.Cleanup(func() { _ = eng.Close() })
		db := newStore(t)
		svc, root := newServiceWith(t, eng, db, service.Options{MaxActiveDownloads: 1, PollInterval: pollInterval, SeedRatioLimit: 1})
		hash := addSeeding(t, svc, eng, root, "both.bin")
		setUploaded(t, eng, hash, seedSize)
		nextSeedCheck()
		wantSeedLimited(t, svc, db, hash)

		if err := svc.Pause(t.Context(), hash); err != nil {
			t.Fatalf("Pause() error = %v", err)
		}
		if got := get(t, svc, hash); got.State != engine.StatePaused || got.PauseReason != service.PauseUser || !got.Paused {
			t.Errorf("torrent = %s, pause reason %q, paused %v; want %s, %q, true",
				got.State, got.PauseReason, got.Paused, engine.StatePaused, service.PauseUser)
		}
		if err := svc.Resume(t.Context(), hash); err != nil {
			t.Fatalf("Resume() error = %v", err)
		}
		wantSeeding(t, svc, hash, seedSize)
		if row := saved(t, db, hash); row.Paused || row.PauseReason != "" || !row.SeedLimitExempt {
			t.Errorf("saved torrent: Paused %v, PauseReason %q, SeedLimitExempt %v; want false, empty, true",
				row.Paused, row.PauseReason, row.SeedLimitExempt)
		}
	})
}

// TestSeedLimitChangedAtOnce checks that a lowered limit pauses at once,
// and that a raised one restarts nothing.
func TestSeedLimitChangedAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := fake.New()
		t.Cleanup(func() { _ = eng.Close() })
		db := newStore(t)
		svc, root := newServiceWith(t, eng, db, service.Options{MaxActiveDownloads: 1, PollInterval: pollInterval})
		hash := addSeeding(t, svc, eng, root, "change.bin")
		setUploaded(t, eng, hash, seedSize/2)
		nextPoll()

		ratio := 0.5
		got, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{SeedRatioLimit: &ratio})
		if err != nil || got.SeedRatioLimit != ratio {
			t.Fatalf("UpdateSettings(SeedRatioLimit %v) = %+v, %v", ratio, got, err)
		}
		wantSeedLimited(t, svc, db, hash)

		off, minutes := 0.0, 0
		if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{SeedRatioLimit: &off, SeedTimeLimitMinutes: &minutes}); err != nil {
			t.Fatalf("UpdateSettings() error = %v", err)
		}
		nextSeedCheck()
		wantSeedLimited(t, svc, db, hash)
	})
}

// TestSeedLimitPauseFails checks that the reason is cleared again when the
// engine cannot pause the torrent, and that the next check tries again.
func TestSeedLimitPauseFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs syncBuffer
		eng := fake.New()
		t.Cleanup(func() { _ = eng.Close() })
		db := newStore(t)
		failing := &failingEngine{Engine: eng, failPause: true}
		svc, root := newServiceWith(t, failing, db, service.Options{
			MaxActiveDownloads: 1, PollInterval: pollInterval, SeedRatioLimit: 1,
			Logger: slog.New(slog.NewTextHandler(&logs, nil)),
		})
		hash := addSeeding(t, svc, eng, root, "fail.bin")
		setUploaded(t, eng, hash, seedSize)
		nextSeedCheck()
		wantSeeding(t, svc, hash, seedSize)
		if row := saved(t, db, hash); row.PauseReason != "" {
			t.Errorf("saved PauseReason after the failed pause = %q, want empty", row.PauseReason)
		}
		if !strings.Contains(logs.String(), `msg="pause for a seed limit"`) {
			t.Errorf("log does not tell of the failure:\n%s", logs.String())
		}
		nextSeedCheck()
		if n := strings.Count(logs.String(), `msg="pause for a seed limit"`); n != 2 {
			t.Errorf("failures logged = %d, want 2: the next check tries again", n)
		}
	})
}

// TestSeedLimitResumeFails checks that the reason of the pause is put back
// when the engine cannot resume the torrent: it stays paused by the seed
// limit, not exempt.
func TestSeedLimitResumeFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := fake.New()
		t.Cleanup(func() { _ = eng.Close() })
		db := newStore(t)
		svc, root := newServiceWith(t, &failingEngine{Engine: eng, failResume: true}, db,
			service.Options{MaxActiveDownloads: 1, PollInterval: pollInterval, SeedRatioLimit: 1})
		hash := addSeeding(t, svc, eng, root, "resume.bin")
		setUploaded(t, eng, hash, seedSize)
		nextSeedCheck()
		if err := svc.Resume(t.Context(), hash); !errors.Is(err, errInjected) {
			t.Fatalf("Resume() error = %v, want the engine's error", err)
		}
		wantSeedLimited(t, svc, db, hash)
	})
}

// TestRedownloadKeepsSeedLimitPause checks that a torrent a seed limit
// paused stays paused while its data is checked again.
func TestRedownloadKeepsSeedLimitPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := fake.New()
		t.Cleanup(func() { _ = eng.Close() })
		db := newStore(t)
		svc, root := newServiceWith(t, eng, db, service.Options{MaxActiveDownloads: 1, PollInterval: pollInterval, SeedRatioLimit: 1})
		hash := addSeeding(t, svc, eng, root, "verify.bin")
		setUploaded(t, eng, hash, seedSize)
		nextSeedCheck()
		if err := svc.Redownload(t.Context(), hash); err != nil {
			t.Fatalf("Redownload() error = %v", err)
		}
		nextPoll()
		if got := get(t, svc, hash); got.State != engine.StatePaused || got.PauseReason != service.PauseSeedLimit {
			t.Errorf("torrent after Redownload = %s, pause reason %q; want %s, %q",
				got.State, got.PauseReason, engine.StatePaused, service.PauseSeedLimit)
		}
		// A new download takes the slot: the paused one does not hold it.
		other := add(t, svc, "other")
		if got := state(t, svc, other); got != engine.StateMetadata {
			t.Errorf("state of a new download = %s, want %s", got, engine.StateMetadata)
		}
	})
}

func TestSeedLimitSettings(t *testing.T) {
	db := newStore(t)
	svc, _ := newServiceWith(t, fake.New(), db, service.Options{
		MaxActiveDownloads: 1, PollInterval: noPoll, SeedRatioLimit: 2, SeedTimeLimitMinutes: 60,
	})
	wantSettings(t, svc, service.Settings{MaxActiveDownloads: 1, AltSpeed: altOff(), SeedRatioLimit: 2, SeedTimeLimitMinutes: 60, WatchFolder: watchOff()})

	ratio, minutes := 1.5, 1440
	if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{SeedRatioLimit: &ratio, SeedTimeLimitMinutes: &minutes}); err != nil {
		t.Fatalf("UpdateSettings() error = %v", err)
	}
	for key, want := range map[string]string{"SeedRatioLimit": "1.5", "SeedTimeLimitMinutes": "1440"} {
		if got, err := db.GetSetting(t.Context(), key); err != nil || got != want {
			t.Errorf("saved %s = %q, %v; want %q", key, got, err, want)
		}
	}
	again, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
	wantSettings(t, again, service.Settings{MaxActiveDownloads: 1, AltSpeed: altOff(), SeedRatioLimit: 1.5, SeedTimeLimitMinutes: 1440, WatchFolder: watchOff()})
}

func TestUpdateSeedLimitsInvalid(t *testing.T) {
	ratio := func(r float64) service.SettingsPatch { return service.SettingsPatch{SeedRatioLimit: &r} }
	minutes := func(n int) service.SettingsPatch { return service.SettingsPatch{SeedTimeLimitMinutes: &n} }
	for _, tt := range []struct {
		name  string
		patch service.SettingsPatch
		field string
	}{
		{"ratio below the lowest", ratio(0.05), "SeedRatioLimit"},
		{"ratio negative", ratio(-1), "SeedRatioLimit"},
		{"ratio infinite", ratio(math.Inf(1)), "SeedRatioLimit"},
		{"ratio not a number", ratio(math.NaN()), "SeedRatioLimit"},
		{"minutes negative", minutes(-1), "SeedTimeLimitMinutes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := newStore(t)
			svc, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
			_, err := svc.UpdateSettings(t.Context(), tt.patch)
			var serr *service.SettingError
			if !errors.As(err, &serr) || serr.Field != tt.field || !errors.Is(err, engine.ErrInvalidInput) {
				t.Fatalf("UpdateSettings() error = %v, want a SettingError of %s", err, tt.field)
			}
			wantSettings(t, svc, service.Settings{MaxActiveDownloads: 1, AltSpeed: altOff(), WatchFolder: watchOff()})
			if _, err := db.GetSetting(t.Context(), tt.field); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("saved %s after an invalid patch: error = %v, want ErrNotFound", tt.field, err)
			}
		})
	}
}

func TestInvalidSavedSeedLimitsIgnored(t *testing.T) {
	for key, values := range map[string][]string{
		"SeedRatioLimit":       {"two", "0.05", "-1", "+Inf", "NaN"},
		"SeedTimeLimitMinutes": {"1.5", "-1", "day"},
	} {
		for _, value := range values {
			t.Run(key+" "+value, func(t *testing.T) {
				db := newStore(t)
				if err := db.SetSetting(t.Context(), key, value); err != nil {
					t.Fatal(err)
				}
				svc, _ := newServiceWith(t, fake.New(), db, service.Options{
					MaxActiveDownloads: 1, PollInterval: noPoll, SeedRatioLimit: 3, SeedTimeLimitMinutes: 30,
				})
				wantSettings(t, svc, service.Settings{MaxActiveDownloads: 1, AltSpeed: altOff(), SeedRatioLimit: 3, SeedTimeLimitMinutes: 30, WatchFolder: watchOff()})
			})
		}
	}
}

func TestNewInvalidSeedLimits(t *testing.T) {
	for _, opts := range []service.Options{
		{MaxActiveDownloads: 1, SeedRatioLimit: 0.01},
		{MaxActiveDownloads: 1, SeedTimeLimitMinutes: -5},
	} {
		opts.DownloadDir = t.TempDir()
		if _, err := service.New(t.Context(), fake.New(), newStore(t), opts); !errors.Is(err, engine.ErrInvalidInput) {
			t.Errorf("New(%+v) error = %v, want ErrInvalidInput", opts, err)
		}
	}
}
