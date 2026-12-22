package service_test

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// gib is a GiB, the band of the free space guard.
const gib int64 = 1 << 30

// minFree is the threshold of the free space guard in its tests.
const minFree = 5 * gib

// Lines of the log of the free space guard.
const (
	logLowSpace     = `msg="free space is low, the downloads are paused"`
	logEnoughSpace  = `msg="free space is enough again, the downloads go on"`
	logSpaceErr     = `msg="cannot read the free space, the free space guard stays as it is"`
	logUnsupported  = `msg="the free space guard does not work on this system"`
	logEndLowFailed = `msg="end the pause for low disk space"`
)

// diskSpace is the free space that the services of a test read, in place
// of statfs.
type diskSpace struct {
	mu   sync.Mutex
	free int64
	err  error
}

// set makes the free space free bytes.
func (d *diskSpace) set(free int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.free, d.err = free, nil
}

// fail makes reading the free space fail with err.
func (d *diskSpace) fail(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err = err
}

func (d *diskSpace) read(string) (service.Space, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return service.Space{}, d.err
	}
	return service.Space{Free: d.free, Total: 100 * gib}, nil
}

// guardDaemon returns a daemon whose services keep minFree bytes free,
// reading the free space from the returned diskSpace, which starts at free
// bytes, and log into the returned buffer.
func guardDaemon(t *testing.T, free int64) (*daemon, *diskSpace, *syncBuffer) {
	t.Helper()
	d := newDaemon(t)
	space := &diskSpace{free: free}
	var log syncBuffer
	d.opts.MinFreeSpaceBytes = minFree
	d.opts.Logger = slog.New(slog.NewTextHandler(&log, nil))
	service.SetFreeSpace(&d.opts, space.read)
	return d, space, &log
}

// nextSpaceCheck lets 30 seconds pass: the free space guard checks the free
// space once, and the poll loop runs. Call it inside synctest.Test.
func nextSpaceCheck() {
	time.Sleep(30 * time.Second)
	synctest.Wait()
}

// wantLowSpace checks whether the service reports the free space guard on.
func wantLowSpace(t *testing.T, svc *service.Service, want bool) {
	t.Helper()
	if got, err := svc.LowDiskSpaceActive(t.Context()); err != nil || got != want {
		t.Errorf("LowDiskSpaceActive() = %v, %v; want %v", got, err, want)
	}
}

// wantTorrent checks the state and the reason of the pause that the service
// reports, and the reason the store has.
func wantTorrent(t *testing.T, svc *service.Service, db store.Store, hash engine.InfoHash, state engine.State, reason service.PauseReason) {
	t.Helper()
	got := get(t, svc, hash)
	if got.State != state || got.PauseReason != reason {
		t.Errorf("torrent %s = %s, pause reason %q; want %s, %q", hash, got.State, got.PauseReason, state, reason)
	}
	wantSaved := ""
	if reason == service.PauseLowDiskSpace {
		wantSaved = string(reason)
	}
	if row := saved(t, db, hash); row.PauseReason != wantSaved {
		t.Errorf("saved PauseReason of %s = %q, want %q", hash, row.PauseReason, wantSaved)
	}
}

// wantLowSpacePaused checks that the guard paused the torrent, and that the
// store has the reason.
func wantLowSpacePaused(t *testing.T, svc *service.Service, db store.Store, hash engine.InfoHash) {
	t.Helper()
	wantTorrent(t, svc, db, hash, engine.StatePaused, service.PauseLowDiskSpace)
	if get(t, svc, hash).Paused {
		t.Errorf("torrent %s paused by the user, want by the guard only", hash)
	}
}

// wantLogCount checks how many times line is in the log.
func wantLogCount(t *testing.T, log *syncBuffer, line string, want int) {
	t.Helper()
	if n := strings.Count(log.String(), line); n != want {
		t.Errorf("log has %s %d times, want %d; log:\n%s", line, n, want, log)
	}
}

