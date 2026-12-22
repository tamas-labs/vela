package anacrolix

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// daemon is the engine, the store and the service together, as cmd/vela
// wires them, so that a test can stop and start them like the daemon.
type daemon struct {
	t    *testing.T
	opts Options
	db   *sqlite.DB
	eng  *Engine
	svc  *service.Service
}

// newDaemon opens the store in the DataDir of opts; start starts the rest.
func newDaemon(t *testing.T, opts Options) *daemon {
	t.Helper()
	for _, dir := range []string{opts.DataDir, opts.DownloadDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sqlite.Open(t.Context(), filepath.Join(opts.DataDir, sqlite.FileName), nil)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	d := &daemon{t: t, opts: opts, db: db}
	t.Cleanup(func() {
		d.stop()
		if err := db.Close(); err != nil {
			t.Errorf("close the store: %v", err)
		}
	})
	return d
}

// start starts the engine and the service, which restores the saved
// torrents.
func (d *daemon) start() {
	d.t.Helper()
	eng, err := New(context.Background(), d.opts)
	if err != nil {
		d.t.Fatalf("New() error = %v", err)
	}
	svc, err := service.New(d.t.Context(), eng, d.db, service.Options{
		DownloadDir:        d.opts.DownloadDir,
		MaxActiveDownloads: 2,
		PollInterval:       50 * time.Millisecond,
	})
	if err != nil {
		_ = eng.Close()
		d.t.Fatalf("service.New() error = %v", err)
	}
	d.eng, d.svc = eng, svc
}

// stop stops the service and the engine, in the daemon's order.
func (d *daemon) stop() {
	if d.svc == nil {
		return
	}
	if err := d.svc.Close(context.Background()); err != nil {
		d.t.Errorf("service Close() error = %v", err)
	}
	if err := d.eng.Close(); err != nil {
		d.t.Errorf("engine Close() error = %v", err)
	}
	d.eng, d.svc = nil, nil
}

// get returns the status the service reports.
func (d *daemon) get(hash engine.InfoHash) service.Torrent {
	d.t.Helper()
	tr, err := d.svc.Get(d.t.Context(), hash)
	if err != nil {
		d.t.Fatalf("Get(%s) error = %v", hash, err)
	}
	return tr
}

// waitSaved waits until the stored torrent satisfies ok.
func (d *daemon) waitSaved(hash engine.InfoHash, what string, ok func(store.Torrent) bool, deadline time.Time) {
	d.t.Helper()
	for {
		tr, err := d.db.GetTorrent(d.t.Context(), hash)
		if err != nil {
			d.t.Fatalf("GetTorrent(%s) error = %v", hash, err)
		}
		if ok(tr) {
			return
		}
		if time.Now().After(deadline) {
			d.t.Fatalf("stored torrent %s has no %s in time", hash, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRestore downloads a torrent from a magnet link through the service and
// restarts the daemon: the torrent seeds at once from the saved metainfo,
// with no DHT, no tracker and no peer, and does not download a byte again
// although the seeder is there. After one of its files is deleted, the next
// start stops it with an error and the other torrent still runs.
func TestRestore(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(downloadTimeout)
	const size = 10<<20 + 123
	tt := seedTestTorrent(t, 0)

	opts := testOptions(t)
	d := newDaemon(t, opts)
	d.start()
	tr, err := d.svc.Add(t.Context(), service.Source{Magnet: enginetest.Magnet(tt.hash, "")}, "Music", false)
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if tr.State != engine.StateMetadata {
		t.Fatalf("state after Add() = %s, want %s", tr.State, engine.StateMetadata)
	}
	// Another torrent that never finds a peer: it waits for its metadata.
	other, err := d.svc.Add(t.Context(), service.Source{Magnet: enginetest.Magnet(enginetest.Hash(t.Name()), "other")}, "", false)
	if err != nil {
		t.Fatalf("Add() of the other torrent error = %v", err)
	}
	tt.connect(t, d.eng)
	waitState(t, d.eng, tt.hash, engine.StateSeeding, deadline)
	d.waitSaved(tt.hash, "metainfo", func(tr store.Torrent) bool { return tr.HasMetaInfo }, deadline)
	d.waitSaved(tt.hash, "completion time", func(tr store.Torrent) bool { return !tr.CompletedAt.IsZero() }, deadline)
	savePath := filepath.Join(opts.DownloadDir, "Music")
	for got := tree(t, savePath); !maps.Equal(got, tt.files); got = tree(t, savePath) {
		if time.Now().After(deadline) {
			t.Fatalf("files under the save path = %v, want %v", got, tt.files)
		}
		time.Sleep(20 * time.Millisecond)
	}
	d.stop()

	t.Run("restart", func(t *testing.T) {
		d.start()
		// At once: the piece completion database says every piece is there.
		got := d.get(tt.hash)
		if got.State != engine.StateSeeding || got.BytesCompleted != size || got.Name != "Album" || got.Dir != "Music" {
			t.Errorf("restored torrent = %s, %d of %d bytes, name %q, dir %q; want %s, every byte, Album, Music",
				got.State, got.BytesCompleted, got.Size, got.Name, got.Dir, engine.StateSeeding)
		}
		if !got.AddedAt.Equal(tr.AddedAt) {
			t.Errorf("AddedAt = %v, want the first %v", got.AddedAt, tr.AddedAt)
		}
		if got := d.get(other.InfoHash).State; got != engine.StateMetadata {
			t.Errorf("state of the other torrent = %s, want %s", got, engine.StateMetadata)
		}

		// With the seeder connected, still nothing is downloaded.
		tt.connect(t, d.eng)
		base := settle(t, tt.hash, d.eng, tt.seeder, deadline)
		if base.down != 0 {
			t.Fatalf("downloaded %d bytes after the restart, want 0", base.down)
		}
		assertQuiet(t, tt.hash, d.eng, tt.seeder, base)
		if got := d.get(tt.hash).State; got != engine.StateSeeding {
			t.Errorf("state after the quiet period = %s, want %s", got, engine.StateSeeding)
		}
		if got := tree(t, savePath); !maps.Equal(got, tt.files) {
			t.Errorf("files after the restart = %v, want %v", got, tt.files)
		}
		d.stop()
	})

	t.Run("files deleted", func(t *testing.T) {
		if err := os.Remove(filepath.Join(savePath, "Album", "a.bin")); err != nil {
			t.Fatal(err)
		}
		d.start()
		got := d.get(tt.hash)
		if got.State != engine.StateError || !strings.HasPrefix(got.Error, engine.ErrFilesMissing.Error()) || !strings.Contains(got.Error, "Album/a.bin") {
			t.Errorf("restored torrent without a file = %s %q, want %s and an error that names Album/a.bin", got.State, got.Error, engine.StateError)
		}
		if got := d.get(other.InfoHash).State; got != engine.StateMetadata {
			t.Errorf("state of the other torrent = %s, want %s", got, engine.StateMetadata)
		}

		// Not downloaded again, though the seeder is there.
		tt.connect(t, d.eng)
		base := settle(t, tt.hash, d.eng, tt.seeder, deadline)
		if base.down != 0 {
			t.Fatalf("downloaded %d bytes of the deleted file, want 0", base.down)
		}
		assertQuiet(t, tt.hash, d.eng, tt.seeder, base)
		if _, err := os.Stat(filepath.Join(savePath, "Album", "a.bin")); !os.IsNotExist(err) {
			t.Errorf("the deleted file is back: %v", err)
		}
		if got := d.get(tt.hash).State; got != engine.StateError {
			t.Errorf("state after the quiet period = %s, want %s", got, engine.StateError)
		}
		d.waitSaved(tt.hash, "last error", func(saved store.Torrent) bool { return saved.LastError == got.Error }, deadline)
		d.stop()
	})

	t.Run("removal pending", func(t *testing.T) {
		// As if the daemon was killed while Remove(deleteFiles) ran: the
		// removal is saved, the torrent and its files are still there.
		if err := d.db.SetRemoving(t.Context(), tt.hash, true, true); err != nil {
			t.Fatal(err)
		}
		d.start()
		if _, err := d.svc.Get(t.Context(), tt.hash); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("Get() of the removed torrent error = %v, want ErrNotFound", err)
		}
		if _, err := d.eng.Get(t.Context(), tt.hash); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("engine Get() of the removed torrent error = %v, want ErrNotFound", err)
		}
		if _, err := d.db.GetTorrent(t.Context(), tt.hash); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("GetTorrent() of the removed torrent error = %v, want ErrNotFound", err)
		}
		if got := tree(t, savePath); len(got) != 0 {
			t.Errorf("files under the save path after the removal = %v, want none", got)
		}
		if got := d.get(other.InfoHash).State; got != engine.StateMetadata {
			t.Errorf("state of the other torrent = %s, want %s", got, engine.StateMetadata)
		}
		d.stop()
	})
}

// TestRestoreDamagedCompletion: after a power cut that left the piece
// completion database unreadable, the daemon still starts. It logs a
// warning, sets the database aside, hashes the files again and seeds the
// complete torrent without downloading a byte.
func TestRestoreDamagedCompletion(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(downloadTimeout)
	const size = 10<<20 + 123
	tt := seedTestTorrent(t, 0)

	opts := testOptions(t)
	var logs syncBuffer
	opts.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	d := newDaemon(t, opts)
	d.start()
	if _, err := d.svc.Add(t.Context(), service.Source{Torrent: tt.data}, "Music", false); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	tt.connect(t, d.eng)
	waitState(t, d.eng, tt.hash, engine.StateSeeding, deadline)
	d.waitSaved(tt.hash, "completion time", func(tr store.Torrent) bool { return !tr.CompletedAt.IsZero() }, deadline)
	d.stop()

	// What a power cut under NoSync can leave: pages that never reached the
	// disk read as zeros.
	path := filepath.Join(opts.DataDir, completionFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	clear(data[2*4096:])
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	d.start()
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "piece completion database is damaged") {
		t.Errorf("logs = %q, want a warning about the damaged database", out)
	}
	if _, err := os.Stat(path + damagedSuffix); err != nil {
		t.Errorf("the damaged database is not set aside: %v", err)
	}
	// The files are hashed again; the seeder is not connected yet, so only
	// the files on disk can make it complete.
	st := waitState(t, d.eng, tt.hash, engine.StateSeeding, deadline)
	if st.BytesCompleted != size {
		t.Errorf("BytesCompleted after the check = %d, want %d", st.BytesCompleted, size)
	}
	tt.connect(t, d.eng)
	base := settle(t, tt.hash, d.eng, tt.seeder, deadline)
	if base.down != 0 {
		t.Fatalf("downloaded %d bytes after the check, want 0", base.down)
	}
	if !pieceRecorded(t, d.eng, tt.hash) {
		t.Error("the new piece completion database does not know the checked pieces")
	}
	d.stop()
}
