package anacrolix

import (
	"errors"
	"maps"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/time/rate"

	"github.com/tamas-labs/vela/internal/engine"
)

// testTorrent is a generated torrent seeded by its own engine.
type testTorrent struct {
	data   []byte            // the .torrent file
	hash   engine.InfoHash   //
	files  map[string]string // SHA-256 by path relative to the save path
	seeder *Engine
	addr   net.Addr // the seeder's peer address
}

// seedTestTorrent generates the ~10 MiB two-file torrent of TestDownload and
// seeds it, uploading at most uploadLimit bytes per second (0: no limit).
func seedTestTorrent(t *testing.T, uploadLimit rate.Limit) testTorrent {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		filepath.Join("Album", "a.bin"):        writeRandomFile(t, filepath.Join(root, "Album", "a.bin"), 6<<20+123, 1),
		filepath.Join("Album", "sub", "b.bin"): writeRandomFile(t, filepath.Join(root, "Album", "sub", "b.bin"), 4<<20, 2),
	}
	info := metainfo.Info{PieceLength: 256 << 10}
	if err := info.BuildFromFilePath(filepath.Join(root, "Album")); err != nil {
		t.Fatal(err)
	}
	data := torrentFile(t, info)

	opts := testOptions(t)
	if uploadLimit > 0 {
		opts.configure = func(cfg *torrent.ClientConfig) {
			cfg.UploadRateLimiter = rate.NewLimiter(uploadLimit, 256<<10)
		}
	}
	seeder := startEngine(t, opts)
	st, err := seeder.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: root})
	if err != nil {
		t.Fatalf("seeder Add() error = %v", err)
	}
	waitState(t, seeder, st.InfoHash, engine.StateSeeding, time.Now().Add(downloadTimeout))
	return testTorrent{
		data:   data,
		hash:   st.InfoHash,
		files:  files,
		seeder: seeder,
		addr:   &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: seeder.Port()},
	}
}

// connect gives the leecher the seeder as a peer.
func (tt testTorrent) connect(t *testing.T, leecher *Engine) {
	t.Helper()
	leecher.lookup(t, tt.hash).t.AddPeers([]torrent.PeerInfo{{Addr: tt.addr, Source: torrent.PeerSourceDirect, Trusted: true}})
}

// pieceRecorded reports whether the piece completion database knows the
// first piece of the torrent.
func pieceRecorded(t *testing.T, e *Engine, hash engine.InfoHash) bool {
	t.Helper()
	c, err := e.completion.Get(metainfo.PieceKey{InfoHash: metainfo.Hash(hash), Index: 0})
	if err != nil {
		t.Fatalf("piece completion Get() error = %v", err)
	}
	return c.Ok
}

// counters returns the data bytes the torrent has received and sent.
func counters(t *testing.T, e *Engine, hash engine.InfoHash) (down, up int64) {
	t.Helper()
	stats := e.lookup(t, hash).t.Stats()
	return stats.BytesReadData.Int64(), stats.BytesWrittenData.Int64()
}

// Data already in flight when a torrent stops can still arrive, so the
// tests that check that a stopped torrent moves no data first let the
// transfer settle, then watch it for quietPeriod: the 5 seconds of the
// acceptance criteria of issue 1.5.
const (
	settleTime  = 200 * time.Millisecond // the counters must not change this long to have settled
	quietPeriod = 5 * time.Second
)

// traffic is the data of a torrent between two engines: what the receiver
// has received and what the sender has sent.
type traffic struct{ down, up int64 }

func measure(t *testing.T, hash engine.InfoHash, receiver, sender *Engine) traffic {
	t.Helper()
	down, _ := counters(t, receiver, hash)
	_, up := counters(t, sender, hash)
	return traffic{down: down, up: up}
}

