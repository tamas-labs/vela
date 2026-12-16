package service_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
)

func TestMain(m *testing.M) {
	// Close must stop the poll loop.
	goleak.VerifyTestMain(m)
}

// Poll intervals: pollInterval for the tests that wait for the poll loop,
// noPoll for the tests that check the service acts at once. The first run in
// a synctest bubble, where the clock is virtual: a round costs no real time,
// and nextPoll knows when it is done.
const (
	pollInterval = time.Second
	noPoll       = time.Hour
)

// nextPoll lets the poll loop run its next round and returns once the round
// is done: each goroutine of the bubble is blocked again. Call it inside
// synctest.Test, on a service polling every pollInterval.
func nextPoll() {
	time.Sleep(pollInterval)
	synctest.Wait()
}

// queueService returns a service with the given limit and poll interval.
func queueService(t *testing.T, limit int, poll time.Duration) (*service.Service, *fake.Engine) {
	t.Helper()
	svc, eng, _ := newServiceOpts(t, service.Options{MaxActiveDownloads: limit, PollInterval: poll})
	return svc, eng
}

// add adds a magnet link derived from seed to the root and returns its hash.
func add(t testing.TB, svc *service.Service, seed string) engine.InfoHash {
	t.Helper()
	tr, err := svc.Add(t.Context(), magnet(seed), "")
	if err != nil {
		t.Fatalf("Add(%s) error = %v", seed, err)
	}
	return tr.InfoHash
}

// state returns the state the service reports.
func state(t *testing.T, svc *service.Service, hash engine.InfoHash) engine.State {
	t.Helper()
	tr, err := svc.Get(t.Context(), hash)
	if err != nil {
		t.Fatalf("Get(%s) error = %v", hash, err)
	}
	return tr.State
}

// wantStates checks the states the service reports, in order.
func wantStates(t *testing.T, svc *service.Service, want map[engine.InfoHash]engine.State) {
	t.Helper()
	for hash, w := range want {
		if got := state(t, svc, hash); got != w {
			t.Errorf("state of %s = %s, want %s", hash, got, w)
		}
	}
}

// finish makes a running torrent complete in the fake engine: it seeds.
func finish(t testing.TB, eng *fake.Engine, hash engine.InfoHash) {
	t.Helper()
	err := eng.Update(hash, func(st *engine.Status) {
		st.Size, st.BytesCompleted, st.Progress = 100, 100, 1
		st.State = engine.StateSeeding
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestQueueLimitOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, eng := queueService(t, 1, pollInterval)
		a := add(t, svc, "a")
		b := add(t, svc, "b")

		wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata, b: engine.StateQueued})
		if st, err := eng.Get(t.Context(), b); err != nil || st.State != engine.StatePaused {
			t.Errorf("queued torrent in the engine: state %s, error %v; want paused", st.State, err)
		}
		nextPoll()
		if got := state(t, svc, b); got != engine.StateQueued {
			t.Fatalf("second torrent is %s before the first finished, want queued", got)
		}

		finish(t, eng, a)
		nextPoll()
		wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateSeeding, b: engine.StateMetadata})
	})
}

func TestSeedingDoesNotCount(t *testing.T) {
	svc, eng := queueService(t, 1, noPoll)
	var seeding []engine.InfoHash
	for i := range 3 {
		h := add(t, svc, fmt.Sprint("seed ", i))
		if got := state(t, svc, h); got != engine.StateMetadata {
			t.Fatalf("torrent %d with %d seeding is %s, want metadata", i, len(seeding), got)
		}
		finish(t, eng, h)
		seeding = append(seeding, h)
	}
	if h := add(t, svc, "next"); state(t, svc, h) != engine.StateMetadata {
		t.Errorf("a new torrent next to %d seeding ones is %s, want metadata", len(seeding), state(t, svc, h))
	}
}

