package service_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
)

// addTorrent adds a single-file .torrent named name to the root and returns
// its hash.
func addTorrent(t *testing.T, svc *service.Service, name string) engine.InfoHash {
	t.Helper()
	data, _ := enginetest.Torrent(name, 1000)
	tr, err := svc.Add(t.Context(), service.Source{Torrent: data}, "", false)
	if err != nil {
		t.Fatalf("Add(%s) error = %v", name, err)
	}
	return tr.InfoHash
}

// redownload calls Redownload and fails the test on an error.
func redownload(t *testing.T, svc *service.Service, hash engine.InfoHash) {
	t.Helper()
	if err := svc.Redownload(t.Context(), hash); err != nil {
		t.Fatalf("Redownload(%s) error = %v", hash, err)
	}
}

// TestRedownload follows a completed torrent whose file was deleted: the
// restart stops it with an error, Redownload clears the error and the saved
// completion time, so another restart during the download does not stop it
// again, and the completion is saved anew at the end.
func TestRedownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon(t)
		svc, eng := d.start(2)
		hash := addTorrent(t, svc, "c.bin")
		writeData(t, d.root, "c.bin", 1000)
		finish(t, eng, hash)
		nextPoll()
		if saved(t, d.db, hash).CompletedAt.IsZero() {
			t.Fatal("completion time not saved")
		}

		if err := os.Remove(filepath.Join(d.root, "c.bin")); err != nil {
			t.Fatal(err)
		}
		svc, eng = d.start(2)
		failed := get(t, svc, hash)
		if failed.State != engine.StateError || !strings.HasPrefix(failed.Error, engine.ErrFilesMissing.Error()) {
			t.Fatalf("restored torrent without its file = %s %q, want %s and an error that starts with %q", failed.State, failed.Error, engine.StateError, engine.ErrFilesMissing)
		}
		nextPoll()
		if got := saved(t, d.db, hash).LastError; got != failed.Error {
			t.Fatalf("saved LastError = %q, want %q", got, failed.Error)
		}

		redownload(t, svc, hash)
		if n := eng.Verifies(hash); n != 1 {
			t.Errorf("engine Verify calls = %d, want 1", n)
		}
		tr := get(t, svc, hash)
		if tr.State == engine.StateError || tr.Error != "" || !tr.CompletedAt.IsZero() {
			t.Errorf("after Redownload: State, Error, CompletedAt = %s, %q, %v; want no error and no completion time", tr.State, tr.Error, tr.CompletedAt)
		}
		if row := saved(t, d.db, hash); !row.CompletedAt.IsZero() || row.LastError != "" {
			t.Errorf("saved after Redownload: CompletedAt, LastError = %v, %q; want both cleared", row.CompletedAt, row.LastError)
		}

		// The check finds the file missing, and the download starts.
		err := eng.Update(hash, func(st *engine.Status) {
			st.BytesCompleted, st.Progress, st.State = 0, 0, engine.StateDownloading
		})
		if err != nil {
			t.Fatal(err)
		}
		nextPoll()
		svc, eng = d.start(2)
		if tr := get(t, svc, hash); tr.State != engine.StateDownloading || tr.Error != "" {
			t.Errorf("restarted during the download: State, Error = %s, %q; want %s and no error", tr.State, tr.Error, engine.StateDownloading)
		}

		writeData(t, d.root, "c.bin", 1000)
		finish(t, eng, hash)
		nextPoll()
		if tr := get(t, svc, hash); tr.State != engine.StateSeeding || tr.CompletedAt.IsZero() {
			t.Errorf("downloaded again: State, CompletedAt = %s, %v; want %s and a completion time", tr.State, tr.CompletedAt, engine.StateSeeding)
		}
		if saved(t, d.db, hash).CompletedAt.IsZero() {
			t.Error("completion time not saved again")
		}
	})
}

// TestRedownloadQueues downloads a seeding torrent again while the only slot
// is taken: it waits in the queue, paused in the engine, and starts when the
// slot frees.
func TestRedownloadQueues(t *testing.T) {
	svc, eng := queueService(t, 1, noPoll)
	seeding := addTorrent(t, svc, "seeding.bin")
	finish(t, eng, seeding)
	running := add(t, svc, "running")
	wantStates(t, svc, map[engine.InfoHash]engine.State{seeding: engine.StateSeeding, running: engine.StateMetadata})

	redownload(t, svc, seeding)
	wantStates(t, svc, map[engine.InfoHash]engine.State{seeding: engine.StateQueued, running: engine.StateMetadata})
	if st, err := eng.Get(t.Context(), seeding); err != nil || st.State != engine.StatePaused {
		t.Errorf("queued torrent in the engine: state %s, %v; want %s", st.State, err, engine.StatePaused)
	}
	// Again while queued: checked again, still queued.
	redownload(t, svc, seeding)
	if n := eng.Verifies(seeding); n != 2 {
		t.Errorf("engine Verify calls = %d, want 2", n)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{seeding: engine.StateQueued})

	if err := svc.Remove(t.Context(), running, false); err != nil {
		t.Fatal(err)
	}
	// The fake's check ends at once and finds every byte.
	wantStates(t, svc, map[engine.InfoHash]engine.State{seeding: engine.StateSeeding})
}

