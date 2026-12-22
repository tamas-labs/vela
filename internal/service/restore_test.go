package service_test

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// daemon runs services on one store and download root, as the daemon does
// across restarts: each start gets a new, empty engine.
type daemon struct {
	t    *testing.T
	db   *sqlite.DB
	root string
	svc  *service.Service
	// opts are the options of each start, but the download root, the limit
	// and the poll interval.
	opts service.Options
	// wrap, if set, wraps the engine of each start.
	wrap func(*fake.Engine) engine.Engine
}

func newDaemon(t *testing.T) *daemon {
	t.Helper()
	d := &daemon{t: t, db: newStore(t), root: filepath.Join(t.TempDir(), "downloads")}
	mkdir(t, d.root)
	t.Cleanup(d.stop)
	return d
}

// start stops the running service, if any, and starts a new one with the
// given limit on a new engine.
func (d *daemon) start(limit int) (*service.Service, *fake.Engine) {
	d.t.Helper()
	d.stop()
	eng := fake.New()
	d.t.Cleanup(func() { _ = eng.Close() })
	opts := d.opts
	opts.DownloadDir, opts.MaxActiveDownloads, opts.PollInterval = d.root, limit, pollInterval
	var e engine.Engine = eng
	if d.wrap != nil {
		e = d.wrap(eng)
	}
	svc, err := service.New(d.t.Context(), e, d.db, opts)
	if err != nil {
		d.t.Fatalf("New() error = %v", err)
	}
	d.svc = svc
	return svc, eng
}

func (d *daemon) stop() {
	if d.svc == nil {
		return
	}
	if err := d.svc.Close(context.Background()); err != nil {
		d.t.Errorf("Close() error = %v", err)
	}
	d.svc = nil
}

// list returns the torrents the service reports, by hash, and their hashes
// in order.
func list(t *testing.T, svc *service.Service) (map[engine.InfoHash]service.Torrent, []engine.InfoHash) {
	t.Helper()
	ts, err := svc.List(t.Context())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	byHash := make(map[engine.InfoHash]service.Torrent, len(ts))
	order := make([]engine.InfoHash, len(ts))
	for i, tr := range ts {
		byHash[tr.InfoHash] = tr
		order[i] = tr.InfoHash
	}
	return byHash, order
}

// writeData writes size bytes to the file name under dir, as if the download
// had finished.
func writeData(t *testing.T, dir, name string, size int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreOrderPausedAndQueued(t *testing.T) {
	d := newDaemon(t)
	svc, _ := d.start(1)
	a := add(t, svc, "a")
	b := add(t, svc, "b")
	c := add(t, svc, "c")
	dd := add(t, svc, "d")
	tr, err := svc.Add(t.Context(), magnet("e"), "Filmek/2026", false)
	if err != nil {
		t.Fatal(err)
	}
	e := tr.InfoHash
	if err := svc.Pause(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	before, order := list(t, svc)

	svc, _ = d.start(1)
	after, restored := list(t, svc)
	if !slices.Equal(restored, order) {
		t.Errorf("order after the restart = %v, want %v", restored, order)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{
		a:  engine.StateMetadata,
		b:  engine.StateQueued,
		c:  engine.StatePaused,
		dd: engine.StateQueued,
		e:  engine.StateQueued,
	})
	for hash, was := range before {
		now := after[hash]
		if !now.AddedAt.Equal(was.AddedAt) || now.Dir != was.Dir || now.SavePath != was.SavePath || now.Name != was.Name {
			t.Errorf("%s after the restart: AddedAt %v, Dir %q, SavePath %q, Name %q; want %v, %q, %q, %q",
				hash, now.AddedAt, now.Dir, now.SavePath, now.Name, was.AddedAt, was.Dir, was.SavePath, was.Name)
		}
	}

	// The queue keeps its order and passes over the paused torrent.
	if err := svc.Pause(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{b: engine.StateMetadata, c: engine.StatePaused, dd: engine.StateQueued})
	if err := svc.Pause(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	wantStates(t, svc, map[engine.InfoHash]engine.State{c: engine.StatePaused, dd: engine.StateMetadata, e: engine.StateQueued})

	// The pauses hold across one more restart.
	svc, _ = d.start(1)
	wantStates(t, svc, map[engine.InfoHash]engine.State{
		a:  engine.StatePaused,
		b:  engine.StatePaused,
		c:  engine.StatePaused,
		dd: engine.StateMetadata,
		e:  engine.StateQueued,
	})
}

func TestRestoreFromMetainfo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon(t)
		svc, eng := d.start(10)
		data, hash := enginetest.Torrent("Debian.iso", 4096)
		if _, err := svc.Add(t.Context(), service.Source{Magnet: enginetest.Magnet(hash, "")}, "", false); err != nil {
			t.Fatal(err)
		}
		if err := eng.GotMetadata(hash, data); err != nil {
			t.Fatal(err)
		}
		nextPoll()
		if !saved(t, d.db, hash).HasMetaInfo {
			t.Fatal("metainfo not saved after the metadata arrived")
		}
		waiting := add(t, svc, "no metadata yet")

		svc, eng = d.start(10)
		// No peer gave the metadata this time: it came from the store.
		got, err := svc.Get(t.Context(), hash)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != engine.StateDownloading || got.Name != "Debian.iso" || got.Size != 4096 {
			t.Errorf("restored torrent = %s %q %d bytes, want %s %q 4096 bytes", got.State, got.Name, got.Size, engine.StateDownloading, "Debian.iso")
		}
		if mi, err := eng.MetaInfo(t.Context(), hash); err != nil || !bytes.Equal(mi, data) {
			t.Errorf("engine MetaInfo() = %d bytes, %v; want the saved %d bytes", len(mi), err, len(data))
		}
		// A magnet link without saved metainfo waits for it again.
		if got := state(t, svc, waiting); got != engine.StateMetadata {
			t.Errorf("restored magnet without metainfo: state %s, want %s", got, engine.StateMetadata)
		}
	})
}

func TestRestoreCompletedSeeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon(t)
		svc, eng := d.start(1)
		data, done := enginetest.Torrent("done.bin", 1000)
		if _, err := svc.Add(t.Context(), service.Source{Torrent: data}, "", false); err != nil {
			t.Fatal(err)
		}
		writeData(t, d.root, "done.bin", 1000)
		finish(t, eng, done)
		nextPoll()
		if saved(t, d.db, done).CompletedAt.IsZero() {
			t.Fatal("completion not saved after the download completed")
		}
		other := add(t, svc, "other")

		svc, _ = d.start(1)
		got, err := svc.Get(t.Context(), done)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != engine.StateSeeding || got.BytesCompleted != 1000 {
			t.Errorf("restored completed torrent = %s with %d bytes, want %s with 1000", got.State, got.BytesCompleted, engine.StateSeeding)
		}
		// Seeding takes no slot.
		if got := state(t, svc, other); got != engine.StateMetadata {
			t.Errorf("state of the other torrent = %s, want %s", got, engine.StateMetadata)
		}
	})
}

func TestRestoreCompletedFilesMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDaemon(t)
		svc, eng := d.start(1)
		data, done := enginetest.Torrent("gone.bin", 1000)
		if _, err := svc.Add(t.Context(), service.Source{Torrent: data}, "", false); err != nil {
			t.Fatal(err)
		}
		writeData(t, d.root, "gone.bin", 1000)
		finish(t, eng, done)
		nextPoll()
		if saved(t, d.db, done).CompletedAt.IsZero() {
			t.Fatal("completion not saved after the download completed")
		}
		other := add(t, svc, "other")
		d.stop()
		if err := os.Remove(filepath.Join(d.root, "gone.bin")); err != nil {
			t.Fatal(err)
		}

		svc, _ = d.start(1)
		got, err := svc.Get(t.Context(), done)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != engine.StateError || !strings.HasPrefix(got.Error, engine.ErrFilesMissing.Error()) || got.BytesCompleted != 0 {
			t.Errorf("restored torrent without its files = %s %q, %d bytes; want %s, %q, 0 bytes",
				got.State, got.Error, got.BytesCompleted, engine.StateError, engine.ErrFilesMissing)
		}
		if got := state(t, svc, other); got != engine.StateMetadata {
			t.Errorf("state of the other torrent = %s, want %s", got, engine.StateMetadata)
		}
		nextPoll()
		if saved := saved(t, d.db, done).LastError; saved != got.Error {
			t.Errorf("saved LastError = %q, want %q", saved, got.Error)
		}
	})
}