// waitNoPeers waits until the torrent has no peer connection in e.
func waitNoPeers(t *testing.T, e *Engine, hash engine.InfoHash, deadline time.Time) {
	t.Helper()
	for {
		peers := e.lookup(t, hash).t.Stats().ActivePeers
		if peers == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the torrent still has %d peer connections", peers)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// settle waits until the traffic between receiver and sender has not
// changed for settleTime, and returns it.
func settle(t *testing.T, hash engine.InfoHash, receiver, sender *Engine, deadline time.Time) traffic {
	t.Helper()
	last, since := measure(t, hash, receiver, sender), time.Now()
	for time.Since(since) < settleTime {
		if time.Now().After(deadline) {
			t.Fatalf("the traffic did not settle: still moving at %+v", last)
		}
		time.Sleep(10 * time.Millisecond)
		if got := measure(t, hash, receiver, sender); got != last {
			last, since = got, time.Now()
		}
	}
	return last
}

// assertQuiet checks for quietPeriod that the traffic between receiver and
// sender stays at base.
func assertQuiet(t *testing.T, hash engine.InfoHash, receiver, sender *Engine, base traffic) {
	t.Helper()
	for end := time.Now().Add(quietPeriod); time.Now().Before(end); {
		time.Sleep(100 * time.Millisecond)
		if got := measure(t, hash, receiver, sender); got != base {
			t.Fatalf("data moved while stopped: the receiver got %d bytes, the sender sent %d", got.down-base.down, got.up-base.up)
		}
	}
}

// waitBytes polls Get until the torrent has at least n bytes completed.
func waitBytes(t *testing.T, e *Engine, hash engine.InfoHash, n int64, deadline time.Time) {
	t.Helper()
	for {
		st, err := e.Get(t.Context(), hash)
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}
		if st.BytesCompleted >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("torrent has %d bytes in time, want %d", st.BytesCompleted, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestPauseResume pauses a download halfway: for 5 seconds no data moves in
// either direction, and after Resume the download completes.
func TestPauseResume(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 2<<20) // about 5 seconds for the whole torrent

	leecher := newTestEngine(t)
	savePath := t.TempDir()
	if _, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: tt.data, SavePath: savePath}); err != nil {
		t.Fatal(err)
	}
	tt.connect(t, leecher)
	waitBytes(t, leecher, tt.hash, 1<<20, deadline)

	if err := leecher.Pause(t.Context(), tt.hash); err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	st, err := leecher.Get(t.Context(), tt.hash)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != engine.StatePaused || st.DownloadRate != 0 || st.UploadRate != 0 || st.Peers != 0 {
		t.Errorf("status after Pause = %+v, want paused, zero rates, no peers", st)
	}
	if st.BytesCompleted == st.Size {
		t.Fatal("the download finished before Pause; the test needs a slower seeder")
	}

	waitNoPeers(t, leecher, tt.hash, deadline)
	assertQuiet(t, tt.hash, leecher, tt.seeder, settle(t, tt.hash, leecher, tt.seeder, deadline))

	if err := leecher.Resume(t.Context(), tt.hash); err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	if st, _ := leecher.Get(t.Context(), tt.hash); st.State != engine.StateDownloading {
		t.Errorf("state after Resume = %s, want %s", st.State, engine.StateDownloading)
	}
	tt.connect(t, leecher)
	waitState(t, leecher, tt.hash, engine.StateSeeding, deadline)
	for got := tree(t, savePath); !maps.Equal(got, tt.files); got = tree(t, savePath) {
		if time.Now().After(deadline) {
			t.Fatalf("files after the download = %v, want %v", got, tt.files)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestPauseSeeder checks the upload side: a paused seeder sends nothing.
func TestPauseSeeder(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 2<<20)

	leecher := newTestEngine(t)
	if _, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: tt.data, SavePath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	tt.connect(t, leecher)
	waitBytes(t, leecher, tt.hash, 1<<20, deadline)

	if err := tt.seeder.Pause(t.Context(), tt.hash); err != nil {
		t.Fatalf("Pause() error = %v", err)
	}
	if st, _ := tt.seeder.Get(t.Context(), tt.hash); st.State != engine.StatePaused {
		t.Errorf("seeder state after Pause = %s, want %s", st.State, engine.StatePaused)
	}
	waitNoPeers(t, tt.seeder, tt.hash, deadline)
	assertQuiet(t, tt.hash, leecher, tt.seeder, settle(t, tt.hash, leecher, tt.seeder, deadline))

	if err := tt.seeder.Resume(t.Context(), tt.hash); err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	if st, _ := tt.seeder.Get(t.Context(), tt.hash); st.State != engine.StateSeeding {
		t.Errorf("seeder state after Resume = %s, want %s", st.State, engine.StateSeeding)
	}
	tt.connect(t, leecher)
	waitState(t, leecher, tt.hash, engine.StateSeeding, deadline)
}

// TestAddPausedMovesNoData adds a torrent paused next to a seeder: nothing
// is downloaded until Resume.
func TestAddPausedMovesNoData(t *testing.T) {
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 0)

	leecher := newTestEngine(t)
	st, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: tt.data, SavePath: t.TempDir(), Paused: true})
	if err != nil {
		t.Fatal(err)
	}
	if st.State != engine.StatePaused {
		t.Errorf("Add(Paused) state = %s, want %s", st.State, engine.StatePaused)
	}
	tt.connect(t, leecher)
	base := settle(t, tt.hash, leecher, tt.seeder, deadline)
	if base != (traffic{}) {
		t.Fatalf("a torrent added paused received %d bytes, the seeder sent %d", base.down, base.up)
	}
	assertQuiet(t, tt.hash, leecher, tt.seeder, base)

	if err := leecher.Resume(t.Context(), tt.hash); err != nil {
		t.Fatal(err)
	}
	tt.connect(t, leecher)
	waitState(t, leecher, tt.hash, engine.StateSeeding, deadline)
}

