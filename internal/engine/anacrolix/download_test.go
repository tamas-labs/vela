package anacrolix

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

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

// waitComplete waits until the torrent has every piece.
func waitComplete(t *testing.T, ent *entry, deadline time.Time) {
	t.Helper()
	for !ent.t.Complete().Bool() {
		if time.Now().After(deadline) {
			st := ent.status()
			t.Fatalf("torrent %s is not complete in time: %d of %d bytes, state %s", ent.hash, st.BytesCompleted, st.Size, st.State)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestDownload seeds a generated torrent of about 10 MB from one engine and
// downloads it with another, over loopback only: no DHT, no trackers, no
// UPnP, the peer is given directly.
func TestDownload(t *testing.T) {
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

	seeder := newTestEngine(t)
	st, err := seeder.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: seedRoot})
	if err != nil {
		t.Fatalf("seeder Add() error = %v", err)
	}
	hash := st.InfoHash
	// The seeder checks the existing files before it can upload them.
	waitComplete(t, seeder.lookup(t, hash), deadline)
	if st := seeder.lookup(t, hash).status(); st.State != engine.StateSeeding {
		t.Fatalf("seeder state = %s, want %s", st.State, engine.StateSeeding)
	}
	seederAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: seeder.Port()}

	for _, tt := range []struct {
		name string
		req  func(savePath string) engine.AddRequest
		// wantState is the state Add returns.
		wantState engine.State
	}{
		{
			name: "magnet",
			req: func(savePath string) engine.AddRequest {
				return engine.AddRequest{Magnet: enginetest.Magnet(hash, "Album"), SavePath: savePath}
			},
			wantState: engine.StateMetadata,
		},
		{
			name: "torrent file",
			req: func(savePath string) engine.AddRequest {
				return engine.AddRequest{Torrent: data, SavePath: savePath}
			},
			wantState: engine.StateDownloading,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := testOptions(t)
			leecher := startEngine(t, opts)
			// A save path that does not exist yet.
			savePath := filepath.Join(t.TempDir(), "Movies", "New")

			st, err := leecher.Add(t.Context(), tt.req(savePath))
			if err != nil {
				t.Fatalf("Add() error = %v", err)
			}
			if st.State != tt.wantState || st.Name != "Album" || st.SavePath != savePath {
				t.Errorf("Add() = %+v, want state %s, name Album, SavePath %s", st, tt.wantState, savePath)
			}

			ent := leecher.lookup(t, hash)
			ent.t.AddPeers([]torrent.PeerInfo{{Addr: seederAddr, Source: torrent.PeerSourceDirect, Trusted: true}})
			waitComplete(t, ent, deadline)

			st = ent.status()
			var size int64 = 10<<20 + 123
			if st.State != engine.StateSeeding || st.Size != size || st.BytesCompleted != size || st.Progress != 1 {
				t.Errorf("status after the download = %+v, want seeding, %d of %d bytes, progress 1", st, size, size)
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