func TestRestoreBrokenRows(t *testing.T) {
	d := newDaemon(t)
	outside := t.TempDir()
	symlink(t, outside, filepath.Join(d.root, "link"))
	otherData, otherHash := enginetest.Torrent("other.bin", 1000)
	broken := map[string]store.Torrent{
		"damaged metainfo":    {InfoHash: enginetest.Hash("damaged"), Name: "damaged", MetaInfo: []byte("not a torrent")},
		"bad magnet link":     {InfoHash: enginetest.Hash("magnet"), Magnet: "magnet:?xt=urn:btih:xyz"},
		"path outside":        {InfoHash: enginetest.Hash("outside"), Magnet: magnet("outside").Magnet, SavePath: "../outside"},
		"symbolic link":       {InfoHash: enginetest.Hash("link"), Magnet: magnet("link").Magnet, SavePath: "link/sub"},
		"metainfo of another": {InfoHash: enginetest.Hash("another"), MetaInfo: otherData},
	}
	for _, name := range slices.Sorted(maps.Keys(broken)) {
		row := broken[name]
		row.AddedAt = time.Now().UTC()
		if _, err := d.db.CreateTorrent(t.Context(), row); err != nil {
			t.Fatalf("save %s: %v", name, err)
		}
		broken[name] = row
	}
	good := enginetest.Hash("good")
	if _, err := d.db.CreateTorrent(t.Context(), store.Torrent{InfoHash: good, Magnet: magnet("good").Magnet, AddedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	svc, eng := d.start(1)
	// The good torrent after them starts, as broken ones take no slot.
	if got := state(t, svc, good); got != engine.StateMetadata {
		t.Errorf("state of the good torrent = %s, want %s", got, engine.StateMetadata)
	}
	all, _ := list(t, svc)
	if len(all) != len(broken)+1 {
		t.Errorf("List() = %d torrents, want %d", len(all), len(broken)+1)
	}
	if _, err := eng.Get(t.Context(), otherHash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("engine Get() of the torrent of the other metainfo error = %v, want ErrNotFound", err)
	}
	for name, row := range broken {
		t.Run(name, func(t *testing.T) {
			hash := row.InfoHash
			got, err := svc.Get(t.Context(), hash)
			if err != nil {
				t.Fatalf("Get() error = %v", err)
			}
			if got.State != engine.StateError || !strings.HasPrefix(got.Error, service.ErrNotRestored.Error()) {
				t.Errorf("Get() = %s %q, want %s and an error that starts with %q", got.State, got.Error, engine.StateError, service.ErrNotRestored)
			}
			if !got.AddedAt.Equal(row.AddedAt) || got.Name != row.Name {
				t.Errorf("Get() AddedAt, Name = %v, %q; want the saved %v, %q", got.AddedAt, got.Name, row.AddedAt, row.Name)
			}
			if tr := all[hash]; tr.State != engine.StateError || tr.Error != got.Error {
				t.Errorf("List() has it as %s %q, want as Get() does", tr.State, tr.Error)
			}
			if saved := saved(t, d.db, hash); saved.LastError != got.Error {
				t.Errorf("saved LastError = %q, want %q", saved.LastError, got.Error)
			}
			if err := svc.Pause(t.Context(), hash); !errors.Is(err, service.ErrNotRestored) {
				t.Errorf("Pause() error = %v, want ErrNotRestored", err)
			}
			if err := svc.Resume(t.Context(), hash); !errors.Is(err, service.ErrNotRestored) {
				t.Errorf("Resume() error = %v, want ErrNotRestored", err)
			}
			if err := svc.Redownload(t.Context(), hash); !errors.Is(err, service.ErrNotRestored) {
				t.Errorf("Redownload() error = %v, want ErrNotRestored", err)
			}
		})
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Errorf("the directory behind the symbolic link has %d entries, %v; want it untouched", len(entries), err)
	}

	// Remove works and deletes the row.
	hash := broken["damaged metainfo"].InfoHash
	if err := svc.Remove(t.Context(), hash, true); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}
	if _, err := svc.Get(t.Context(), hash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Get() after Remove() error = %v, want ErrNotFound", err)
	}
	if _, err := d.db.GetTorrent(t.Context(), hash); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetTorrent() after Remove() error = %v, want ErrNotFound", err)
	}
}

// listFailingStore is a store whose ListTorrents fails.
type listFailingStore struct{ store.Store }

func (listFailingStore) ListTorrents(context.Context) ([]store.Torrent, error) {
	return nil, errInjected
}

func TestRestoreStoreFailure(t *testing.T) {
	root := t.TempDir()
	_, err := service.New(t.Context(), fake.New(), listFailingStore{newStore(t)}, service.Options{DownloadDir: root, MaxActiveDownloads: 1})
	if !errors.Is(err, errInjected) {
		t.Errorf("New() error = %v, want the store's error", err)
	}
}
