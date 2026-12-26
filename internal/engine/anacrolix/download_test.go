package anacrolix

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/time/rate"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
)

// downloadTimeout bounds the whole integration test; the acceptance
// criterion is 60 seconds in CI.
const downloadTimeout = 60 * time.Second

// writeRandomFile writes size pseudo-random bytes to path in small chunks
// and returns their SHA-256.
func writeRandomFile(t *testing.T, path string, size int64, seed uint64) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // closed explicitly below
	h := sha256.New()
	src := io.LimitReader(rand.NewChaCha8([32]byte{byte(seed)}), size)
	if _, err := io.Copy(io.MultiWriter(f, h), src); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// tree returns the SHA-256 of every regular file under root, by path
// relative to root. Other entries (directories excepted) are reported as
// such.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			files[rel] = "not a regular file"
			return nil
		}
		data, err := os.Open(path)
		if err != nil {
			return err
		}
		defer data.Close() //nolint:errcheck // read only
		h := sha256.New()
		if _, err := io.Copy(h, data); err != nil {
			return err
		}
		files[rel] = hex.EncodeToString(h.Sum(nil))
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return files
}

// lookup returns the engine's torrent with hash.
func (e *Engine) lookup(t *testing.T, hash engine.InfoHash) *entry {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	ent, ok := e.torrents[hash]
	if !ok {
		t.Fatalf("the engine has no torrent %s", hash)
	}
	return ent
}