func TestRaiseLimitStartsAtOnce(t *testing.T) {
	svc, _ := queueService(t, 1, noPoll)
	a, b, c := add(t, svc, "a"), add(t, svc, "b"), add(t, svc, "c")
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata, b: engine.StateQueued, c: engine.StateQueued})

	if err := svc.SetMaxActiveDownloads(t.Context(), 2); err != nil {
		t.Fatalf("SetMaxActiveDownloads(2) error = %v", err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{b: engine.StateMetadata, c: engine.StateQueued})

	if err := svc.SetMaxActiveDownloads(t.Context(), 3); err != nil {
		t.Fatalf("SetMaxActiveDownloads(3) error = %v", err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{c: engine.StateMetadata})
}

func TestLowerLimitKeepsRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, eng := queueService(t, 3, pollInterval)
		a, b, c := add(t, svc, "a"), add(t, svc, "b"), add(t, svc, "c")

		if err := svc.SetMaxActiveDownloads(t.Context(), 1); err != nil {
			t.Fatalf("SetMaxActiveDownloads(1) error = %v", err)
		}
		wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata, b: engine.StateMetadata, c: engine.StateMetadata})
		d := add(t, svc, "d")
		wantStates(t, svc, map[engine.InfoHash]engine.State{d: engine.StateQueued})

		// Two of three finish: one is still active, the limit is 1.
		finish(t, eng, a)
		finish(t, eng, b)
		nextPoll()
		if got := state(t, svc, d); got != engine.StateQueued {
			t.Fatalf("queued torrent is %s with 1 active and a limit of 1, want queued", got)
		}
		finish(t, eng, c)
		nextPoll()
		wantStates(t, svc, map[engine.InfoHash]engine.State{d: engine.StateMetadata})
	})
}

func TestQueueFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, eng := queueService(t, 1, pollInterval)
		a, b, c, d := add(t, svc, "a"), add(t, svc, "b"), add(t, svc, "c"), add(t, svc, "d")

		finish(t, eng, a)
		nextPoll()
		wantStates(t, svc, map[engine.InfoHash]engine.State{b: engine.StateMetadata, c: engine.StateQueued, d: engine.StateQueued})

		finish(t, eng, b)
		nextPoll()
		wantStates(t, svc, map[engine.InfoHash]engine.State{c: engine.StateMetadata, d: engine.StateQueued})
	})
}

func TestPauseFreesSlot(t *testing.T) {
	svc, _ := queueService(t, 1, noPoll)
	a, b := add(t, svc, "a"), add(t, svc, "b")

	if err := svc.Pause(t.Context(), a); err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StatePaused, b: engine.StateMetadata})
}

func TestQueueSkipsPaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, eng := queueService(t, 1, pollInterval)
		a, b, c := add(t, svc, "a"), add(t, svc, "b"), add(t, svc, "c")

		// Pausing a queued torrent takes it out of the queue.
		if err := svc.Pause(t.Context(), b); err != nil {
			t.Fatalf("Pause() of a queued torrent error = %v", err)
		}
		wantStates(t, svc, map[engine.InfoHash]engine.State{b: engine.StatePaused})

		finish(t, eng, a)
		nextPoll()
		wantStates(t, svc, map[engine.InfoHash]engine.State{c: engine.StateMetadata})
		finish(t, eng, c)
		nextPoll()
		if got := state(t, svc, b); got != engine.StatePaused {
			t.Fatalf("torrent paused by the user is %s after slots freed, want paused", got)
		}

		// Resumed while a slot is taken, it queues again.
		d := add(t, svc, "d")
		if err := svc.Resume(t.Context(), b); err != nil {
			t.Fatalf("Resume() error = %v", err)
		}
		wantStates(t, svc, map[engine.InfoHash]engine.State{b: engine.StateQueued, d: engine.StateMetadata})
		finish(t, eng, d)
		nextPoll()
		wantStates(t, svc, map[engine.InfoHash]engine.State{b: engine.StateMetadata})
	})
}

func TestResumeWithFreeSlot(t *testing.T) {
	svc, _ := queueService(t, 2, noPoll)
	a := add(t, svc, "a")
	if err := svc.Pause(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if err := svc.Resume(t.Context(), a); err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata})
}

func TestResumeCompleteBypassesLimit(t *testing.T) {
	svc, eng := queueService(t, 1, noPoll)
	a := add(t, svc, "a")
	finish(t, eng, a)
	if err := svc.Pause(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	b := add(t, svc, "b") // takes the only slot

	if err := svc.Resume(t.Context(), a); err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateSeeding, b: engine.StateMetadata})
}

func TestPauseResumeIdempotent(t *testing.T) {
	svc, _ := queueService(t, 1, noPoll)
	a, b := add(t, svc, "a"), add(t, svc, "b")
	ctx := t.Context()

	// Resuming a running or a queued torrent changes nothing.
	for _, h := range []engine.InfoHash{a, b} {
		if err := svc.Resume(ctx, h); err != nil {
			t.Fatalf("Resume() error = %v", err)
		}
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata, b: engine.StateQueued})

	for range 2 {
		if err := svc.Pause(ctx, a); err != nil {
			t.Fatalf("Pause() error = %v", err)
		}
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StatePaused, b: engine.StateMetadata})
}