func mustPause(t *testing.T, svc *service.Service, hash engine.InfoHash) {
	t.Helper()
	if err := svc.Pause(t.Context(), hash); err != nil {
		t.Fatalf("Pause(%s) error = %v", hash, err)
	}
}

func mustResume(t *testing.T, svc *service.Service, hash engine.InfoHash) {
	t.Helper()
	if err := svc.Resume(t.Context(), hash); err != nil {
		t.Fatalf("Resume(%s) error = %v", hash, err)
	}
}

// TestLowSpacePausesAndResumes lowers the free space below the threshold:
// the downloads pause, the queue starts none, and a torrent added waits in
// it. Over the band, the downloads go on through the queue.
func TestLowSpacePausesAndResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, log := guardDaemon(t, 10*gib)
		svc, _ := d.start(2)
		a, b, c := add(t, svc, "a"), add(t, svc, "b"), add(t, svc, "c")
		nextSpaceCheck()
		wantLowSpace(t, svc, false)

		space.set(minFree - 1)
		nextSpaceCheck()
		wantLowSpace(t, svc, true)
		wantLowSpacePaused(t, svc, d.db, a)
		wantLowSpacePaused(t, svc, d.db, b)
		wantTorrent(t, svc, d.db, c, engine.StateQueued, "")
		e := add(t, svc, "e")
		nextPoll()
		wantTorrent(t, svc, d.db, c, engine.StateQueued, "")
		wantTorrent(t, svc, d.db, e, engine.StateQueued, "")
		wantLogCount(t, log, logLowSpace, 1)

		space.set(minFree + gib + 1)
		nextSpaceCheck()
		wantLowSpace(t, svc, false)
		// In their order, two at a time.
		wantTorrent(t, svc, d.db, a, engine.StateMetadata, "")
		wantTorrent(t, svc, d.db, b, engine.StateMetadata, "")
		wantTorrent(t, svc, d.db, c, engine.StateQueued, "")
		wantTorrent(t, svc, d.db, e, engine.StateQueued, "")
		wantLogCount(t, log, logEnoughSpace, 1)
	})
}

// TestLowSpaceBand moves the free space around the threshold: the guard
// turns on only below it, and off only more than the band over it.
func TestLowSpaceBand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, log := guardDaemon(t, minFree+gib/2)
		svc, _ := d.start(2)
		a := add(t, svc, "a")
		for _, free := range []int64{minFree + gib/2, minFree, minFree + gib, minFree + 1} {
			space.set(free)
			nextSpaceCheck()
			wantLowSpace(t, svc, false)
			wantTorrent(t, svc, d.db, a, engine.StateMetadata, "")
		}
		for _, free := range []int64{minFree - 1, minFree, minFree + gib/2, minFree - gib, minFree + gib, minFree - 1} {
			space.set(free)
			nextSpaceCheck()
			wantLowSpace(t, svc, true)
			wantLowSpacePaused(t, svc, d.db, a)
		}
		wantLogCount(t, log, logLowSpace, 1)
		wantLogCount(t, log, logEnoughSpace, 0)

		space.set(minFree + gib + 1)
		nextSpaceCheck()
		wantLowSpace(t, svc, false)
		wantTorrent(t, svc, d.db, a, engine.StateMetadata, "")
		wantLogCount(t, log, logEnoughSpace, 1)
	})
}

