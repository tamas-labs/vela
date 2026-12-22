package service_test

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// addAlbum adds a torrent of three files, a.bin of 100, b.bin of 200 and
// c.bin of 300 bytes, and returns its hash.
func addAlbum(t *testing.T, svc *service.Service, paused bool) engine.InfoHash {
	t.Helper()
	data, hash := enginetest.MultiFileTorrent("album",
		enginetest.TorrentFile{Path: "a.bin", Size: 100},
		enginetest.TorrentFile{Path: "b.bin", Size: 200},
		enginetest.TorrentFile{Path: "c.bin", Size: 300},
	)
	if _, err := svc.Add(t.Context(), service.Source{Torrent: data}, "", paused); err != nil {
		t.Fatal(err)
	}
	return hash
}

// selectFiles selects the files of a torrent.
func selectFiles(t *testing.T, svc *service.Service, hash engine.InfoHash, selected ...int) {
	t.Helper()
	if err := svc.SetFileSelection(t.Context(), hash, selected); err != nil {
		t.Fatalf("SetFileSelection(%v) error = %v", selected, err)
	}
}

// wantSelected checks which files the service reports selected.
func wantSelected(t *testing.T, svc *service.Service, hash engine.InfoHash, want ...bool) {
	t.Helper()
	files, err := svc.Files(t.Context(), hash)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]bool, len(files))
	for i, f := range files {
		got[i] = f.Selected
	}
	if !slices.Equal(got, want) {
		t.Errorf("selected files = %v, want %v", got, want)
	}
}

// TestSetFileSelection selects files of a torrent added paused: the engine
// skips the others, the selection is saved and holds after a restart.
func TestSetFileSelection(t *testing.T) {
	d := newDaemon(t)
	svc, eng := d.start(1)
	hash := addAlbum(t, svc, true)

	selectFiles(t, svc, hash, 2, 0)
	wantSelected(t, svc, hash, true, false, true)
	if got := eng.Skipped(hash); !slices.Equal(got, []int{1}) {
		t.Errorf("engine skips %v, want [1]", got)
	}
	if got := saved(t, d.db, hash).SkipFiles; !slices.Equal(got, []int{1}) {
		t.Errorf("saved SkipFiles = %v, want [1]", got)
	}
	if tr, _ := svc.Get(t.Context(), hash); tr.Size != 400 || tr.State != engine.StatePaused {
		t.Errorf("torrent = %s of %d bytes, want paused, 400 bytes: only the selected files count", tr.State, tr.Size)
	}

	svc, eng = d.start(1)
	wantSelected(t, svc, hash, true, false, true)
	if got := eng.Skipped(hash); !slices.Equal(got, []int{1}) {
		t.Errorf("engine skips %v after the restart, want [1]", got)
	}

	selectFiles(t, svc, hash, 0, 1, 2)
	wantSelected(t, svc, hash, true, true, true)
	if got := saved(t, d.db, hash).SkipFiles; got != nil {
		t.Errorf("saved SkipFiles with every file selected = %v, want nil", got)
	}
}

func TestSetFileSelectionErrors(t *testing.T) {
	d := newDaemon(t)
	broken := store.Torrent{InfoHash: enginetest.Hash("broken"), Magnet: "magnet:?xt=urn:btih:xyz", AddedAt: time.Now().UTC()}
	if _, err := d.db.CreateTorrent(t.Context(), broken); err != nil {
		t.Fatal(err)
	}
	svc, eng := d.start(1)
	hash := addAlbum(t, svc, true)
	selectFiles(t, svc, hash, 0, 1)

	for _, selected := range [][]int{nil, {}, {3}, {-1}, {0, 0}} {
		if err := svc.SetFileSelection(t.Context(), hash, selected); !errors.Is(err, engine.ErrInvalidInput) {
			t.Errorf("SetFileSelection(%v) error = %v, want ErrInvalidInput", selected, err)
		}
	}
	// A refused selection changes nothing.
	if got := eng.Skipped(hash); !slices.Equal(got, []int{2}) {
		t.Errorf("engine skips %v, want [2]", got)
	}
	if got := saved(t, d.db, hash).SkipFiles; !slices.Equal(got, []int{2}) {
		t.Errorf("saved SkipFiles = %v, want [2]", got)
	}

	if err := svc.SetFileSelection(t.Context(), add(t, svc, "magnet"), []int{0}); !errors.Is(err, engine.ErrMetadataPending) {
		t.Errorf("SetFileSelection() before the metadata error = %v, want ErrMetadataPending", err)
	}
	if err := svc.SetFileSelection(t.Context(), enginetest.Hash("unknown"), []int{0}); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("SetFileSelection() of an unknown torrent error = %v, want ErrNotFound", err)
	}
	if err := svc.SetFileSelection(t.Context(), broken.InfoHash, []int{0}); !errors.Is(err, service.ErrNotRestored) {
		t.Errorf("SetFileSelection() of a torrent not restored error = %v, want ErrNotRestored", err)
	}
}

