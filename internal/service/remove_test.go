package service_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// rowGone reports whether the store has no row of hash.
func rowGone(t *testing.T, st store.Store, hash engine.InfoHash) bool {
	t.Helper()
	_, err := st.GetTorrent(t.Context(), hash)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetTorrent() error = %v", err)
	}
	return err != nil
}

// wantRemovePending fails the test unless the service reports hash as a
// removal that has not finished: out of the engine, in StateError with
// ErrRemovePending, and refused by Pause, Resume and Redownload.
func wantRemovePending(t *testing.T, svc *service.Service, eng engine.Engine, hash engine.InfoHash, name string) {
	t.Helper()
	if _, err := eng.Get(t.Context(), hash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("engine Get() error = %v, want ErrNotFound", err)
	}
	got, err := svc.Get(t.Context(), hash)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got.State != engine.StateError || !strings.HasPrefix(got.Error, service.ErrRemovePending.Error()) {
		t.Errorf("Get() = %s %q, want %s and an error that starts with %q", got.State, got.Error, engine.StateError, service.ErrRemovePending)
	}
	if got.Name != name {
		t.Errorf("Get() Name = %q, want %q", got.Name, name)
	}
	if all, _ := list(t, svc); all[hash].Error != got.Error {
		t.Errorf("List() has it as %s %q, want as Get() does", all[hash].State, all[hash].Error)
	}
	if err := svc.Pause(t.Context(), hash); !errors.Is(err, service.ErrRemovePending) {
		t.Errorf("Pause() error = %v, want ErrRemovePending", err)
	}
	if err := svc.Resume(t.Context(), hash); !errors.Is(err, service.ErrRemovePending) {
		t.Errorf("Resume() error = %v, want ErrRemovePending", err)
	}
	if err := svc.Redownload(t.Context(), hash); !errors.Is(err, service.ErrRemovePending) {
		t.Errorf("Redownload() error = %v, want ErrRemovePending", err)
	}
}

// TestRemoveDeleteFails removes a torrent whose row cannot be deleted: the
// caller gets the error, the torrent is reported as a pending removal, and
// the poll deletes the row once the store works again.
func TestRemoveDeleteFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng := fake.New()
		t.Cleanup(func() { _ = eng.Close() })
		db := newStore(t)
		healed := new(atomic.Bool)
		st := failingStore{Store: db, fail: "DeleteTorrent", healed: healed}
		svc, _ := newServiceWith(t, eng, st, service.Options{MaxActiveDownloads: 1, PollInterval: pollInterval})
		removed := add(t, svc, "removed")
		queued := add(t, svc, "queued")
		name, err := svc.Get(t.Context(), removed)
		if err != nil {
			t.Fatal(err)
		}

		if err := svc.Remove(t.Context(), removed, true); !errors.Is(err, errInjected) {
			t.Fatalf("Remove() error = %v, want the store's error", err)
		}
		wantRemovePending(t, svc, eng, removed, name.Name)
		if row := saved(t, db, removed); !row.Removing || !row.DeleteFiles {
			t.Errorf("saved Removing, DeleteFiles = %v, %v; want true, true", row.Removing, row.DeleteFiles)
		}
		// The slot it freed went to the queue.
		wantStates(t, svc, map[engine.InfoHash]engine.State{queued: engine.StateMetadata})

		// The poll tries again; the row stays while the store fails.
		nextPoll()
		if rowGone(t, db, removed) {
			t.Fatal("row deleted while the store fails")
		}
		healed.Store(true)
		nextPoll()
		if !rowGone(t, db, removed) {
			t.Error("row still saved after the store healed")
		}
		if _, err := svc.Get(t.Context(), removed); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("Get() after the row was deleted: error = %v, want ErrNotFound", err)
		}
		saved(t, db, queued)
	})
}

