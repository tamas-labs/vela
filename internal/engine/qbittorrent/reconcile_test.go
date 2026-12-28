package qbittorrent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// daemon runs the engine with the service and the store, as the daemon does
// across restarts, while the qBittorrent in memory goes on.
type daemon struct {
	t    *testing.T
	f    *fakeQBT
	opts Options
	db   *sqlite.DB
	root string
	logs *syncBuffer // of the last start

	svc *service.Service
	eng *Engine
}

// syncBuffer is a buffer that can be read while the daemon logs to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newDaemon(t *testing.T) *daemon {
	t.Helper()
	f, opts := newFake(t)
	d := newDaemonWith(t, opts)
	d.f = f
	return d
}

// newDaemonWith is a daemon on the qBittorrent of opts.
func newDaemonWith(t *testing.T, opts Options) *daemon {
	t.Helper()
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), sqlite.FileName), nil)
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{t: t, opts: opts, db: db, root: t.TempDir()}
	t.Cleanup(func() {
		d.stop()
		_ = db.Close()
	})
	return d
}

// start starts vela, again if it runs, with a limit of active downloads.
func (d *daemon) start(limit int) *service.Service {
	d.t.Helper()
	d.stop()
	d.logs = &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(d.logs, nil))
	opts := d.opts
	opts.Logger = logger
	eng, err := New(d.t.Context(), opts)
	if err != nil {
		d.t.Fatalf("New error = %v", err)
	}
	svc, err := service.New(d.t.Context(), eng, d.db, service.Options{
		DownloadDir: d.root, MaxActiveDownloads: limit, PollInterval: 5 * time.Millisecond, Logger: logger,
	})
	if err != nil {
		_ = eng.Close()
		d.t.Fatalf("service.New error = %v", err)
	}
	d.eng, d.svc = eng, svc
	return svc
}

func (d *daemon) stop() {
	if d.svc == nil {
		return
	}
	if err := d.svc.Close(context.Background()); err != nil {
		d.t.Errorf("service Close error = %v", err)
	}
	_ = d.eng.Close()
	d.svc = nil
}

// add adds a .torrent file under dir.
func (d *daemon) add(data []byte, dir string, paused bool) {
	d.t.Helper()
	if _, err := d.svc.Add(d.t.Context(), service.Source{Torrent: data}, dir, paused); err != nil {
		d.t.Fatalf("Add error = %v", err)
	}
}

// wait polls the torrent until ok accepts it.
func (d *daemon) wait(hash engine.InfoHash, what string, ok func(service.Torrent) bool) service.Torrent {
	d.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		tr, err := d.svc.Get(d.t.Context(), hash)
		if err != nil {
			d.t.Fatalf("Get error = %v", err)
		}
		if ok(tr) {
			return tr
		}
		if time.Now().After(deadline) {
			d.t.Fatalf("the torrent is not %s in time: %+v\n%s", what, tr, d.logs)
		}
	}
}

func (d *daemon) waitState(hash engine.InfoHash, state engine.State) service.Torrent {
	d.t.Helper()
	return d.wait(hash, string(state), func(tr service.Torrent) bool { return tr.State == state })
}

// row returns the saved torrent.
func (d *daemon) row(hash engine.InfoHash) store.Torrent {
	d.t.Helper()
	row, err := d.db.GetTorrent(d.t.Context(), hash)
	if err != nil {
		d.t.Fatalf("GetTorrent error = %v", err)
	}
	return row
}

// order returns the torrents in the order of the service.
func (d *daemon) order() []engine.InfoHash {
	d.t.Helper()
	list, err := d.svc.List(d.t.Context())
	if err != nil {
		d.t.Fatal(err)
	}
	var order []engine.InfoHash
	for _, tr := range list {
		order = append(order, tr.InfoHash)
	}
	return order
}

// wantLog checks that the log of the last start has a line with every part.
func (d *daemon) wantLog(parts ...string) {
	d.t.Helper()
	for line := range strings.SplitSeq(d.logs.String(), "\n") {
		if !slices.ContainsFunc(parts, func(part string) bool { return !strings.Contains(line, part) }) {
			return
		}
	}
	d.t.Errorf("no line of the log has %q:\n%s", parts, d.logs)
}