// TestResumeClearsError: Resume of a torrent stopped by a storage error
// tries again, and the download completes once the cause is gone.
func TestResumeClearsError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 0)

	savePath := filepath.Join(t.TempDir(), "save")
	if err := os.Mkdir(savePath, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(savePath, 0o700) })
	leecher := newTestEngine(t)
	if _, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: tt.data, SavePath: savePath}); err != nil {
		t.Fatal(err)
	}
	tt.connect(t, leecher)
	waitState(t, leecher, tt.hash, engine.StateError, deadline)

	if err := os.Chmod(savePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := leecher.Resume(t.Context(), tt.hash); err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	if st, _ := leecher.Get(t.Context(), tt.hash); st.State == engine.StateError || st.Error != "" {
		t.Errorf("status after Resume = %+v, want the error cleared", st)
	}
	tt.connect(t, leecher)
	waitState(t, leecher, tt.hash, engine.StateSeeding, deadline)
}

// TestLateWriteError reports a failed write only after Resume has cleared
// the error, as the client can: it does so in a goroutine of its own. The
// torrent goes on.
func TestLateWriteError(t *testing.T) {
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 0)
	leecher := newTestEngine(t)
	if _, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: tt.data, SavePath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	ent := leecher.lookup(t, tt.hash)
	round := ent.writeRound
	leecher.writeFailed(ent, round, errors.New("disk full"))
	if st, _ := leecher.Get(t.Context(), tt.hash); st.State != engine.StateError || st.Error != "disk full" {
		t.Fatalf("status after a failed write = %+v, want its error", st)
	}
	if err := leecher.Resume(t.Context(), tt.hash); err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	leecher.writeFailed(ent, round, errors.New("disk full"))
	tt.connect(t, leecher)
	waitState(t, leecher, tt.hash, engine.StateSeeding, deadline)
}