func TestRemoveFreesSlot(t *testing.T) {
	svc, _ := queueService(t, 1, noPoll)
	a, b, c := add(t, svc, "a"), add(t, svc, "b"), add(t, svc, "c")
	ctx := t.Context()

	// Removing a queued torrent takes it out of the queue.
	if err := svc.Remove(ctx, b, false); err != nil {
		t.Fatalf("Remove() of a queued torrent error = %v", err)
	}
	if _, err := svc.Get(ctx, b); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Get() of a removed torrent error = %v, want ErrNotFound", err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{c: engine.StateQueued})

	if err := svc.Remove(ctx, a, true); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{c: engine.StateMetadata})
}

func TestErrorFreesSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, eng := queueService(t, 1, pollInterval)
		a, b := add(t, svc, "a"), add(t, svc, "b")

		err := eng.Update(a, func(st *engine.Status) {
			st.State, st.Error = engine.StateError, "no space left on device"
		})
		if err != nil {
			t.Fatal(err)
		}
		nextPoll()
		wantStates(t, svc, map[engine.InfoHash]engine.State{b: engine.StateMetadata})

		// Resumed while the slot is taken, the failed torrent waits its turn,
		// paused in the engine, which keeps its error until it starts.
		if err := svc.Resume(t.Context(), a); err != nil {
			t.Fatalf("Resume() error = %v", err)
		}
		wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateQueued})
		if st, err := eng.Get(t.Context(), a); err != nil || st.State != engine.StateError {
			t.Errorf("queued failed torrent in the engine: state %s, error %v; want %s until its turn", st.State, err, engine.StateError)
		}
		finish(t, eng, b)
		nextPoll()
		wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata})
		if st, err := eng.Get(t.Context(), a); err != nil || st.Error != "" {
			t.Errorf("failed torrent started from the queue: error %q, %v; want it cleared", st.Error, err)
		}
	})
}

// TestResumeErrorWithFreeSlot resumes a torrent stopped by an error while a
// slot is free: it starts at once, without its error.
func TestResumeErrorWithFreeSlot(t *testing.T) {
	svc, eng := queueService(t, 2, noPoll)
	a, b := add(t, svc, "a"), add(t, svc, "b")
	err := eng.Update(a, func(st *engine.Status) {
		st.State, st.Error = engine.StateError, "no space left on device"
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := svc.Resume(t.Context(), a); err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata, b: engine.StateMetadata})
	if st, err := eng.Get(t.Context(), a); err != nil || st.State != engine.StateMetadata || st.Error != "" {
		t.Errorf("resumed failed torrent in the engine: state %s, error %q, %v; want %s without an error", st.State, st.Error, err, engine.StateMetadata)
	}
}

func TestUnknownTorrent(t *testing.T) {
	svc, _ := queueService(t, 1, noPoll)
	ctx := t.Context()
	h := add(t, svc, "known")
	missing := engine.InfoHash{1}
	if missing == h {
		t.Fatal("test hashes collide")
	}
	for name, call := range map[string]func() error{
		"Pause":      func() error { return svc.Pause(ctx, missing) },
		"Resume":     func() error { return svc.Resume(ctx, missing) },
		"Redownload": func() error { return svc.Redownload(ctx, missing) },
		"Remove":     func() error { return svc.Remove(ctx, missing, true) },
	} {
		if err := call(); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("%s() of an unknown torrent error = %v, want ErrNotFound", name, err)
		}
	}
}

func TestInvalidLimit(t *testing.T) {
	svc, _ := queueService(t, 1, noPoll)
	for _, n := range []int{0, -1} {
		if err := svc.SetMaxActiveDownloads(t.Context(), n); !errors.Is(err, engine.ErrInvalidInput) {
			t.Errorf("SetMaxActiveDownloads(%d) error = %v, want ErrInvalidInput", n, err)
		}
	}
	if _, err := service.New(t.Context(), fake.New(), newStore(t), service.Options{DownloadDir: t.TempDir()}); err == nil {
		t.Error("New() with MaxActiveDownloads 0 error = nil, want an error")
	}
}

func TestConcurrentAdds(t *testing.T) {
	const limit, n = 2, 20
	svc, _ := queueService(t, limit, noPoll)

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			if _, err := svc.Add(t.Context(), magnet(fmt.Sprint("concurrent ", i)), ""); err != nil {
				t.Errorf("Add() error = %v", err)
			}
		})
	}
	wg.Wait()

	list, err := svc.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	counts := map[engine.State]int{}
	for _, tr := range list {
		counts[tr.State]++
	}
	if counts[engine.StateMetadata] != limit || counts[engine.StateQueued] != n-limit {
		t.Errorf("states after %d concurrent adds = %v, want %d metadata and %d queued", n, counts, limit, n-limit)
	}
}