// saved writes the file of a single-file torrent, as if it was downloaded.
func (d *daemon) saved(name string, size int) string {
	d.t.Helper()
	file := filepath.Join(d.root, name)
	if err := os.WriteFile(file, slices.Repeat([]byte{1}, size), 0o600); err != nil {
		d.t.Fatal(err)
	}
	return file
}

// stoppedByHash returns whether each torrent is stopped in qBittorrent.
func (f *fakeQBT) stoppedByHash() map[string]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	stopped := map[string]bool{}
	for _, t := range f.torrents {
		stopped[t.v1] = t.stopped
	}
	return stopped
}

// library is a torrent in each state, on a daemon that runs with one download
// slot.
type library struct {
	seeding, running, paused, queued, magnet engine.InfoHash
}

func (l library) order() []engine.InfoHash {
	return []engine.InfoHash{l.seeding, l.running, l.paused, l.queued, l.magnet}
}

func (l library) want() map[engine.InfoHash]engine.State {
	return map[engine.InfoHash]engine.State{
		l.seeding: engine.StateSeeding, l.running: engine.StateDownloading, l.paused: engine.StatePaused,
		l.queued: engine.StateQueued, l.magnet: engine.StateQueued,
	}
}

func fillLibrary(d *daemon) library {
	var l library
	d.start(1)
	d.saved("seeding.bin", 1000)
	for _, tt := range []struct {
		name string
		hash *engine.InfoHash
	}{{"seeding.bin", &l.seeding}, {"running.bin", &l.running}, {"paused.bin", &l.paused}, {"queued.bin", &l.queued}} {
		var data []byte
		data, *tt.hash = enginetest.Torrent(tt.name, 1000)
		d.add(data, "", tt.name == "paused.bin")
		if tt.hash == &l.seeding {
			d.wait(l.seeding, "seeding", func(tr service.Torrent) bool {
				return !tr.CompletedAt.IsZero() && tr.State == engine.StateSeeding
			})
		}
	}
	l.magnet = enginetest.Hash("magnet")
	if _, err := d.svc.Add(d.t.Context(), service.Source{Magnet: enginetest.Magnet(l.magnet, "magnet")}, "", false); err != nil {
		d.t.Fatal(err)
	}
	for hash, state := range l.want() {
		d.waitState(hash, state)
	}
	return l
}

// check checks that every torrent is back in its state and its place, and
// runs in qBittorrent only if it should.
func (l library) check(d *daemon) {
	d.t.Helper()
	for hash, state := range l.want() {
		d.waitState(hash, state)
	}
	if order := d.order(); !slices.Equal(order, l.order()) {
		d.t.Errorf("order = %v, want %v", order, l.order())
	}
	want := map[string]bool{
		l.seeding.String(): false, l.running.String(): false, l.paused.String(): true,
		l.queued.String(): true, l.magnet.String(): true,
	}
	if got := d.f.stoppedByHash(); !maps.Equal(got, want) {
		d.t.Errorf("stopped in qbittorrent = %v, want %v", got, want)
	}
}

// TestReconcileKept restarts vela while qBittorrent keeps its torrents: they
// are taken over, with the pause and the queue as vela saved them.
func TestReconcileKept(t *testing.T) {
	d := newDaemon(t)
	l := fillLibrary(d)
	d.stop()
	// In the meantime they were started and stopped in the WebUI.
	d.f.mu.Lock()
	for _, ft := range d.f.torrents {
		ft.stopped = !ft.stopped
	}
	d.f.mu.Unlock()
	d.f.takeCalls()

	d.start(1)
	l.check(d)
	calls := d.f.takeCalls()
	for _, method := range []string{"torrents/add", "torrents/recheck", "torrents/delete"} {
		if slices.Contains(calls, method) {
			t.Errorf("the restart called %s", method)
		}
	}
	d.wantLog("torrents reconciled", "kept=5", "added=0", "misplaced=0", "stopped=0", "without_tag=0")
}

