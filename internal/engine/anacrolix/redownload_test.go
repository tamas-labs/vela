package anacrolix

import (
	"context"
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
)

// completeDownload adds tt to the daemon under Music through the service,
// downloads it from the seeder and waits until the completion is saved and
// the files are all there. It returns the save path.
func completeDownload(t *testing.T, d *daemon, tt testTorrent, deadline time.Time) string {
	t.Helper()
	if _, err := d.svc.Add(t.Context(), service.Source{Torrent: tt.data}, "Music", false); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	tt.connect(t, d.eng)
	waitState(t, d.eng, tt.hash, engine.StateSeeding, deadline)
	d.waitSaved(tt.hash, "completion time", func(tr store.Torrent) bool { return !tr.CompletedAt.IsZero() }, deadline)
	savePath := filepath.Join(d.opts.DownloadDir, "Music")
	waitFiles(t, savePath, tt.files, deadline)
	return savePath
}

// waitFiles waits until the files under savePath are want, byte for byte.
func waitFiles(t *testing.T, savePath string, want map[string]string, deadline time.Time) {
	t.Helper()
	for got := tree(t, savePath); !maps.Equal(got, want); got = tree(t, savePath) {
		if time.Now().After(deadline) {
			t.Fatalf("files under the save path = %v, want %v", got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitRedownloaded waits until the torrent seeds again with every file as
// the seeder has it, and the service has saved the new completion.
func waitRedownloaded(t *testing.T, d *daemon, tt testTorrent, savePath string, deadline time.Time) {
	t.Helper()
	waitState(t, d.eng, tt.hash, engine.StateSeeding, deadline)
	waitFiles(t, savePath, tt.files, deadline)
	d.waitSaved(tt.hash, "new completion time", func(tr store.Torrent) bool {
		return !tr.CompletedAt.IsZero() && tr.LastError == ""
	}, deadline)
	if got := d.get(tt.hash); got.State != engine.StateSeeding || got.Error != "" || got.CompletedAt.IsZero() {
		t.Errorf("after the download: %s %q, completed at %v; want %s, no error, a completion time", got.State, got.Error, got.CompletedAt, engine.StateSeeding)
	}
}

// waitChecked waits until the check Verify started has ended, and returns
// the status then.
func waitChecked(t *testing.T, e *Engine, hash engine.InfoHash, deadline time.Time) engine.Status {
	t.Helper()
	ent := e.lookup(t, hash)
	for {
		e.mu.Lock()
		verifying := ent.verifying
		e.mu.Unlock()
		if !verifying {
			st, err := e.Get(t.Context(), hash)
			if err != nil {
				t.Fatalf("Get() error = %v", err)
			}
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("the check of %s does not end in time", hash)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRedownloadDeletedFile deletes a file of a completed torrent while the
// daemon is stopped: the next start stops the torrent with an error, which
// Redownload clears; the file is downloaded again and matches the seeder's
// byte for byte. The engine does not notice a file deleted while it runs,
// hence the restart.
func TestRedownloadDeletedFile(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 0)
	d := newDaemon(t, testOptions(t))
	d.start()
	savePath := completeDownload(t, d, tt, deadline)
	d.stop()

	if err := os.Remove(filepath.Join(savePath, "Album", "a.bin")); err != nil {
		t.Fatal(err)
	}
	d.start()
	if got := d.get(tt.hash); got.State != engine.StateError {
		t.Fatalf("restored torrent without a file = %s %q, want %s", got.State, got.Error, engine.StateError)
	}
	if err := d.svc.Redownload(t.Context(), tt.hash); err != nil {
		t.Fatalf("Redownload() error = %v", err)
	}
	if got := d.get(tt.hash); got.State == engine.StateError || got.State == engine.StateSeeding || !got.CompletedAt.IsZero() {
		t.Errorf("right after Redownload: %s %q, completed at %v; want neither error nor seeding, no completion time", got.State, got.Error, got.CompletedAt)
	}
	tt.connect(t, d.eng)
	waitRedownloaded(t, d, tt, savePath, deadline)
}

// TestRedownloadDamagedPiece overwrites a few bytes of a complete file:
// Redownload finds the damaged piece and downloads it again, without a
// restart.
func TestRedownloadDamagedPiece(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 0)
	d := newDaemon(t, testOptions(t))
	d.start()
	savePath := completeDownload(t, d, tt, deadline)

	// The storage makes a complete file read-only.
	path := filepath.Join(savePath, "Album", "sub", "b.bin")
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("damaged"), 1<<20+17); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, savePath); maps.Equal(got, tt.files) {
		t.Fatal("the file is not damaged")
	}
	// The engine still takes the torrent for complete.
	if got := d.get(tt.hash); got.State != engine.StateSeeding {
		t.Fatalf("state with the damaged file = %s, want %s until the check", got.State, engine.StateSeeding)
	}

	before, _ := counters(t, d.eng, tt.hash)
	if err := d.svc.Redownload(t.Context(), tt.hash); err != nil {
		t.Fatalf("Redownload() error = %v", err)
	}
	st := waitChecked(t, d.eng, tt.hash, deadline)
	if want := st.Size - 256<<10; st.BytesCompleted != want {
		t.Errorf("BytesCompleted after the check = %d, want %d: all but the damaged piece", st.BytesCompleted, want)
	}
	// Connected during the check, the seeder could be dropped at once: the
	// torrent looks complete between two pieces, and two complete peers part.
	tt.connect(t, d.eng)
	waitRedownloaded(t, d, tt, savePath, deadline)
	if down, _ := counters(t, d.eng, tt.hash); down-before != 256<<10 {
		t.Errorf("downloaded %d bytes again, want the %d of the damaged piece only", down-before, 256<<10)
	}
}

// bigMissing adds a torrent of many pieces whose file is not on the disk, so
// that a check takes a while, and returns its hash.
func bigMissing(t *testing.T, e *Engine) engine.InfoHash {
	t.Helper()
	data, hash := enginetest.Torrent("big.bin", 4000*16<<10)
	if _, err := e.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: t.TempDir(), Paused: true}); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	return hash
}

// TestVerifyAgain calls Verify while a check runs: the check runs once more
// after it ends, so no call is lost.
func TestVerifyAgain(t *testing.T) {
	t.Parallel()
	opts := testOptions(t)
	var logs syncBuffer
	opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	e := startEngine(t, opts)
	hash := bigMissing(t, e)
	for range 3 {
		if err := e.Verify(t.Context(), hash); err != nil {
			t.Fatalf("Verify() error = %v", err)
		}
	}
	deadline := time.Now().Add(downloadTimeout)
	waitChecked(t, e, hash, deadline)
	checks := func() int { return strings.Count(logs.String(), "torrent data checked") }
	// A check is logged only after the state has changed, so the line of the
	// last one may still be on its way.
	for checks() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	// The first call starts a check; the two during it ask for one more,
	// unless the first check has already ended, which starts a new one.
	if n := checks(); n < 2 || n > 3 {
		t.Errorf("checks done = %d, want 2 or 3; logs:\n%s", n, logs.String())
	}
}

// TestVerifyStoppedByClose closes the engine while a check runs: Close
// returns and the check's goroutine ends (goleak checks it).
func TestVerifyStoppedByClose(t *testing.T) {
	t.Parallel()
	e, err := New(context.Background(), testOptions(t))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	hash := bigMissing(t, e)
	if err := e.Verify(t.Context(), hash); err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- e.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Close() error = %v", err)
		}
	case <-time.After(downloadTimeout):
		t.Fatal("Close() does not return while a check runs")
	}
}