// TestRemoveAgainWhilePending removes a pending removal again: Remove deletes
// the row at once.
func TestRemoveAgainWhilePending(t *testing.T) {
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	db := newStore(t)
	healed := new(atomic.Bool)
	svc, _ := newServiceWith(t, eng, failingStore{Store: db, fail: "DeleteTorrent", healed: healed},
		service.Options{MaxActiveDownloads: 10, PollInterval: noPoll})
	hash := add(t, svc, "again")

	if err := svc.Remove(t.Context(), hash, false); !errors.Is(err, errInjected) {
		t.Fatalf("Remove() error = %v, want the store's error", err)
	}
	if err := svc.Remove(t.Context(), hash, false); !errors.Is(err, errInjected) {
		t.Fatalf("second Remove() while the store fails: error = %v, want the store's error", err)
	}
	healed.Store(true)
	if err := svc.Remove(t.Context(), hash, false); err != nil {
		t.Fatalf("Remove() after the store works again: error = %v", err)
	}
	if !rowGone(t, db, hash) {
		t.Error("row still saved after Remove()")
	}
	if _, err := svc.Get(t.Context(), hash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Get() after Remove() error = %v, want ErrNotFound", err)
	}
}

// TestRemoveSaveFails removes a torrent whose removal cannot be saved:
// nothing changes.
func TestRemoveSaveFails(t *testing.T) {
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	db := newStore(t)
	svc, _ := newServiceWith(t, eng, failingStore{Store: db, fail: "SetRemoving"}, service.Options{MaxActiveDownloads: 10})
	hash := add(t, svc, "kept")

	if err := svc.Remove(t.Context(), hash, true); !errors.Is(err, errInjected) {
		t.Fatalf("Remove() error = %v, want the store's error", err)
	}
	if _, err := eng.Get(t.Context(), hash); err != nil {
		t.Errorf("engine Get() error = %v, want the torrent kept", err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{hash: engine.StateMetadata})
	if row := saved(t, db, hash); row.Removing {
		t.Error("saved Removing = true, want false")
	}
}

// TestRemoveEngineFails removes a torrent the engine fails to remove. If the
// engine keeps it, the torrent and its row stay, and the saved removal is
// undone. If the engine took it out before failing, the row goes too.
func TestRemoveEngineFails(t *testing.T) {
	for _, tc := range []struct {
		name     string
		eng      *failingEngine
		wantKept bool
	}{
		{"kept", &failingEngine{Engine: fake.New(), failRemove: true}, true},
		{"taken out", &failingEngine{Engine: fake.New(), failRemoveAfter: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() { _ = tc.eng.Close() })
			db := newStore(t)
			svc, _ := newServiceWith(t, tc.eng, db, service.Options{MaxActiveDownloads: 10})
			hash := add(t, svc, "failing")

			if err := svc.Remove(t.Context(), hash, true); !errors.Is(err, errInjected) {
				t.Fatalf("Remove() error = %v, want the engine's error", err)
			}
			_, err := svc.Get(t.Context(), hash)
			if tc.wantKept {
				if err != nil {
					t.Errorf("Get() error = %v, want the torrent kept", err)
				}
				if row := saved(t, db, hash); row.Removing || row.DeleteFiles {
					t.Errorf("saved Removing, DeleteFiles = %v, %v; want the removal undone", row.Removing, row.DeleteFiles)
				}
				return
			}
			if !errors.Is(err, engine.ErrNotFound) {
				t.Errorf("Get() error = %v, want ErrNotFound", err)
			}
			if !rowGone(t, db, hash) {
				t.Error("row still saved, want it deleted with the torrent out of the engine")
			}
		})
	}
}

// recordingEngine is the fake engine that records the calls of Add and
// Remove.
type recordingEngine struct {
	*fake.Engine
	mu    sync.Mutex
	calls []string
}

func (r *recordingEngine) record(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *recordingEngine) Add(ctx context.Context, req engine.AddRequest) (engine.Status, error) {
	st, err := r.Engine.Add(ctx, req)
	r.record(fmt.Sprintf("Add %s paused=%v", st.InfoHash, req.Paused))
	return st, err
}