// TestRemoveFiles downloads the torrent next to files that are not its own,
// then removes it with its files: only the torrent's files and its emptied
// directories go.
func TestRemoveFiles(t *testing.T) {
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 0)

	tests := []struct {
		name    string
		foreign map[string]string // files to create before the download
	}{
		{"alone", nil},
		{"next to other files", map[string]string{
			"foreign.txt":                       "",
			filepath.Join("Album", "notes.txt"): "",
			filepath.Join("Other", "x.bin"):     "",
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			leecher := newTestEngine(t)
			savePath := t.TempDir()
			for name := range tc.foreign {
				tc.foreign[name] = writeRandomFile(t, filepath.Join(savePath, name), 1000, 9)
			}
			if _, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: tt.data, SavePath: savePath}); err != nil {
				t.Fatal(err)
			}
			tt.connect(t, leecher)
			waitState(t, leecher, tt.hash, engine.StateSeeding, deadline)
			if !pieceRecorded(t, leecher, tt.hash) {
				t.Fatal("the piece completion database has no record of the downloaded torrent")
			}

			if err := leecher.Remove(t.Context(), tt.hash, true); err != nil {
				t.Fatalf("Remove(deleteFiles=true) error = %v", err)
			}
			if pieceRecorded(t, leecher, tt.hash) {
				t.Error("the piece completion database still has records of the deleted torrent")
			}
			if got := tree(t, savePath); !maps.Equal(got, tc.foreign) {
				t.Errorf("files after Remove = %v, want only the foreign ones %v", got, tc.foreign)
			}
			if _, err := os.Stat(filepath.Join(savePath, "Album", "sub")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the emptied directory Album/sub is still there: %v", err)
			}
			_, err := os.Stat(filepath.Join(savePath, "Album"))
			if keep := len(tc.foreign) > 0; keep != (err == nil) {
				t.Errorf("Album directory: %v; want it kept only if it holds a foreign file", err)
			}
			if _, err := os.Stat(savePath); err != nil {
				t.Errorf("SavePath after Remove: %v; it must never be deleted", err)
			}

			// The completed pieces are forgotten: added again, the torrent
			// starts from zero instead of claiming the deleted data.
			st, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: tt.data, SavePath: savePath, Paused: true})
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(200 * time.Millisecond)
			if st, _ := leecher.Get(t.Context(), st.InfoHash); st.BytesCompleted != 0 {
				t.Errorf("BytesCompleted after Remove and add = %d, want 0", st.BytesCompleted)
			}
		})
	}
}

// TestRemoveKeepsFiles removes a torrent without its files: they stay, and
// the torrent added again is complete at once.
func TestRemoveKeepsFiles(t *testing.T) {
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 0)

	leecher := newTestEngine(t)
	savePath := t.TempDir()
	if _, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: tt.data, SavePath: savePath}); err != nil {
		t.Fatal(err)
	}
	tt.connect(t, leecher)
	waitState(t, leecher, tt.hash, engine.StateSeeding, deadline)
	for got := tree(t, savePath); !maps.Equal(got, tt.files); got = tree(t, savePath) {
		if time.Now().After(deadline) {
			t.Fatalf("files after the download = %v, want %v", got, tt.files)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := leecher.Remove(t.Context(), tt.hash, false); err != nil {
		t.Fatalf("Remove(deleteFiles=false) error = %v", err)
	}
	if !pieceRecorded(t, leecher, tt.hash) {
		t.Error("Remove without deleting the files dropped the piece completion records")
	}
	if got := tree(t, savePath); !maps.Equal(got, tt.files) {
		t.Errorf("files after Remove without deleting = %v, want %v", got, tt.files)
	}
	if _, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: tt.data, SavePath: savePath}); err != nil {
		t.Fatal(err)
	}
	waitState(t, leecher, tt.hash, engine.StateSeeding, deadline)
}

// TestRemoveDuringDownload deletes a half-downloaded torrent: its part files
// go too.
func TestRemoveDuringDownload(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 2<<20)

	leecher := newTestEngine(t)
	savePath := t.TempDir()
	if _, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: tt.data, SavePath: savePath}); err != nil {
		t.Fatal(err)
	}
	tt.connect(t, leecher)
	waitBytes(t, leecher, tt.hash, 1<<20, deadline)
	if got := tree(t, savePath); len(got) == 0 {
		t.Fatal("no files under the save path during the download")
	}

	if err := leecher.Remove(t.Context(), tt.hash, true); err != nil {
		t.Fatalf("Remove(deleteFiles=true) error = %v", err)
	}
	if got := tree(t, savePath); len(got) != 0 {
		t.Errorf("files after Remove = %v, want none", got)
	}
	if entries, err := os.ReadDir(savePath); err != nil || len(entries) != 0 {
		t.Errorf("save path after Remove has %d entries (%v), want it empty but present", len(entries), err)
	}
}