// TestRedownloadWithFreeSlot downloads a torrent in StateError again while
// a slot is free: it runs at once and takes the slot.
func TestRedownloadWithFreeSlot(t *testing.T) {
	svc, eng := queueService(t, 1, noPoll)
	hash := addTorrent(t, svc, "failed.bin")
	if err := eng.Update(hash, func(st *engine.Status) { st.State, st.Error = engine.StateError, "disk full" }); err != nil {
		t.Fatal(err)
	}
	redownload(t, svc, hash)
	wantStates(t, svc, map[engine.InfoHash]engine.State{hash: engine.StateDownloading})
	// The check counts as a download: the next torrent waits.
	next := add(t, svc, "next")
	wantStates(t, svc, map[engine.InfoHash]engine.State{next: engine.StateQueued})
}

// TestRedownloadKeepsPause checks a paused torrent stopped by an error: the
// error goes, the pause stays.
func TestRedownloadKeepsPause(t *testing.T) {
	svc, eng := queueService(t, 1, noPoll)
	hash := addTorrent(t, svc, "paused.bin")
	if err := svc.Pause(t.Context(), hash); err != nil {
		t.Fatal(err)
	}
	if err := eng.Update(hash, func(st *engine.Status) { st.State, st.Error = engine.StateError, "disk full" }); err != nil {
		t.Fatal(err)
	}
	redownload(t, svc, hash)
	if tr := get(t, svc, hash); tr.State != engine.StatePaused || !tr.Paused || tr.Error != "" {
		t.Errorf("after Redownload: State, Paused, Error = %s, %v, %q; want %s, true, no error", tr.State, tr.Paused, tr.Error, engine.StatePaused)
	}
	if n := eng.Verifies(hash); n != 1 {
		t.Errorf("engine Verify calls = %d, want 1", n)
	}
	// It holds no slot.
	other := add(t, svc, "other")
	wantStates(t, svc, map[engine.InfoHash]engine.State{other: engine.StateMetadata})
}

// TestRedownloadEngineFails puts the saved completion time and last error
// back when the engine cannot check the torrent.
func TestRedownloadEngineFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := &failingEngine{Engine: fake.New(), failVerify: true}
		t.Cleanup(func() { _ = eng.Close() })
		db := newStore(t)
		svc, root := newServiceWith(t, eng, db, service.Options{MaxActiveDownloads: 1, PollInterval: pollInterval})
		hash := addTorrent(t, svc, "c.bin")
		writeData(t, root, "c.bin", 1000)
		finish(t, eng.Engine, hash)
		nextPoll()
		if err := eng.Update(hash, func(st *engine.Status) { st.State, st.Error = engine.StateError, "disk full" }); err != nil {
			t.Fatal(err)
		}
		nextPoll()
		before := saved(t, db, hash)
		if before.CompletedAt.IsZero() || before.LastError != "disk full" {
			t.Fatalf("saved before: CompletedAt, LastError = %v, %q; want both set", before.CompletedAt, before.LastError)
		}

		if err := svc.Redownload(t.Context(), hash); !errors.Is(err, errInjected) {
			t.Fatalf("Redownload() error = %v, want the engine's", err)
		}
		if row := saved(t, db, hash); !row.CompletedAt.Equal(before.CompletedAt) || row.LastError != before.LastError {
			t.Errorf("saved after the failure: CompletedAt, LastError = %v, %q; want %v, %q", row.CompletedAt, row.LastError, before.CompletedAt, before.LastError)
		}
		if tr := get(t, svc, hash); !tr.CompletedAt.Equal(before.CompletedAt) {
			t.Errorf("CompletedAt after the failure = %v, want %v", tr.CompletedAt, before.CompletedAt)
		}
	})
}

// TestRedownloadSaveFails leaves the torrent alone when the store fails.
func TestRedownloadSaveFails(t *testing.T) {
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	svc, _ := newServiceWith(t, eng, failingStore{Store: newStore(t), fail: "SetCompleted"}, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
	hash := addTorrent(t, svc, "c.bin")
	if err := svc.Redownload(t.Context(), hash); !errors.Is(err, errInjected) {
		t.Fatalf("Redownload() error = %v, want the store's", err)
	}
	if n := eng.Verifies(hash); n != 0 {
		t.Errorf("engine Verify calls = %d, want 0", n)
	}
}