// TestReconcileLost restarts vela on a qBittorrent that lost its profile:
// every torrent is added again, and the complete one is not downloaded.
func TestReconcileLost(t *testing.T) {
	d := newDaemon(t)
	l := fillLibrary(d)
	d.stop()
	d.f.mu.Lock()
	d.f.torrents = nil
	d.f.mu.Unlock()

	d.start(1)
	l.check(d)
	d.wantLog("torrents reconciled", "kept=0", "added=5", "misplaced=0", "stopped=0", "without_tag=0")
}

// TestReconcileUnknown has torrents in qBittorrent that vela does not have:
// one with its tag is stopped, one without it is left alone, also if vela has
// the same torrent saved.
func TestReconcileUnknown(t *testing.T) {
	d := newDaemon(t)
	d.start(10)
	orphan, orphanHash := enginetest.Torrent("orphan.bin", 1000)
	foreign, foreignHash := enginetest.Torrent("foreign.bin", 1000)
	both, bothHash := enginetest.Torrent("both.bin", 1000)
	for _, data := range [][]byte{orphan, foreign, both} {
		d.add(data, "", false)
	}
	d.stop()
	for _, hash := range []engine.InfoHash{orphanHash, foreignHash} {
		if err := d.db.DeleteTorrent(t.Context(), hash); err != nil {
			t.Fatal(err)
		}
	}
	for _, hash := range []engine.InfoHash{foreignHash, bothHash} {
		d.f.change(t, hash, func(ft *fakeTorrent) { ft.tags = "other" })
	}

	d.start(10)
	want := map[string]bool{orphanHash.String(): true, foreignHash.String(): false, bothHash.String(): false}
	if got := d.f.stoppedByHash(); !maps.Equal(got, want) {
		t.Errorf("stopped in qbittorrent = %v, want %v", got, want)
	}
	if order := d.order(); !slices.Equal(order, []engine.InfoHash{bothHash}) {
		t.Errorf("torrents = %v, want only the saved one", order)
	}
	if tr := d.waitState(bothHash, engine.StateError); !strings.HasPrefix(tr.Error, service.ErrNotRestored.Error()) {
		t.Errorf("Error = %q, want ErrNotRestored", tr.Error)
	}
	d.wantLog("has the tag of vela, but vela does not have it", orphanHash.String())
	d.wantLog("torrents reconciled", "kept=0", "added=0", "stopped=1", "without_tag=1")

	// Added by the user again, the stopped one goes on.
	d.add(orphan, "", false)
	d.waitState(orphanHash, engine.StateDownloading)
	if d.f.stoppedByHash()[orphanHash.String()] || d.f.count() != 3 {
		t.Error("the torrent is not taken over when it is added again")
	}
}

// TestReconcileMisplaced has a torrent that qBittorrent saves in another
// directory: it is stopped with an error, does not hold up the queue, and
// its files are not deleted. Once the location is set back, it goes on.
func TestReconcileMisplaced(t *testing.T) {
	d := newDaemon(t)
	d.start(1)
	moved, movedHash := enginetest.Torrent("moved.bin", 1000)
	next, nextHash := enginetest.Torrent("next.bin", 1000)
	d.add(moved, "", false)
	d.add(next, "", false)
	d.stop()
	elsewhere := t.TempDir()
	d.f.change(t, movedHash, func(ft *fakeTorrent) { ft.savePath = elsewhere })

	d.start(1)
	d.waitState(nextHash, engine.StateDownloading)
	misplaced := func() {
		t.Helper()
		tr := d.waitState(movedHash, engine.StateError)
		if !strings.Contains(tr.Error, elsewhere) || !strings.Contains(tr.Error, d.root) {
			t.Errorf("Error = %q, want both directories", tr.Error)
		}
		if !d.f.stoppedByHash()[movedHash.String()] {
			t.Error("the misplaced torrent runs in qbittorrent")
		}
	}
	misplaced()
	d.wantLog("torrents reconciled", "kept=1", "added=0", "misplaced=1")

	// Neither gets it going in the wrong place.
	if err := d.eng.Verify(t.Context(), movedHash); err == nil {
		t.Error("Verify of a misplaced torrent: no error")
	}
	if err := d.eng.Resume(t.Context(), movedHash); err != nil {
		t.Errorf("Resume error = %v", err)
	}
	misplaced()

	d.f.change(t, movedHash, func(ft *fakeTorrent) { ft.savePath = d.root + "/" })
	if err := d.eng.Resume(t.Context(), movedHash); err != nil {
		t.Errorf("Resume in the right place: error = %v", err)
	}
	d.waitState(movedHash, engine.StateDownloading)

	d.f.change(t, movedHash, func(ft *fakeTorrent) { ft.savePath = elsewhere })
	file := filepath.Join(elsewhere, "moved.bin")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.svc.Remove(t.Context(), movedHash, true); err != nil {
		t.Errorf("Remove error = %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the file outside the save directory of vela: %v, want it kept", err)
	}
	if d.f.count() != 1 {
		t.Error("the removed torrent is still in qbittorrent")
	}
}

