package service_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// errInjected is the error of the failing store and engine.
var errInjected = errors.New("injected failure")

// failingStore is a store whose method named fail returns errInjected, until
// healed, if set, is true.
type failingStore struct {
	store.Store
	fail   string
	healed *atomic.Bool
}

// fails reports whether the method named method fails.
func (f failingStore) fails(method string) bool {
	return f.fail == method && (f.healed == nil || !f.healed.Load())
}

func (f failingStore) CreateTorrent(ctx context.Context, t store.Torrent) (store.Torrent, error) {
	if f.fails("CreateTorrent") {
		return store.Torrent{}, errInjected
	}
	return f.Store.CreateTorrent(ctx, t)
}

func (f failingStore) SetPaused(ctx context.Context, hash engine.InfoHash, paused bool) error {
	if f.fails("SetPaused") {
		return errInjected
	}
	return f.Store.SetPaused(ctx, hash, paused)
}

func (f failingStore) SetPauseReason(ctx context.Context, hash engine.InfoHash, reason string, seedLimitExempt bool) error {
	if f.fails("SetPauseReason") {
		return errInjected
	}
	return f.Store.SetPauseReason(ctx, hash, reason, seedLimitExempt)
}

func (f failingStore) SetCompleted(ctx context.Context, hash engine.InfoHash, at time.Time) error {
	if f.fails("SetCompleted") {
		return errInjected
	}
	return f.Store.SetCompleted(ctx, hash, at)
}

func (f failingStore) SetRemoving(ctx context.Context, hash engine.InfoHash, removing, deleteFiles bool) error {
	if f.fails("SetRemoving") {
		return errInjected
	}
	return f.Store.SetRemoving(ctx, hash, removing, deleteFiles)
}

func (f failingStore) DeleteTorrent(ctx context.Context, hash engine.InfoHash) error {
	if f.fails("DeleteTorrent") {
		return errInjected
	}
	return f.Store.DeleteTorrent(ctx, hash)
}

func (f failingStore) SetSkipFiles(ctx context.Context, hash engine.InfoHash, skip []int) error {
	if f.fails("SetSkipFiles") {
		return errInjected
	}
	return f.Store.SetSkipFiles(ctx, hash, skip)
}

func (f failingStore) MoveTorrent(ctx context.Context, hash engine.InfoHash, pos int64) ([]engine.InfoHash, error) {
	if f.fails("MoveTorrent") {
		return nil, errInjected
	}
	return f.Store.MoveTorrent(ctx, hash, pos)
}

func (f failingStore) SetSetting(ctx context.Context, key, value string) error {
	if f.fails("SetSetting") {
		return errInjected
	}
	return f.Store.SetSetting(ctx, key, value)
}

func (f failingStore) SetSettings(ctx context.Context, values map[string]string) error {
	if f.fails("SetSettings") {
		return errInjected
	}
	return f.Store.SetSettings(ctx, values)
}

// failingEngine is the fake engine with failing Pause, Resume, Verify,
// SetFileSelection and Remove, when set. With failRemove, Remove fails and
// keeps the torrent; with failRemoveAfter, it takes the torrent out and then
// fails, as the real engine does when it cannot delete a file.
type failingEngine struct {
	*fake.Engine
	failPause, failResume, failVerify bool
	failRemove, failRemoveAfter       bool
	failSelect                        bool
}

func (f *failingEngine) SetFileSelection(ctx context.Context, hash engine.InfoHash, skip []int) error {
	if f.failSelect {
		return errInjected
	}
	return f.Engine.SetFileSelection(ctx, hash, skip)
}

func (f *failingEngine) Verify(ctx context.Context, hash engine.InfoHash) error {
	if f.failVerify {
		return errInjected
	}
	return f.Engine.Verify(ctx, hash)
}

func (f *failingEngine) Pause(ctx context.Context, hash engine.InfoHash) error {
	if f.failPause {
		return errInjected
	}
	return f.Engine.Pause(ctx, hash)
}

func (f *failingEngine) Resume(ctx context.Context, hash engine.InfoHash) error {
	if f.failResume {
		return errInjected
	}
	return f.Engine.Resume(ctx, hash)
}

func (f *failingEngine) Remove(ctx context.Context, hash engine.InfoHash, deleteFiles bool) error {
	if f.failRemove {
		return errInjected
	}
	if err := f.Engine.Remove(ctx, hash, deleteFiles); err != nil {
		return err
	}
	if f.failRemoveAfter {
		return errInjected
	}
	return nil
}

// persistentService returns a service on the fake engine and a real store,
// with the given limit, polling every pollInterval.
func persistentService(t *testing.T, limit int) (*service.Service, *fake.Engine, *sqlite.DB) {
	t.Helper()
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	db := newStore(t)
	svc, _ := newServiceWith(t, eng, db, service.Options{MaxActiveDownloads: limit, PollInterval: pollInterval})
	return svc, eng, db
}