// TestLowSpaceKeepsUserPause checks that the guard leaves a torrent the user
// paused paused, and that one the user pauses while the guard holds it
// stays paused when the guard ends.
func TestLowSpaceKeepsUserPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, _ := guardDaemon(t, 10*gib)
		svc, _ := d.start(3)
		u, v, w := add(t, svc, "u"), add(t, svc, "v"), add(t, svc, "w")
		mustPause(t, svc, u)

		space.set(gib)
		nextSpaceCheck()
		wantTorrent(t, svc, d.db, u, engine.StatePaused, service.PauseUser)
		wantLowSpacePaused(t, svc, d.db, v)
		wantLowSpacePaused(t, svc, d.db, w)
		mustPause(t, svc, v)
		if got := get(t, svc, v); got.PauseReason != service.PauseUser || !got.Paused {
			t.Errorf("paused by the user under the guard: pause reason %q, paused %v; want %q, true", got.PauseReason, got.Paused, service.PauseUser)
		}

		space.set(10 * gib)
		nextSpaceCheck()
		wantLowSpace(t, svc, false)
		wantTorrent(t, svc, d.db, u, engine.StatePaused, service.PauseUser)
		wantTorrent(t, svc, d.db, v, engine.StatePaused, service.PauseUser)
		wantTorrent(t, svc, d.db, w, engine.StateMetadata, "")
		for _, h := range []engine.InfoHash{u, v} {
			if !saved(t, d.db, h).Paused {
				t.Errorf("saved Paused of %s = false, want true", h)
			}
		}
	})
}

// TestLowSpaceSeedingGoesOn checks that the guard leaves the seeding
// torrents seeding: they do not write.
func TestLowSpaceSeedingGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, _ := guardDaemon(t, 10*gib)
		svc, eng := d.start(2)
		s := addSeeding(t, svc, eng, d.root, "s.bin")
		a := add(t, svc, "a")
		setUploaded(t, eng, s, 300)

		space.set(gib)
		nextSpaceCheck()
		wantLowSpace(t, svc, true)
		wantLowSpacePaused(t, svc, d.db, a)
		wantSeeding(t, svc, s, 300)
		if st, err := eng.Get(t.Context(), s); err != nil || st.State != engine.StateSeeding {
			t.Errorf("seeding torrent in the engine: %s, %v; want %s", st.State, err, engine.StateSeeding)
		}
		setUploaded(t, eng, s, 500)
		nextSpaceCheck()
		wantSeeding(t, svc, s, 500)
	})
}

// TestLowSpaceAfterRestart restarts the daemon while the guard holds a
// download: it stays paused while the free space is low, and also within
// the band, as the guard was on. With enough space it starts at once, in its
// order.
func TestLowSpaceAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, log := guardDaemon(t, 10*gib)
		svc, _ := d.start(2)
		a, b, c := add(t, svc, "a"), add(t, svc, "b"), add(t, svc, "c")
		space.set(gib)
		nextSpaceCheck()
		wantLowSpacePaused(t, svc, d.db, a)
		wantLowSpacePaused(t, svc, d.db, b)

		for _, free := range []int64{gib, minFree + gib/2} {
			space.set(free)
			svc, _ = d.start(2)
			wantLowSpace(t, svc, true)
			nextSpaceCheck()
			wantLowSpace(t, svc, true)
			wantLowSpacePaused(t, svc, d.db, a)
			wantLowSpacePaused(t, svc, d.db, b)
			wantTorrent(t, svc, d.db, c, engine.StateQueued, "")
		}
		// Once: after a restart the guard goes on from where it was.
		wantLogCount(t, log, logLowSpace, 1)

		space.set(10 * gib)
		svc, _ = d.start(1)
		wantLowSpace(t, svc, false)
		wantTorrent(t, svc, d.db, a, engine.StateMetadata, "")
		wantTorrent(t, svc, d.db, b, engine.StateQueued, "")
		wantTorrent(t, svc, d.db, c, engine.StateQueued, "")
	})
}

// TestLowSpaceStartsOn starts the daemon with too little free space: the
// saved downloads wait in the queue, and start once the space is enough.
func TestLowSpaceStartsOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, _ := guardDaemon(t, 10*gib)
		svc, _ := d.start(2)
		a := add(t, svc, "a")

		space.set(gib)
		svc, _ = d.start(2)
		wantLowSpace(t, svc, true)
		wantTorrent(t, svc, d.db, a, engine.StateQueued, "")
		nextPoll()
		wantTorrent(t, svc, d.db, a, engine.StateQueued, "")

		space.set(10 * gib)
		nextSpaceCheck()
		wantTorrent(t, svc, d.db, a, engine.StateMetadata, "")
	})
}