// TestReconcileFilesMissing has a completed torrent whose files are gone: it
// is not started, as qBittorrent would download it again.
func TestReconcileFilesMissing(t *testing.T) {
	d := newDaemon(t)
	d.start(1)
	file := d.saved("gone.bin", 1000)
	data, hash := enginetest.Torrent("gone.bin", 1000)
	d.add(data, "", false)
	d.wait(hash, "completed", func(tr service.Torrent) bool { return !tr.CompletedAt.IsZero() })
	d.stop()
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	d.f.change(t, hash, func(ft *fakeTorrent) { ft.broken = "missingFiles" })
	d.f.takeCalls()

	d.start(1)
	if tr := d.waitState(hash, engine.StateError); !strings.HasPrefix(tr.Error, engine.ErrFilesMissing.Error()) {
		t.Errorf("Error = %q, want ErrFilesMissing", tr.Error)
	}
	if calls := d.f.takeCalls(); slices.Contains(calls, "torrents/start") {
		t.Errorf("calls = %v, want the torrent not started", calls)
	}
}

// TestReconcileUploaded checks that the uploads of the earlier runs are not
// counted twice, and that those while vela did not run are counted.
func TestReconcileUploaded(t *testing.T) {
	d := newDaemon(t)
	d.start(1)
	data, hash := enginetest.Torrent("uploaded.bin", 1000)
	d.add(data, "", false)
	uploaded := func(want int64) {
		t.Helper()
		d.wait(hash, "at the count", func(tr service.Torrent) bool { return tr.UploadedBytes >= want })
		time.Sleep(50 * time.Millisecond)
		if tr, err := d.svc.Get(t.Context(), hash); err != nil || tr.UploadedBytes != want {
			t.Errorf("UploadedBytes = %d, %v; want %d", tr.UploadedBytes, err, want)
		}
	}
	uploaded(5000)
	d.start(1)
	uploaded(5000)
	d.stop()
	d.f.change(t, hash, func(ft *fakeTorrent) { ft.uploaded = 300 })
	time.Sleep(2 * d.f.lag)
	d.start(1)
	uploaded(5300)
}

// TestReconcileSelection checks that the skipped files are those vela saved.
func TestReconcileSelection(t *testing.T) {
	d := newDaemon(t)
	d.start(1)
	data, hash := enginetest.MultiFileTorrent("dir", enginetest.TorrentFile{Path: "a", Size: 10}, enginetest.TorrentFile{Path: "b", Size: 30})
	d.add(data, "", false)
	if err := d.svc.SetFileSelection(t.Context(), hash, []int{0}); err != nil {
		t.Fatal(err)
	}
	d.stop()
	d.f.change(t, hash, func(ft *fakeTorrent) { ft.files[0].Priority, ft.files[1].Priority = 0, 1 })
	d.start(1)
	d.wait(hash, "10 bytes", func(tr service.Torrent) bool { return tr.Size == 10 })
	d.f.change(t, hash, func(ft *fakeTorrent) {
		if ft.files[0].Priority != 1 || ft.files[1].Priority != 0 {
			t.Errorf("priorities = %d, %d; want 1, 0", ft.files[0].Priority, ft.files[1].Priority)
		}
	})
}