// saved returns the stored torrent.
func saved(t *testing.T, db store.Store, hash engine.InfoHash) store.Torrent {
	t.Helper()
	tr, err := db.GetTorrent(t.Context(), hash)
	if err != nil {
		t.Fatalf("GetTorrent(%s) error = %v", hash, err)
	}
	return tr
}

// savedCount returns how many torrents the store has.
func savedCount(t *testing.T, db store.Store) int {
	t.Helper()
	list, err := db.ListTorrents(t.Context())
	if err != nil {
		t.Fatalf("ListTorrents() error = %v", err)
	}
	return len(list)
}

func TestAddSavesMagnet(t *testing.T) {
	svc, _, db := persistentService(t, 10)
	src := magnet("saved")
	tr, err := svc.Add(t.Context(), src, "Filmek/2026", false)
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}

	got := saved(t, db, tr.InfoHash)
	want := store.Torrent{
		InfoHash: tr.InfoHash,
		Name:     "saved",
		Magnet:   src.Magnet,
		SavePath: "Filmek/2026",
		QueuePos: 1,
		AddedAt:  tr.AddedAt.UTC(),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stored torrent =\n%+v\nwant\n%+v", got, want)
	}
}

func TestAddSavesTorrentFile(t *testing.T) {
	svc, _, db := persistentService(t, 10)
	data, hash := enginetest.Torrent("file.bin", 1000)
	if _, err := svc.Add(t.Context(), service.Source{Torrent: data}, "", false); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	got := saved(t, db, hash)
	if !got.HasMetaInfo || !bytes.Equal(got.MetaInfo, data) || got.Magnet != "" || got.Name != "file.bin" || got.SavePath != "" {
		t.Errorf("stored torrent = %+v, want the .torrent file, its name and the root", got)
	}
}

func TestAddQueuePositions(t *testing.T) {
	svc, _, db := persistentService(t, 1)
	hashes := []engine.InfoHash{add(t, svc, "a"), add(t, svc, "b"), add(t, svc, "c")}
	for i, h := range hashes {
		got := saved(t, db, h)
		if got.QueuePos != int64(i+1) {
			t.Errorf("QueuePos of torrent %d = %d, want %d", i, got.QueuePos, i+1)
		}
		if got.Paused {
			t.Errorf("torrent %d is saved paused; the queue's hold is not saved", i)
		}
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{
		hashes[0]: engine.StateMetadata, hashes[1]: engine.StateQueued, hashes[2]: engine.StateQueued,
	})
}