// TestLowSpaceResumeQueues checks that what would download while the guard
// is on waits in the queue: a torrent resumed, also one the guard paused, one
// downloaded again and one with more files selected. A complete torrent
// resumed seeds.
func TestLowSpaceResumeQueues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, _ := guardDaemon(t, 10*gib)
		svc, eng := d.start(5)
		a, u := add(t, svc, "a"), add(t, svc, "u")
		mustPause(t, svc, u)
		s := addSeeding(t, svc, eng, d.root, "s.bin")
		p := addSeeding(t, svc, eng, d.root, "p.bin")
		mustPause(t, svc, p)
		album := addAlbum(t, svc, false)
		selectFiles(t, svc, album, 0)
		if err := eng.Update(album, func(st *engine.Status) { st.BytesCompleted, st.State = 100, engine.StateSeeding }); err != nil {
			t.Fatal(err)
		}

		space.set(gib)
		nextSpaceCheck()
		wantLowSpacePaused(t, svc, d.db, a)
		mustResume(t, svc, a)
		wantTorrent(t, svc, d.db, a, engine.StateQueued, "")
		mustResume(t, svc, u)
		wantTorrent(t, svc, d.db, u, engine.StateQueued, "")
		if get(t, svc, u).Paused || saved(t, d.db, u).Paused {
			t.Error("resumed torrent still paused by the user")
		}
		redownload(t, svc, s)
		wantTorrent(t, svc, d.db, s, engine.StateQueued, "")
		mustResume(t, svc, p)
		wantTorrent(t, svc, d.db, p, engine.StateSeeding, "")
		selectFiles(t, svc, album, 0, 1)
		wantTorrent(t, svc, d.db, album, engine.StateQueued, "")
		nextPoll()
		for _, h := range []engine.InfoHash{a, u, s, album} {
			wantTorrent(t, svc, d.db, h, engine.StateQueued, "")
		}

		space.set(10 * gib)
		nextSpaceCheck()
		for _, h := range []engine.InfoHash{a, u, s, album} {
			if got := state(t, svc, h); got == engine.StateQueued || got == engine.StatePaused {
				t.Errorf("state of %s after the guard = %s, want it started", h, got)
			}
		}
	})
}

// TestLowSpaceThresholdChange changes the threshold: a change checks the
// free space at once, and 0 ends the guard. The threshold is saved.
func TestLowSpaceThresholdChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, _ := guardDaemon(t, 7*gib)
		svc, _ := d.start(2)
		a := add(t, svc, "a")
		wantLowSpace(t, svc, false)

		setMinFree := func(n int64) {
			t.Helper()
			got, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{MinFreeSpaceBytes: &n})
			if err != nil || got.MinFreeSpaceBytes != n {
				t.Fatalf("UpdateSettings(MinFreeSpaceBytes %d) = %d, %v", n, got.MinFreeSpaceBytes, err)
			}
		}
		setMinFree(8 * gib)
		wantLowSpace(t, svc, true)
		wantLowSpacePaused(t, svc, d.db, a)
		b := add(t, svc, "b")
		mustResume(t, svc, a)
		wantTorrent(t, svc, d.db, a, engine.StateQueued, "")
		setMinFree(0)
		wantLowSpace(t, svc, false)
		// At once, with no torrent paused by the guard left.
		wantTorrent(t, svc, d.db, a, engine.StateMetadata, "")
		wantTorrent(t, svc, d.db, b, engine.StateMetadata, "")

		n := int64(-1)
		_, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{MinFreeSpaceBytes: &n})
		var serr *service.SettingError
		if !errors.As(err, &serr) || serr.Field != "MinFreeSpaceBytes" || !errors.Is(err, engine.ErrInvalidInput) {
			t.Errorf("UpdateSettings(MinFreeSpaceBytes -1) error = %v, want a SettingError of MinFreeSpaceBytes", err)
		}

		// Off after a restart too, though the configuration has a threshold.
		space.set(gib)
		svc, _ = d.start(2)
		if got, err := svc.Settings(t.Context()); err != nil || got.MinFreeSpaceBytes != 0 {
			t.Errorf("MinFreeSpaceBytes after a restart = %d, %v; want the saved 0", got.MinFreeSpaceBytes, err)
		}
		nextSpaceCheck()
		wantLowSpace(t, svc, false)
		wantTorrent(t, svc, d.db, a, engine.StateMetadata, "")
	})
}