// TestDeleteTorrentFilesStaysInside gives deleteTorrentFiles what Add would
// refuse or what changed on disk since: it must not delete outside the save
// path.
func TestDeleteTorrentFilesStaysInside(t *testing.T) {
	singleFile := func(name string) *metainfo.Info {
		return &metainfo.Info{Name: name, Length: 10, PieceLength: 16 << 10}
	}
	multiFile := func(name string, path ...string) *metainfo.Info {
		return &metainfo.Info{Name: name, PieceLength: 16 << 10, Files: []metainfo.FileInfo{{Length: 10, Path: path}}}
	}

	t.Run("../ in the file path", func(t *testing.T) {
		outside := t.TempDir()
		victim := filepath.Join(outside, "victim")
		writeRandomFile(t, victim, 10, 1)
		savePath := filepath.Join(outside, "save")
		if err := os.Mkdir(savePath, 0o750); err != nil {
			t.Fatal(err)
		}

		err := deleteTorrentFiles(savePath, multiFile("d", "..", "..", "victim"))
		if err == nil {
			t.Error("deleteTorrentFiles() error = nil, want a refusal")
		}
		if _, err := os.Stat(victim); err != nil {
			t.Errorf("the file outside the save path is gone: %v", err)
		}
	})

	t.Run("name is ..", func(t *testing.T) {
		outside := t.TempDir()
		savePath := filepath.Join(outside, "save")
		if err := os.Mkdir(savePath, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := deleteTorrentFiles(savePath, singleFile("..")); err == nil {
			t.Error("deleteTorrentFiles() error = nil, want a refusal")
		}
		if _, err := os.Stat(savePath); err != nil {
			t.Errorf("save path: %v", err)
		}
	})

	t.Run("torrent directory is a symlink out", func(t *testing.T) {
		outside := t.TempDir()
		victim := filepath.Join(outside, "a.bin")
		writeRandomFile(t, victim, 10, 1)
		savePath := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(savePath, "Album")); err != nil {
			t.Fatal(err)
		}

		err := deleteTorrentFiles(savePath, multiFile("Album", "a.bin"))
		if err == nil {
			t.Error("deleteTorrentFiles() error = nil, want an error for the path through the symlink")
		}
		if _, err := os.Stat(victim); err != nil {
			t.Errorf("the file behind the symlink is gone: %v", err)
		}
	})

	t.Run("file is a symlink out", func(t *testing.T) {
		outside := t.TempDir()
		victim := filepath.Join(outside, "victim")
		writeRandomFile(t, victim, 10, 1)
		savePath := t.TempDir()
		if err := os.Symlink(victim, filepath.Join(savePath, "x.bin")); err != nil {
			t.Fatal(err)
		}

		if err := deleteTorrentFiles(savePath, singleFile("x.bin")); err != nil {
			t.Errorf("deleteTorrentFiles() error = %v", err)
		}
		if _, err := os.Lstat(filepath.Join(savePath, "x.bin")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the link itself should be deleted: %v", err)
		}
		if _, err := os.Stat(victim); err != nil {
			t.Errorf("the link's target is gone: %v", err)
		}
	})

	t.Run("save path is missing", func(t *testing.T) {
		if err := deleteTorrentFiles(filepath.Join(t.TempDir(), "missing"), singleFile("x")); err != nil {
			t.Errorf("deleteTorrentFiles() error = %v, want nil", err)
		}
	})
}

func TestRemoveAfterClose(t *testing.T) {
	e := newTestEngine(t)
	closeEngine(t, e)
	hash := engine.InfoHash{1}
	if err := e.Remove(t.Context(), hash, true); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("Remove() after Close error = %v, want engine.ErrClosed", err)
	}
	if err := e.Pause(t.Context(), hash); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("Pause() after Close error = %v, want engine.ErrClosed", err)
	}
	if err := e.Resume(t.Context(), hash); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("Resume() after Close error = %v, want engine.ErrClosed", err)
	}
}