func (r *recordingEngine) Remove(ctx context.Context, hash engine.InfoHash, deleteFiles bool) error {
	r.record(fmt.Sprintf("Remove %s deleteFiles=%v", hash, deleteFiles))
	return r.Engine.Remove(ctx, hash, deleteFiles)
}

// TestRemovePendingAcrossRestart stops the daemon while two removals are
// pending. The next start puts neither back in the engine, so nothing is
// downloaded again; it deletes the files of the one removed with its files,
// and the rows once the store works.
func TestRemovePendingAcrossRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon(t)
		healed := new(atomic.Bool)
		st := failingStore{Store: d.db, fail: "DeleteTorrent", healed: healed}
		opts := service.Options{DownloadDir: d.root, MaxActiveDownloads: 10, PollInterval: pollInterval}

		first := fake.New()
		t.Cleanup(func() { _ = first.Close() })
		svc, err := service.New(t.Context(), first, st, opts)
		if err != nil {
			t.Fatal(err)
		}
		data, withFiles := enginetest.Torrent("Debian.iso", 4096)
		if _, err := svc.Add(t.Context(), service.Source{Torrent: data}, "Filmek", false); err != nil {
			t.Fatal(err)
		}
		keepFiles := add(t, svc, "keep the files")
		keepName := saved(t, d.db, keepFiles).Name
		if err := svc.Remove(t.Context(), withFiles, true); !errors.Is(err, errInjected) {
			t.Fatalf("Remove(deleteFiles) error = %v, want the store's error", err)
		}
		if err := svc.Remove(t.Context(), keepFiles, false); !errors.Is(err, errInjected) {
			t.Fatalf("Remove() error = %v, want the store's error", err)
		}
		if err := svc.Close(context.Background()); err != nil {
			t.Fatal(err)
		}

		// The store still fails at the start.
		eng := &recordingEngine{Engine: fake.New()}
		t.Cleanup(func() { _ = eng.Close() })
		svc, err = service.New(t.Context(), eng, st, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = svc.Close(context.Background()) })
		if list, err := eng.List(t.Context()); err != nil || len(list) != 0 {
			t.Errorf("engine after the restart = %v, %v; want empty", list, err)
		}
		wantCalls := []string{
			fmt.Sprintf("Add %s paused=true", withFiles),
			fmt.Sprintf("Remove %s deleteFiles=true", withFiles),
		}
		eng.mu.Lock()
		calls := slices.Clone(eng.calls)
		eng.mu.Unlock()
		if !slices.Equal(calls, wantCalls) {
			t.Errorf("engine calls at the restart = %q, want %q", calls, wantCalls)
		}
		wantRemovePending(t, svc, eng, withFiles, "Debian.iso")
		wantRemovePending(t, svc, eng, keepFiles, keepName)

		healed.Store(true)
		nextPoll()
		if !rowGone(t, d.db, withFiles) || !rowGone(t, d.db, keepFiles) {
			t.Error("rows still saved after the store healed")
		}
		if ts, err := svc.List(t.Context()); err != nil || len(ts) != 0 {
			t.Errorf("List() after the rows were deleted = %v, %v; want empty", ts, err)
		}
	})
}

// TestRestoreFinishesRemoval starts on a row whose removal was saved, as if
// the daemon was killed while the engine removed the torrent: the start
// deletes the row instead of putting the torrent back.
func TestRestoreFinishesRemoval(t *testing.T) {
	d := newDaemon(t)
	svc, _ := d.start(10)
	removed := add(t, svc, "removed")
	kept := add(t, svc, "kept")
	if err := d.db.SetRemoving(t.Context(), removed, true, false); err != nil {
		t.Fatal(err)
	}

	svc, eng := d.start(10)
	if _, err := eng.Get(t.Context(), removed); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("engine Get() of the removed torrent error = %v, want ErrNotFound", err)
	}
	if !rowGone(t, d.db, removed) {
		t.Error("row of the removed torrent still saved")
	}
	if _, order := list(t, svc); !slices.Equal(order, []engine.InfoHash{kept}) {
		t.Errorf("List() = %v, want only %s", order, kept)
	}
}