// waitState polls Get until the torrent reaches state.
func waitState(t *testing.T, e *Engine, hash engine.InfoHash, state engine.State, deadline time.Time) engine.Status {
	t.Helper()
	for {
		st, err := e.Get(t.Context(), hash)
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}
		if st.State == state {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("torrent %s is not %s in time: %+v", hash, state, st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// observation is what watchDownload saw while polling a torrent.
type observation struct {
	states       []engine.State // in order, without repeats
	maxDownRate  int64          // highest DownloadRate while downloading
	maxPeers     int            // highest Peers while downloading
	maxUpRate    int64          // highest UploadRate of the seeder until the end
	final        engine.Status
	progressDrop string // set if the progress ever went down
}

// watchDownload polls Get of e and of its seeder until the torrent is seeding
// in e.
func watchDownload(t *testing.T, e, seeder *Engine, first engine.Status, deadline time.Time) observation {
	t.Helper()
	obs := observation{states: []engine.State{first.State}}
	last := first
	for last.State != engine.StateSeeding {
		if time.Now().After(deadline) {
			t.Fatalf("download not finished in time: %+v; states %v", last, obs.states)
		}
		time.Sleep(10 * time.Millisecond)
		st, err := e.Get(t.Context(), first.InfoHash)
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}
		if st.State != obs.states[len(obs.states)-1] {
			obs.states = append(obs.states, st.State)
		}
		if st.Progress < last.Progress && obs.progressDrop == "" {
			obs.progressDrop = fmt.Sprintf("%v -> %v", last.Progress, st.Progress)
		}
		if st.State == engine.StateDownloading {
			obs.maxDownRate = max(obs.maxDownRate, st.DownloadRate)
			obs.maxPeers = max(obs.maxPeers, st.Peers)
		}
		last = st
		if st, err = seeder.Get(t.Context(), first.InfoHash); err != nil {
			t.Fatalf("seeder Get() error = %v", err)
		}
		obs.maxUpRate = max(obs.maxUpRate, st.UploadRate)
	}
	obs.final = last
	return obs
}

// uploadLimit slows the seeder down so the download lasts a few sampling
// intervals: about 2.5 seconds for the 10 MiB test torrent.
const uploadLimit = 4 << 20

// TestDownload seeds a generated torrent of about 10 MB from one engine and
// downloads it with another, over loopback only: no DHT, no trackers, no
// UPnP, the peer is given directly.
func TestDownload(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(downloadTimeout)

	// The torrent: a directory with two files, one in a subdirectory.
	seedRoot := t.TempDir()
	want := map[string]string{
		filepath.Join("Album", "a.bin"):        writeRandomFile(t, filepath.Join(seedRoot, "Album", "a.bin"), 6<<20+123, 1),
		filepath.Join("Album", "sub", "b.bin"): writeRandomFile(t, filepath.Join(seedRoot, "Album", "sub", "b.bin"), 4<<20, 2),
	}
	info := metainfo.Info{PieceLength: 256 << 10}
	if err := info.BuildFromFilePath(filepath.Join(seedRoot, "Album")); err != nil {
		t.Fatal(err)
	}
	data := torrentFile(t, info)
	const size = 10<<20 + 123

	seederOpts := testOptions(t)
	seederOpts.sampleInterval = 100 * time.Millisecond
	seederOpts.configure = func(cfg *torrent.ClientConfig) {
		cfg.UploadRateLimiter = rate.NewLimiter(uploadLimit, 256<<10)
	}
	seeder := startEngine(t, seederOpts)
	st, err := seeder.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: seedRoot})
	if err != nil {
		t.Fatalf("seeder Add() error = %v", err)
	}
	hash := st.InfoHash
	// The seeder checks the existing files before it can upload them.
	waitState(t, seeder, hash, engine.StateSeeding, deadline)
	seederAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: seeder.Port()}

	for _, tt := range []struct {
		name string
		req  func(savePath string) engine.AddRequest
		// wantStates is the sequence of states the leecher goes through.
		wantStates []engine.State
	}{
		{
			name: "magnet",
			req: func(savePath string) engine.AddRequest {
				return engine.AddRequest{Magnet: enginetest.Magnet(hash, "Album"), SavePath: savePath}
			},
			wantStates: []engine.State{engine.StateMetadata, engine.StateDownloading, engine.StateSeeding},
		},
		{
			name: "torrent file",
			req: func(savePath string) engine.AddRequest {
				return engine.AddRequest{Torrent: data, SavePath: savePath}
			},
			wantStates: []engine.State{engine.StateDownloading, engine.StateSeeding},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := testOptions(t)
			opts.sampleInterval = 100 * time.Millisecond
			leecher := startEngine(t, opts)
			// A save path that does not exist yet.
			savePath := filepath.Join(t.TempDir(), "Movies", "New")

			st, err := leecher.Add(t.Context(), tt.req(savePath))
			if err != nil {
				t.Fatalf("Add() error = %v", err)
			}
			if st.Name != "Album" || st.SavePath != savePath {
				t.Errorf("Add() = %+v, want name Album, SavePath %s", st, savePath)
			}

			// Without a peer, a magnet link has no metadata, so no files.
			if files, err := leecher.Files(t.Context(), hash); err != nil || (st.State == engine.StateMetadata && len(files) != 0) {
				t.Errorf("Files() before any peer = %+v, %v; want none for a magnet link", files, err)
			}

			leecher.lookup(t, hash).t.AddPeers([]torrent.PeerInfo{{Addr: seederAddr, Source: torrent.PeerSourceDirect, Trusted: true}})
			obs := watchDownload(t, leecher, seeder, st, deadline)

			if !slices.Equal(obs.states, tt.wantStates) {
				t.Errorf("states = %v, want %v", obs.states, tt.wantStates)
			}
			if obs.progressDrop != "" {
				t.Errorf("progress went down: %s", obs.progressDrop)
			}
			if obs.maxDownRate <= 0 {
				t.Error("DownloadRate was never above zero while downloading")
			}
			if obs.maxDownRate > 2*uploadLimit {
				t.Errorf("DownloadRate peaked at %d B/s, more than twice the seeder's limit of %d", obs.maxDownRate, uploadLimit)
			}
			if obs.maxPeers != 1 {
				t.Errorf("Peers while downloading peaked at %d, want 1", obs.maxPeers)
			}
			if st := obs.final; st.Size != size || st.BytesCompleted != size || st.Progress != 1 {
				t.Errorf("status after the download = %+v, want %d of %d bytes, progress 1", st, size, size)
			}
			t.Logf("peak download rate %.1f MiB/s", float64(obs.maxDownRate)/(1<<20))

			// Every file is complete, also for the magnet link, whose files
			// come with the metadata.
			wantFiles := []engine.File{
				{Path: "Album/a.bin", Size: 6<<20 + 123, BytesCompleted: 6<<20 + 123, Selected: true},
				{Path: "Album/sub/b.bin", Size: 4 << 20, BytesCompleted: 4 << 20, Selected: true},
			}
			if files, err := leecher.Files(t.Context(), hash); err != nil || !slices.Equal(files, wantFiles) {
				t.Errorf("Files() after the download = %+v, %v; want %+v", files, err, wantFiles)
			}

			// The metainfo is there, also for the magnet link, and has the
			// torrent's info hash.
			mi, err := leecher.MetaInfo(t.Context(), hash)
			if err != nil {
				t.Fatalf("MetaInfo() error = %v", err)
			}
			if loaded, err := metainfo.Load(bytes.NewReader(mi)); err != nil || loaded.HashInfoBytes() != metainfo.Hash(hash) {
				t.Errorf("MetaInfo() = %d bytes, %v; want a .torrent file of %s", len(mi), err, hash)
			}

			// The seeder reports its upload: its rate while it lasts, and every
			// byte of the torrent in its counter, which the subtests add up.
			if obs.maxUpRate <= 0 {
				t.Error("the seeder's UploadRate was never above zero")
			}
			if st, err := seeder.Get(t.Context(), hash); err != nil || st.BytesUploaded < size {
				t.Errorf("seeder Get() = %+v, %v; want at least %d bytes uploaded", st, err, size)
			}

			// The files are under the save path and nowhere else. Part files
			// are renamed once complete, so allow that a moment.
			for got := tree(t, savePath); !maps.Equal(got, want); got = tree(t, savePath) {
				if time.Now().After(deadline) {
					t.Fatalf("files under the save path = %v, want %v", got, want)
				}
				time.Sleep(20 * time.Millisecond)
			}
			if got := tree(t, opts.DownloadDir); len(got) != 0 {
				t.Errorf("files under DownloadDir = %v, want none", got)
			}
			if got := slices.Sorted(maps.Keys(tree(t, opts.DataDir))); !slices.Equal(got, []string{".torrent.bolt.db"}) {
				t.Errorf("files under DataDir = %v, want only the piece completion database", got)
			}
		})
	}
	t.Logf("downloaded twice in %v", downloadTimeout-time.Until(deadline))
}