// TestSetFileSelectionFailures checks that a failure of the store or the
// engine leaves the selection as it was, saved and in the engine.
func TestSetFileSelectionFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon(t)
		var failing *failingEngine
		d.wrap = func(e *fake.Engine) engine.Engine {
			failing = &failingEngine{Engine: e}
			return failing
		}
		svc, eng := d.start(1)
		hash := addAlbum(t, svc, false)
		selectFiles(t, svc, hash, 0)
		finish(t, eng, hash)
		nextPoll()
		completedAt := saved(t, d.db, hash).CompletedAt
		if completedAt.IsZero() {
			t.Fatal("completion not saved")
		}

		// The engine fails: the selection and the completion are put back.
		failing.failSelect = true
		if err := svc.SetFileSelection(t.Context(), hash, []int{0, 1}); !errors.Is(err, errInjected) {
			t.Errorf("SetFileSelection() with a failing engine error = %v, want the engine's error", err)
		}
		row := saved(t, d.db, hash)
		if !slices.Equal(row.SkipFiles, []int{1, 2}) || !row.CompletedAt.Equal(completedAt) {
			t.Errorf("saved SkipFiles, CompletedAt = %v, %v; want [1 2], %v", row.SkipFiles, row.CompletedAt, completedAt)
		}
		if tr, _ := svc.Get(t.Context(), hash); !tr.CompletedAt.Equal(completedAt) {
			t.Errorf("CompletedAt = %v, want %v", tr.CompletedAt, completedAt)
		}
		failing.failSelect = false

		// The store fails: nothing changes in the engine.
		d.stop()
		e2 := fake.New()
		t.Cleanup(func() { _ = e2.Close() })
		svc2, _ := newServiceWith(t, e2, failingStore{Store: d.db, fail: "SetSkipFiles"},
			service.Options{MaxActiveDownloads: 1, PollInterval: pollInterval})
		if err := svc2.SetFileSelection(t.Context(), hash, []int{0, 1, 2}); !errors.Is(err, errInjected) {
			t.Errorf("SetFileSelection() with a failing store error = %v, want the store's error", err)
		}
		if got := e2.Skipped(hash); !slices.Equal(got, []int{1, 2}) {
			t.Errorf("engine skips %v, want [1 2]", got)
		}
	})
}

// TestSetFileSelectionReopens selects a missing file of a completed torrent:
// its completion time is cleared, and it waits in the queue for a slot. A
// selection that adds no missing file keeps the completion.
func TestSetFileSelectionReopens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon(t)
		svc, eng := d.start(1)
		hash := addAlbum(t, svc, false)
		selectFiles(t, svc, hash, 0)
		if err := eng.Update(hash, func(st *engine.Status) { st.BytesCompleted, st.State = 100, engine.StateSeeding }); err != nil {
			t.Fatal(err)
		}
		nextPoll()
		if saved(t, d.db, hash).CompletedAt.IsZero() {
			t.Fatal("completion not saved")
		}
		// Seeding takes no slot, so the other torrent downloads.
		other := add(t, svc, "other")

		// Skipping nothing that is missing keeps the completion.
		selectFiles(t, svc, hash, 0)
		if saved(t, d.db, hash).CompletedAt.IsZero() {
			t.Error("completion cleared by a selection of complete files")
		}

		selectFiles(t, svc, hash, 0, 1)
		tr, err := svc.Get(t.Context(), hash)
		if err != nil {
			t.Fatal(err)
		}
		if !tr.CompletedAt.IsZero() || !saved(t, d.db, hash).CompletedAt.IsZero() {
			t.Errorf("CompletedAt = %v, saved %v; want both cleared", tr.CompletedAt, saved(t, d.db, hash).CompletedAt)
		}
		if tr.State != engine.StateQueued {
			t.Errorf("state = %s, want %s: the other torrent has the slot", tr.State, engine.StateQueued)
		}
		if err := svc.Pause(t.Context(), other); err != nil {
			t.Fatal(err)
		}
		if got := state(t, svc, hash); got != engine.StateDownloading {
			t.Errorf("state after the slot was freed = %s, want %s", got, engine.StateDownloading)
		}
	})
}

// TestAddPaused adds a torrent paused: it takes no slot, is paused by the
// user, after a restart too, and Resume starts it.
func TestAddPaused(t *testing.T) {
	d := newDaemon(t)
	svc, _ := d.start(1)
	tr, err := svc.Add(t.Context(), magnet("paused"), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if tr.State != engine.StatePaused || !tr.Paused || tr.PauseReason != service.PauseUser {
		t.Errorf("Add() = %s, paused %v, reason %q; want paused by the user", tr.State, tr.Paused, tr.PauseReason)
	}
	other := add(t, svc, "other")
	if got := state(t, svc, other); got != engine.StateMetadata {
		t.Errorf("state of the other torrent = %s, want %s: a paused torrent takes no slot", got, engine.StateMetadata)
	}
	if !saved(t, d.db, tr.InfoHash).Paused {
		t.Error("the pause is not saved")
	}

	svc, _ = d.start(1)
	if got := state(t, svc, tr.InfoHash); got != engine.StatePaused {
		t.Errorf("state after the restart = %s, want %s", got, engine.StatePaused)
	}
	if err := svc.Pause(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	if err := svc.Resume(t.Context(), tr.InfoHash); err != nil {
		t.Fatal(err)
	}
	if got := state(t, svc, tr.InfoHash); got != engine.StateMetadata {
		t.Errorf("state after Resume = %s, want %s", got, engine.StateMetadata)
	}
}