// TestReconcileHybrid takes over a torrent whose ID is not its v1 hash.
func TestReconcileHybrid(t *testing.T) {
	d := newDaemon(t)
	d.start(1)
	data, hash := enginetest.Torrent("hybrid.bin", 1000)
	d.add(data, "", false)
	d.stop()
	id := enginetest.Hash("v2")
	d.f.change(t, hash, func(ft *fakeTorrent) { ft.id = id.String() })
	d.f.takeCalls()
	d.start(1)
	d.waitState(hash, engine.StateDownloading)
	if calls := d.f.takeCalls(); slices.Contains(calls, "torrents/add") {
		t.Error("the hybrid torrent is added again")
	}
	if err := d.svc.Pause(t.Context(), hash); err != nil || !d.f.stoppedByHash()[hash.String()] {
		t.Errorf("Pause error = %v, and stopped = %v; want it stopped", err, d.f.stoppedByHash())
	}
}

// TestReconcileRemoval starts on a removal that was saved, but not done: the
// torrent goes out of qBittorrent, with its files only if asked for.
func TestReconcileRemoval(t *testing.T) {
	d := newDaemon(t)
	d.start(10)
	files := map[bool]string{}
	for _, deleteFiles := range []bool{false, true} {
		name := map[bool]string{false: "keep.bin", true: "delete.bin"}[deleteFiles]
		files[deleteFiles] = d.saved(name, 1000)
		data, hash := enginetest.Torrent(name, 1000)
		d.add(data, "", false)
		if err := d.db.SetRemoving(t.Context(), hash, true, deleteFiles); err != nil {
			t.Fatal(err)
		}
	}
	magnet := enginetest.Hash("removed magnet")
	if _, err := d.svc.Add(t.Context(), service.Source{Magnet: enginetest.Magnet(magnet, "")}, "", false); err != nil {
		t.Fatal(err)
	}
	if err := d.db.SetRemoving(t.Context(), magnet, true, true); err != nil {
		t.Fatal(err)
	}

	d.start(10)
	if d.f.count() != 0 || len(d.order()) != 0 {
		t.Errorf("%d torrents in qbittorrent, %d in vela; want none", d.f.count(), len(d.order()))
	}
	for deleteFiles, file := range files {
		if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) != deleteFiles {
			t.Errorf("deleteFiles = %v: Stat error = %v", deleteFiles, err)
		}
	}
	d.wantLog("torrents reconciled", "kept=0", "added=0", "stopped=0")
}

// TestReconcileOutage takes qBittorrent down in the middle of the restore:
// the torrents left wait, with nothing of it saved, and are restored once it
// is back, without a restart of vela. The removal is finished then too.
func TestReconcileOutage(t *testing.T) {
	d := newDaemon(t)
	l := fillLibrary(d)
	file := d.saved("removed.bin", 1000)
	removed, removedHash := enginetest.Torrent("removed.bin", 1000)
	d.add(removed, "", true)
	if err := d.db.SetRemoving(t.Context(), removedHash, true, true); err != nil {
		t.Fatal(err)
	}
	d.stop()

	// It goes down when the second torrent is taken over.
	files := 0
	d.f.setHook(func(method string, _ http.ResponseWriter, _ *http.Request) bool {
		if method == "torrents/files" {
			files++
		}
		if files == 2 {
			d.f.down = true
			panic(http.ErrAbortHandler)
		}
		return false
	})
	svc := d.start(1)
	d.waitState(l.seeding, engine.StateSeeding)
	for _, hash := range []engine.InfoHash{l.running, l.paused, l.queued, l.magnet, removedHash} {
		tr := d.waitState(hash, engine.StateError)
		if !strings.Contains(tr.Error, "trying again") {
			t.Errorf("Error = %q, want that it is tried again", tr.Error)
		}
		if row := d.row(hash); row.LastError != "" {
			t.Errorf("saved error = %q, want none", row.LastError)
		}
		for name, err := range map[string]error{
			"Pause": svc.Pause(t.Context(), hash), "Remove": svc.Remove(t.Context(), hash, true),
		} {
			if !errors.Is(err, engine.ErrUnavailable) || errors.Is(err, service.ErrNotRestored) {
				t.Errorf("%s of a waiting torrent: error = %v, want ErrUnavailable", name, err)
			}
		}
	}
	if order := d.order(); !slices.Equal(order, append(l.order(), removedHash)) {
		t.Errorf("order during the outage = %v, want every torrent in its place", order)
	}
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the file of the removed torrent during the outage: %v", err)
	}

	d.f.setHook(nil)
	d.f.restart()
	d.wait(l.running, "restored", func(tr service.Torrent) bool { return tr.State == engine.StateDownloading })
	for deadline := time.Now().Add(10 * time.Second); d.f.count() != 5 || len(d.order()) != 5; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the removal is not finished in time:\n%s", d.logs)
		}
	}
	l.check(d)
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file of the removed torrent: Stat error = %v, want it deleted", err)
	}
	for _, hash := range l.order() {
		if row := d.row(hash); row.LastError != "" {
			t.Errorf("saved error = %q, want none", row.LastError)
		}
	}
	d.stop() // the log is complete then
	d.wantLog("torrents reconciled", "kept=5", "added=0", "stopped=0")
}