func TestAddRejectedLeavesNoRow(t *testing.T) {
	svc, _, db := persistentService(t, 10)
	add(t, svc, "kept")
	if _, err := svc.Add(t.Context(), service.Source{Magnet: "magnet:?dn=no-hash"}, "", false); !errors.Is(err, engine.ErrInvalidInput) {
		t.Errorf("Add() of an invalid magnet error = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.Add(t.Context(), magnet("kept"), "", false); !errors.Is(err, engine.ErrAlreadyExists) {
		t.Errorf("Add() of a duplicate error = %v, want ErrAlreadyExists", err)
	}
	if got := savedCount(t, db); got != 1 {
		t.Errorf("stored torrents = %d, want 1", got)
	}
}

func TestAddStoreFailureUndoes(t *testing.T) {
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	svc, _ := newServiceWith(t, eng, failingStore{Store: newStore(t), fail: "CreateTorrent"}, service.Options{MaxActiveDownloads: 10})

	if _, err := svc.Add(t.Context(), magnet("lost"), "", false); !errors.Is(err, errInjected) {
		t.Fatalf("Add() error = %v, want the store's error", err)
	}
	if list, err := eng.List(t.Context()); err != nil || len(list) != 0 {
		t.Errorf("engine after a failed save = %v, %v; want empty", list, err)
	}
	if list, err := svc.List(t.Context()); err != nil || len(list) != 0 {
		t.Errorf("List() after a failed save = %v, %v; want empty", list, err)
	}
}

// TestAddAlreadySaved adds a torrent whose row is saved but which is not in
// the engine, because it could not be restored: the store refuses it, and
// the engine is put back as it was.
func TestAddAlreadySaved(t *testing.T) {
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	db := newStore(t)
	src := magnet("stale")
	hash := enginetest.Hash("stale")
	if _, err := db.CreateTorrent(t.Context(), store.Torrent{InfoHash: hash, Magnet: src.Magnet, SavePath: "../outside", AddedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	svc, _ := newServiceWith(t, eng, db, service.Options{MaxActiveDownloads: 10})

	if _, err := svc.Add(t.Context(), src, "", false); !errors.Is(err, engine.ErrAlreadyExists) {
		t.Fatalf("Add() of a saved torrent error = %v, want ErrAlreadyExists", err)
	}
	if _, err := eng.Get(t.Context(), hash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("engine Get() after the failed save error = %v, want ErrNotFound", err)
	}
}

func TestRemoveDeletesRow(t *testing.T) {
	svc, eng, db := persistentService(t, 10)
	removed := add(t, svc, "removed")
	gone := add(t, svc, "gone from the engine")
	kept := add(t, svc, "kept")

	if err := svc.Remove(t.Context(), removed, false); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	// The engine no longer knows it; the row goes all the same.
	if err := eng.Remove(t.Context(), gone, false); err != nil {
		t.Fatal(err)
	}
	if err := svc.Remove(t.Context(), gone, true); err != nil {
		t.Fatalf("Remove() of a torrent the engine lost error = %v", err)
	}

	for _, h := range []engine.InfoHash{removed, gone} {
		if _, err := db.GetTorrent(t.Context(), h); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("stored torrent after Remove: error = %v, want ErrNotFound", err)
		}
	}
	saved(t, db, kept)
}

func TestPauseResumeSaved(t *testing.T) {
	svc, _, db := persistentService(t, 1)
	running := add(t, svc, "running")
	queued := add(t, svc, "queued")

	for _, tc := range []struct {
		name   string
		call   func(context.Context, engine.InfoHash) error
		hash   engine.InfoHash
		paused bool
	}{
		{"pause running", svc.Pause, running, true},
		{"pause again", svc.Pause, running, true},
		{"resume", svc.Resume, running, false},
		{"pause queued", svc.Pause, queued, true},
		{"resume queued", svc.Resume, queued, false},
	} {
		if err := tc.call(t.Context(), tc.hash); err != nil {
			t.Fatalf("%s: error = %v", tc.name, err)
		}
		if got := saved(t, db, tc.hash).Paused; got != tc.paused {
			t.Errorf("%s: saved Paused = %v, want %v", tc.name, got, tc.paused)
		}
	}
}

func TestPauseEngineFailureRestoresRow(t *testing.T) {
	eng := &failingEngine{Engine: fake.New()}
	t.Cleanup(func() { _ = eng.Close() })
	db := newStore(t)
	svc, _ := newServiceWith(t, eng, db, service.Options{MaxActiveDownloads: 10})
	hash := add(t, svc, "a")

	eng.failPause = true
	if err := svc.Pause(t.Context(), hash); !errors.Is(err, errInjected) {
		t.Fatalf("Pause() error = %v, want the engine's error", err)
	}
	if saved(t, db, hash).Paused {
		t.Error("saved Paused = true after the engine failed to pause")
	}
	eng.failPause = false

	if err := svc.Pause(t.Context(), hash); err != nil {
		t.Fatal(err)
	}
	eng.failResume = true
	if err := svc.Resume(t.Context(), hash); !errors.Is(err, errInjected) {
		t.Fatalf("Resume() error = %v, want the engine's error", err)
	}
	if !saved(t, db, hash).Paused {
		t.Error("saved Paused = false after the engine failed to resume")
	}
	if got := state(t, svc, hash); got != engine.StatePaused {
		t.Errorf("state = %s, want %s", got, engine.StatePaused)
	}
}

func TestPauseStoreFailure(t *testing.T) {
	eng := fake.New()
	t.Cleanup(func() { _ = eng.Close() })
	svc, _ := newServiceWith(t, eng, failingStore{Store: newStore(t), fail: "SetPaused"}, service.Options{MaxActiveDownloads: 10})
	hash := add(t, svc, "a")

	if err := svc.Pause(t.Context(), hash); !errors.Is(err, errInjected) {
		t.Fatalf("Pause() error = %v, want the store's error", err)
	}
	if got := state(t, svc, hash); got != engine.StateMetadata {
		t.Errorf("state after a failed save = %s, want %s: the engine is not paused", got, engine.StateMetadata)
	}
}

func TestMetadataSaved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, eng, db := persistentService(t, 10)
		data, hash := enginetest.Torrent("Debian.iso", 4096)
		if _, err := svc.Add(t.Context(), service.Source{Magnet: enginetest.Magnet(hash, "")}, "", false); err != nil {
			t.Fatal(err)
		}
		nextPoll()
		if saved(t, db, hash).HasMetaInfo {
			t.Fatal("metainfo saved before the metadata arrived")
		}

		if err := eng.GotMetadata(hash, data); err != nil {
			t.Fatal(err)
		}
		nextPoll()
		got := saved(t, db, hash)
		if !got.HasMetaInfo || !bytes.Equal(got.MetaInfo, data) || got.Name != "Debian.iso" {
			t.Errorf("stored metainfo = %d bytes, name %q; want the %d-byte .torrent, Debian.iso", len(got.MetaInfo), got.Name, len(data))
		}
	})
}

func TestCompletionSavedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, eng, db := persistentService(t, 10)
		hash := add(t, svc, "done")
		nextPoll()
		if !saved(t, db, hash).CompletedAt.IsZero() {
			t.Fatal("completion saved before the download completed")
		}

		finish(t, eng, hash)
		nextPoll()
		// The clock of the bubble stands still while the round runs, at the
		// time of the round.
		first := saved(t, db, hash).CompletedAt
		if !first.Equal(time.Now()) {
			t.Errorf("CompletedAt = %v, want the time of the poll, %v", first, time.Now())
		}
		nextPoll()
		if again := saved(t, db, hash).CompletedAt; !again.Equal(first) {
			t.Errorf("CompletedAt changed from %v to %v; it is saved once", first, again)
		}
	})
}

func TestErrorSaved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, eng, db := persistentService(t, 10)
		hash := add(t, svc, "broken")
		err := eng.Update(hash, func(st *engine.Status) {
			st.State, st.Error = engine.StateError, "disk full"
		})
		if err != nil {
			t.Fatal(err)
		}
		nextPoll()
		if got := saved(t, db, hash).LastError; got != "disk full" {
			t.Errorf("saved LastError = %q, want %q", got, "disk full")
		}
	})
}

func TestResumeClearsError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
	}{
		{"started", 10},
		{"queued", 1}, // the other torrent holds the only slot
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc, eng, db := persistentService(t, tc.limit)
				hash := add(t, svc, "broken")
				fail := func() {
					t.Helper()
					err := eng.Update(hash, func(st *engine.Status) {
						st.State, st.Error = engine.StateError, "disk full"
					})
					if err != nil {
						t.Fatal(err)
					}
					nextPoll()
					if got := saved(t, db, hash).LastError; got != "disk full" {
						t.Fatalf("saved LastError = %q, want %q", got, "disk full")
					}
				}
				fail()
				add(t, svc, "other")

				if err := svc.Resume(t.Context(), hash); err != nil {
					t.Fatalf("Resume() error = %v", err)
				}
				if got := saved(t, db, hash).LastError; got != "" {
					t.Errorf("saved LastError after Resume = %q, want it cleared", got)
				}
				if got, err := svc.Get(t.Context(), hash); err != nil || (got.State == engine.StateQueued) != (tc.limit == 1) {
					t.Errorf("Get() = %v, %v; want queued only with limit 1", got.State, err)
				}
				// The same error again is saved again.
				if tc.limit > 1 {
					fail()
				}
			})
		})
	}
}

func TestMaxActiveDownloadsSaved(t *testing.T) {
	db := newStore(t)
	svc, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 1})
	setLimit(t, svc, 2)
	if got, err := db.GetSetting(t.Context(), "MaxActiveDownloads"); err != nil || got != "2" {
		t.Fatalf("saved setting = %q, %v; want 2", got, err)
	}

	// A new service on the same store uses the saved limit, not the
	// configured 1: the second download starts at once.
	again, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
	a, b := add(t, again, "a"), add(t, again, "b")
	wantStates(t, again, map[engine.InfoHash]engine.State{a: engine.StateMetadata, b: engine.StateMetadata})
}

func TestInvalidSavedLimitIgnored(t *testing.T) {
	for _, value := range []string{"abc", "0", "-3", "21"} {
		t.Run(value, func(t *testing.T) {
			db := newStore(t)
			if err := db.SetSetting(t.Context(), "MaxActiveDownloads", value); err != nil {
				t.Fatal(err)
			}
			svc, _ := newServiceWith(t, fake.New(), db, service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
			a, b := add(t, svc, "a"), add(t, svc, "b")
			wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata, b: engine.StateQueued})
		})
	}
}

func TestUpdateSettingsStoreFailure(t *testing.T) {
	svc, _ := newServiceWith(t, fake.New(), failingStore{Store: newStore(t), fail: "SetSettings"},
		service.Options{MaxActiveDownloads: 1, PollInterval: noPoll})
	a, b := add(t, svc, "a"), add(t, svc, "b")
	n := 2
	if _, err := svc.UpdateSettings(t.Context(), service.SettingsPatch{MaxActiveDownloads: &n}); !errors.Is(err, errInjected) {
		t.Fatalf("UpdateSettings() error = %v, want the store's error", err)
	}
	if got, err := svc.Settings(t.Context()); err != nil || got.MaxActiveDownloads != 1 {
		t.Errorf("Settings() after the failure = %+v, %v; want MaxActiveDownloads 1", got, err)
	}
	// The limit is unchanged: b still waits.
	wantStates(t, svc, map[engine.InfoHash]engine.State{a: engine.StateMetadata, b: engine.StateQueued})
}
