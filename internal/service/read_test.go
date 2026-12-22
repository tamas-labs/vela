package service_test

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// get returns the torrent the service reports.
func get(t *testing.T, svc *service.Service, hash engine.InfoHash) service.Torrent {
	t.Helper()
	tr, err := svc.Get(t.Context(), hash)
	if err != nil {
		t.Fatalf("Get(%s) error = %v", hash, err)
	}
	return tr
}

// TestReportedFields checks what the service adds to the engine's status:
// the place in the order, the user's pause and the completion time, also
// after a restart.
func TestReportedFields(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon(t)
		svc, eng := d.start(20)
		a := add(t, svc, "a")
		b := add(t, svc, "b")
		data, c := enginetest.Torrent("c.bin", 1000)
		if _, err := svc.Add(t.Context(), service.Source{Torrent: data}, "", false); err != nil {
			t.Fatal(err)
		}
		for i, hash := range []engine.InfoHash{a, b, c} {
			tr := get(t, svc, hash)
			if want := int64(i + 1); tr.QueuePos != want || tr.Paused || !tr.CompletedAt.IsZero() {
				t.Errorf("torrent %d: QueuePos, Paused, CompletedAt = %d, %v, %v; want %d, false, zero", i, tr.QueuePos, tr.Paused, tr.CompletedAt, want)
			}
		}

		// Paused by the user, and then stopped by an error: both show.
		if err := svc.Pause(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		if tr := get(t, svc, b); tr.State != engine.StatePaused || !tr.Paused {
			t.Errorf("paused torrent: State, Paused = %s, %v; want %s, true", tr.State, tr.Paused, engine.StatePaused)
		}
		if err := eng.Update(b, func(st *engine.Status) { st.State, st.Error = engine.StateError, "disk full" }); err != nil {
			t.Fatal(err)
		}
		if tr := get(t, svc, b); tr.State != engine.StateError || !tr.Paused || tr.Error != "disk full" {
			t.Errorf("paused torrent with an error: State, Paused, Error = %s, %v, %q; want %s, true, %q", tr.State, tr.Paused, tr.Error, engine.StateError, "disk full")
		}

		// The completion time is the saved one, in UTC.
		writeData(t, d.root, "c.bin", 1000)
		finish(t, eng, c)
		nextPoll()
		completed := get(t, svc, c).CompletedAt
		if completed.IsZero() || completed.Location() != time.UTC {
			t.Fatalf("CompletedAt = %v, want a time in UTC", completed)
		}
		if at := saved(t, d.db, c).CompletedAt; !at.Equal(completed) {
			t.Errorf("CompletedAt = %v, saved %v; want the same", completed, at)
		}

		svc, _ = d.start(20)
		if tr := get(t, svc, c); !tr.CompletedAt.Equal(completed) || tr.QueuePos != 3 {
			t.Errorf("after a restart: CompletedAt, QueuePos = %v, %d; want %v, 3", tr.CompletedAt, tr.QueuePos, completed)
		}
		if tr := get(t, svc, b); !tr.Paused || tr.QueuePos != 2 {
			t.Errorf("after a restart: Paused, QueuePos = %v, %d; want true, 2", tr.Paused, tr.QueuePos)
		}
	})
}

// TestListInQueueOrder checks that List follows the saved order, with the
// gap a removal leaves and with a torrent that could not be restored, not
// the order of the engine nor the time the torrents were added.
func TestListInQueueOrder(t *testing.T) {
	d := newDaemon(t)
	// Saved in this order, but each added earlier than the one before.
	now := time.Now().UTC()
	rows := []store.Torrent{
		{InfoHash: enginetest.Hash("first"), Magnet: magnet("first").Magnet, AddedAt: now},
		{InfoHash: enginetest.Hash("broken"), Name: "broken", Magnet: "magnet:?xt=urn:btih:xyz", AddedAt: now.Add(-time.Hour)},
		{InfoHash: enginetest.Hash("removed"), Magnet: magnet("removed").Magnet, AddedAt: now.Add(-2 * time.Hour)},
		{InfoHash: enginetest.Hash("last"), Magnet: magnet("last").Magnet, AddedAt: now.Add(-3 * time.Hour)},
	}
	for _, row := range rows {
		if _, err := d.db.CreateTorrent(t.Context(), row); err != nil {
			t.Fatal(err)
		}
	}
	svc, _ := d.start(1)
	if err := svc.Remove(t.Context(), rows[2].InfoHash, false); err != nil {
		t.Fatal(err)
	}
	added := add(t, svc, "added")

	ts, err := svc.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	type place struct {
		hash  engine.InfoHash
		pos   int64
		state engine.State
	}
	got := make([]place, len(ts))
	for i, tr := range ts {
		got[i] = place{tr.InfoHash, tr.QueuePos, tr.State}
	}
	want := []place{
		{rows[0].InfoHash, 1, engine.StateMetadata},
		{rows[1].InfoHash, 2, engine.StateError},
		{rows[3].InfoHash, 4, engine.StateQueued},
		{added, 5, engine.StateQueued},
	}
	if !slices.Equal(got, want) {
		t.Errorf("List() =\n%v\nwant\n%v", got, want)
	}
}

func TestFiles(t *testing.T) {
	d := newDaemon(t)
	broken := enginetest.Hash("broken")
	if _, err := d.db.CreateTorrent(t.Context(), store.Torrent{InfoHash: broken, Magnet: "magnet:?xt=urn:btih:xyz", AddedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	svc, eng := d.start(20)
	files := func(t *testing.T, hash engine.InfoHash) []engine.File {
		t.Helper()
		list, err := svc.Files(t.Context(), hash)
		if err != nil {
			t.Fatalf("Files(%s) error = %v", hash, err)
		}
		return list
	}

	if _, err := svc.Files(t.Context(), enginetest.Hash("unknown")); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Files() of an unknown torrent error = %v, want ErrNotFound", err)
	}
	if got := files(t, broken); len(got) != 0 {
		t.Errorf("Files() of a torrent not restored = %+v, want none", got)
	}
	if got := files(t, add(t, svc, "magnet")); len(got) != 0 {
		t.Errorf("Files() of a magnet link without metadata = %+v, want none", got)
	}

	data, hash := enginetest.MultiFileTorrent("dir",
		enginetest.TorrentFile{Path: "a.txt", Size: 300},
		enginetest.TorrentFile{Path: "sub/b.txt", Size: 700},
	)
	if _, err := svc.Add(t.Context(), service.Source{Torrent: data}, "Music", false); err != nil {
		t.Fatal(err)
	}
	if err := eng.Update(hash, func(st *engine.Status) { st.BytesCompleted = 500 }); err != nil {
		t.Fatal(err)
	}
	want := []engine.File{
		{Path: "dir/a.txt", Size: 300, BytesCompleted: 300, Selected: true},
		{Path: "dir/sub/b.txt", Size: 700, BytesCompleted: 200, Selected: true},
	}
	if got := files(t, hash); !slices.Equal(got, want) {
		t.Errorf("Files() = %+v, want %+v", got, want)
	}
}