// TestAdoptFails checks that a torrent that cannot be taken over stays in
// qBittorrent, and can be tried again.
func TestAdoptFails(t *testing.T) {
	f, opts := newFake(t)
	first := startFakeEngine(t, opts)
	data, hash := enginetest.Torrent("adopt.bin", 1000)
	req := engine.AddRequest{Torrent: data, SavePath: t.TempDir(), Paused: true}
	add(t, first, req)
	_ = first.Close()

	e := startFakeEngine(t, opts)
	for _, method := range []string{"torrents/info", "torrents/stop", "torrents/files"} {
		f.failOn(method, http.StatusInternalServerError)
		if _, err := e.Add(t.Context(), req); err == nil {
			t.Errorf("%s fails: no error", method)
		}
		if _, err := e.Get(t.Context(), hash); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("%s fails: Get error = %v, want ErrNotFound", method, err)
		}
		if f.count() != 1 {
			t.Fatalf("%s fails: the torrent is gone from qbittorrent", method)
		}
	}
	f.failOn("torrents/stop", http.StatusInternalServerError)
	if err := e.Restored(t.Context()); err == nil {
		t.Error("Restored that cannot stop a torrent: no error")
	}
	f.setHook(nil)
	if st, err := e.Add(t.Context(), req); err != nil || st.State != engine.StatePaused {
		t.Errorf("Add = %+v, %v; want it paused", st, err)
	}

	f.setDown(true)
	waitAvailable(t, e, false)
	if err := e.Restored(t.Context()); !errors.Is(err, engine.ErrUnavailable) {
		t.Errorf("Restored during an outage: error = %v, want ErrUnavailable", err)
	}
}

// TestAdoptMagnet takes over a magnet link whose files are to be selected,
// before and after its metadata is there.
func TestAdoptMagnet(t *testing.T) {
	f, opts := newFake(t)
	data, hash := enginetest.MultiFileTorrent("magnet", enginetest.TorrentFile{Path: "a", Size: 10}, enginetest.TorrentFile{Path: "b", Size: 30})
	req := engine.AddRequest{Magnet: enginetest.Magnet(hash, "link"), SavePath: t.TempDir(), SkipFiles: []int{1}}
	first := startFakeEngine(t, opts)
	add(t, first, req)
	_ = first.Close()

	second := startFakeEngine(t, opts)
	if st := add(t, second, req); st.State != engine.StateMetadata {
		t.Errorf("Add without the metadata = %+v, want metadata", st)
	}
	f.change(t, hash, func(ft *fakeTorrent) {
		if !ft.stopAfterMeta {
			t.Error("the torrent would download every file once its metadata is there")
		}
	})
	f.giveMetadata(t, hash, data)
	waitStatus(t, second, hash, "downloading 10 bytes", func(st engine.Status) bool {
		return st.State == engine.StateDownloading && st.Size == 10
	})
	_ = second.Close()

	third := startFakeEngine(t, opts)
	if st := add(t, third, req); st.State != engine.StateDownloading || st.Name != "magnet" || st.Size != 10 {
		t.Errorf("Add with the metadata = %+v, want magnet with 10 bytes, downloading", st)
	}
	var stopped bool
	waitReport(t, third, hash, "reported", func(*qbt.Torrent) bool { return true })
	f.change(t, hash, func(ft *fakeTorrent) { stopped = ft.stopped })
	if stopped {
		t.Error("the torrent is stopped in qbittorrent")
	}
}