// TestLowSpaceReadError makes reading the free space fail: the guard stays
// as it is, on or off, and the error is logged once.
func TestLowSpaceReadError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, log := guardDaemon(t, gib)
		svc, _ := d.start(2)
		a := add(t, svc, "a")
		wantTorrent(t, svc, d.db, a, engine.StateQueued, "")

		space.fail(errors.New("statfs: input/output error"))
		nextSpaceCheck()
		nextSpaceCheck()
		wantLowSpace(t, svc, true)
		wantTorrent(t, svc, d.db, a, engine.StateQueued, "")
		wantLogCount(t, log, logSpaceErr, 1)

		space.set(10 * gib)
		nextSpaceCheck()
		wantLowSpace(t, svc, false)
		space.fail(errors.New("statfs: input/output error"))
		nextSpaceCheck()
		wantLowSpace(t, svc, false)
		wantTorrent(t, svc, d.db, a, engine.StateMetadata, "")
		// Logged again after the free space was read in between.
		wantLogCount(t, log, logSpaceErr, 2)
	})
}

// TestLowSpaceUnsupported runs where the free space cannot be told: the
// guard is off, also for the downloads it paused before, and this is logged
// once.
func TestLowSpaceUnsupported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, log := guardDaemon(t, 10*gib)
		svc, _ := d.start(2)
		a := add(t, svc, "a")
		space.set(gib)
		nextSpaceCheck()
		wantLowSpacePaused(t, svc, d.db, a)

		space.fail(fmt.Errorf("the space of a volume on plan9: %w", errors.ErrUnsupported))
		svc, _ = d.start(2)
		wantLowSpace(t, svc, false)
		wantTorrent(t, svc, d.db, a, engine.StateMetadata, "")
		nextSpaceCheck()
		nextSpaceCheck()
		wantLogCount(t, log, logUnsupported, 1)
		if _, err := svc.Space(t.Context()); !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("Space() error = %v, want ErrUnsupported", err)
		}
	})
}

// TestLowSpaceStoreFails makes saving the reason of a pause fail: a download
// the guard cannot pause goes on, and one it cannot release stays paused;
// the next check tries again.
func TestLowSpaceStoreFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := newStore(t)
		var healed atomic.Bool
		healed.Store(true)
		space := &diskSpace{free: 10 * gib}
		var log syncBuffer
		opts := service.Options{
			MaxActiveDownloads: 2,
			PollInterval:       pollInterval,
			MinFreeSpaceBytes:  minFree,
			Logger:             slog.New(slog.NewTextHandler(&log, nil)),
		}
		service.SetFreeSpace(&opts, space.read)
		svc, _ := newServiceWith(t, fake.New(), failingStore{Store: db, fail: "SetPauseReason", healed: &healed}, opts)
		a := add(t, svc, "a")

		space.set(gib)
		nextSpaceCheck()
		wantLowSpacePaused(t, svc, db, a)
		healed.Store(false)
		space.set(10 * gib)
		nextSpaceCheck()
		wantLowSpace(t, svc, false)
		wantLowSpacePaused(t, svc, db, a)
		wantLogCount(t, &log, logEndLowFailed, 1)
		healed.Store(true)
		nextSpaceCheck()
		wantTorrent(t, svc, db, a, engine.StateMetadata, "")

		healed.Store(false)
		space.set(gib)
		nextSpaceCheck()
		wantLowSpace(t, svc, true)
		wantTorrent(t, svc, db, a, engine.StateMetadata, "")
		healed.Store(true)
		nextSpaceCheck()
		wantLowSpacePaused(t, svc, db, a)
	})
}