// TestDownloadSelectedFiles downloads a torrent from a seeder with its second
// file skipped: the torrent seeds once the first is complete, and of the
// second only the piece it shares with the first gets on the disk. Selected
// again, the second file is downloaded too.
func TestDownloadSelectedFiles(t *testing.T) {
	t.Parallel()
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 0)
	const sizeA, sizeB, pieceLength = 6<<20 + 123, 4 << 20, 256 << 10

	leecher := newTestEngine(t)
	savePath := t.TempDir()
	if _, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: tt.data, SavePath: savePath, SkipFiles: []int{1}}); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	tt.connect(t, leecher)
	st := waitState(t, leecher, tt.hash, engine.StateSeeding, deadline)
	if st.Size != sizeA || st.BytesCompleted != sizeA || st.Progress != 1 {
		t.Errorf("status with b.bin skipped = %+v, want %d of %d bytes, progress 1", st, sizeA, sizeA)
	}
	files, err := leecher.Files(t.Context(), tt.hash)
	if err != nil || len(files) != 2 {
		t.Fatalf("Files() = %+v, %v; want two files", files, err)
	}
	if a := files[0]; a.BytesCompleted != sizeA || !a.Selected {
		t.Errorf("a.bin = %+v, want complete and selected", a)
	}
	// The last piece of a.bin holds the start of b.bin; no other of its
	// pieces is wanted.
	if b := files[1]; b.Selected || b.BytesCompleted > pieceLength {
		t.Errorf("b.bin = %+v, want skipped, with at most the piece it shares with a.bin", b)
	}
	// A part file is renamed once complete, so allow that a moment.
	a, b := filepath.Join("Album", "a.bin"), filepath.Join("Album", "sub", "b.bin")
	got := tree(t, savePath)
	for ; got[a] != tt.files[a]; got = tree(t, savePath) {
		if time.Now().After(deadline) {
			t.Fatalf("files under the save path = %v, want a.bin with the seeder's content", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got[b] == tt.files[b] {
		t.Error("b.bin is on the disk complete, want it skipped")
	}

	if err := leecher.SetFileSelection(t.Context(), tt.hash, nil); err != nil {
		t.Fatalf("SetFileSelection(nil) error = %v", err)
	}
	st = waitState(t, leecher, tt.hash, engine.StateSeeding, deadline)
	if st.Size != sizeA+sizeB || st.BytesCompleted != st.Size {
		t.Errorf("status with every file selected = %+v, want %d bytes complete", st, sizeA+sizeB)
	}
	for got := tree(t, savePath); !maps.Equal(got, tt.files); got = tree(t, savePath) {
		if time.Now().After(deadline) {
			t.Fatalf("files under the save path = %v, want %v", got, tt.files)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestStatusAsMetadataArrives polls the status without a pause while the
// metadata of a magnet link arrives: once the torrent is past the metadata
// state, its size is there. The race detector checks the rest.
func TestStatusAsMetadataArrives(t *testing.T) {
	deadline := time.Now().Add(downloadTimeout)
	tt := seedTestTorrent(t, 0)
	leecher := newTestEngine(t)
	for range 10 {
		if _, err := leecher.Add(t.Context(), engine.AddRequest{Magnet: enginetest.Magnet(tt.hash, ""), SavePath: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		tt.connect(t, leecher)
		for {
			st, err := leecher.Get(t.Context(), tt.hash)
			if err != nil {
				t.Fatal(err)
			}
			if st.State != engine.StateMetadata {
				if st.Size == 0 {
					t.Fatalf("status = %+v, want a size with the metadata", st)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no metadata in time: %+v", st)
			}
		}
		if err := leecher.Remove(t.Context(), tt.hash, true); err != nil {
			t.Fatal(err)
		}
	}
}

// TestStorageError downloads into a read-only save path: the first write
// fails, and the torrent goes to the error state with the reason.
func TestStorageError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	deadline := time.Now().Add(downloadTimeout)

	seedRoot := t.TempDir()
	writeRandomFile(t, filepath.Join(seedRoot, "f.bin"), 1<<20, 3)
	info := metainfo.Info{PieceLength: 64 << 10}
	if err := info.BuildFromFilePath(filepath.Join(seedRoot, "f.bin")); err != nil {
		t.Fatal(err)
	}
	data := torrentFile(t, info)
	seeder := newTestEngine(t)
	st, err := seeder.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: seedRoot})
	if err != nil {
		t.Fatal(err)
	}
	hash := st.InfoHash
	waitState(t, seeder, hash, engine.StateSeeding, deadline)
	seederAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: seeder.Port()}

	for name, req := range map[string]func(dir string) engine.AddRequest{
		"magnet": func(dir string) engine.AddRequest {
			return engine.AddRequest{Magnet: enginetest.Magnet(hash, ""), SavePath: dir}
		},
		"torrent file": func(dir string) engine.AddRequest { return engine.AddRequest{Torrent: data, SavePath: dir} },
	} {
		t.Run(name, func(t *testing.T) {
			readOnly := filepath.Join(t.TempDir(), "read-only")
			if err := os.Mkdir(readOnly, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) })

			leecher := newTestEngine(t)
			if _, err := leecher.Add(t.Context(), req(readOnly)); err != nil {
				t.Fatalf("Add() error = %v", err)
			}
			leecher.lookup(t, hash).t.AddPeers([]torrent.PeerInfo{{Addr: seederAddr, Source: torrent.PeerSourceDirect, Trusted: true}})

			st := waitState(t, leecher, hash, engine.StateError, deadline)
			if !strings.Contains(st.Error, readOnly) {
				t.Errorf("Error = %q, want it to name the save path %s", st.Error, readOnly)
			}
			// The client counts a chunk as downloaded while it writes it, so
			// the ones in flight at the first error take a moment to fail.
			for st.BytesCompleted != 0 {
				if time.Now().After(deadline) {
					t.Fatalf("BytesCompleted = %d, want 0", st.BytesCompleted)
				}
				time.Sleep(10 * time.Millisecond)
				if st, err = leecher.Get(t.Context(), hash); err != nil {
					t.Fatalf("Get() error = %v", err)
				}
			}
			// The state stays error.
			time.Sleep(200 * time.Millisecond)
			if st, _ := leecher.Get(t.Context(), hash); st.State != engine.StateError {
				t.Errorf("state after a while = %s, want %s", st.State, engine.StateError)
			}
		})
	}
}