// TestLowSpaceEngineFails makes the engine fail to pause: the download goes
// on, and the saved reason is cleared again.
func TestLowSpaceEngineFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, _ := guardDaemon(t, 10*gib)
		d.wrap = func(e *fake.Engine) engine.Engine { return &failingEngine{Engine: e, failPause: true} }
		svc, _ := d.start(2)
		a := add(t, svc, "a")

		space.set(gib)
		nextSpaceCheck()
		wantLowSpace(t, svc, true)
		wantTorrent(t, svc, d.db, a, engine.StateMetadata, "")
	})
}

// TestLowSpaceKeepsSeedExemption checks that a torrent exempt from the seed
// limits stays exempt through the pauses of the guard: when it pauses it,
// when it ends, and when the user resumes it under the guard.
func TestLowSpaceKeepsSeedExemption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, space, _ := guardDaemon(t, 10*gib)
		d.opts.SeedRatioLimit = 1
		svc, eng := d.start(2)
		hash := addSeeding(t, svc, eng, d.root, "x.bin")
		setUploaded(t, eng, hash, seedSize)
		nextSeedCheck()
		wantSeedLimited(t, svc, d.db, hash)
		mustResume(t, svc, hash)
		// Its files were damaged: it downloads again.
		if err := eng.Update(hash, func(st *engine.Status) {
			st.BytesCompleted, st.State = seedSize/2, engine.StateDownloading
		}); err != nil {
			t.Fatal(err)
		}
		wantExempt := func(when string) {
			t.Helper()
			if !saved(t, d.db, hash).SeedLimitExempt {
				t.Errorf("%s: saved SeedLimitExempt = false, want true", when)
			}
		}

		space.set(gib)
		nextSpaceCheck()
		wantLowSpacePaused(t, svc, d.db, hash)
		wantExempt("paused by the guard")
		space.set(10 * gib)
		nextSpaceCheck()
		wantTorrent(t, svc, d.db, hash, engine.StateDownloading, "")
		wantExempt("after the guard")
		space.set(gib)
		nextSpaceCheck()
		mustResume(t, svc, hash)
		wantTorrent(t, svc, d.db, hash, engine.StateQueued, "")
		wantExempt("resumed under the guard")
	})
}

// TestLowSpaceRemovedNotCounted removes a torrent the guard paused, but its
// saved row cannot be deleted: after a restart within the band, the removal
// is finished, and the guard starts off, as no torrent is paused by it.
func TestLowSpaceRemovedNotCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := newStore(t)
		space := &diskSpace{free: 10 * gib}
		opts := service.Options{
			DownloadDir: t.TempDir(), MaxActiveDownloads: 2, PollInterval: pollInterval, MinFreeSpaceBytes: minFree,
		}
		service.SetFreeSpace(&opts, space.read)
		start := func(st store.Store) *service.Service {
			t.Helper()
			eng := fake.New()
			t.Cleanup(func() { _ = eng.Close() })
			svc, err := service.New(t.Context(), eng, st, opts)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			return svc
		}
		stop := func(svc *service.Service) {
			t.Helper()
			if err := svc.Close(t.Context()); err != nil {
				t.Errorf("Close() error = %v", err)
			}
		}

		svc := start(failingStore{Store: db, fail: "DeleteTorrent"})
		a := add(t, svc, "a")
		space.set(gib)
		nextSpaceCheck()
		wantLowSpacePaused(t, svc, db, a)
		if err := svc.Remove(t.Context(), a, false); err == nil {
			t.Fatal("Remove() error = nil, want the injected one")
		}
		stop(svc)
		if row := saved(t, db, a); !row.Removing || row.PauseReason != string(service.PauseLowDiskSpace) {
			t.Fatalf("saved row: Removing %v, PauseReason %q; want true, %q", row.Removing, row.PauseReason, service.PauseLowDiskSpace)
		}

		space.set(minFree + gib/2)
		svc = start(db)
		wantLowSpace(t, svc, false)
		stop(svc)
	})
}
