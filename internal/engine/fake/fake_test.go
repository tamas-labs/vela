package fake_test

import (
	"context"
	"crypto/sha1"
	"encoding/base32"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/fake"
)

func newEngine(t *testing.T) engine.Engine {
	e := fake.New()
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func TestContract(t *testing.T) {
	enginetest.Run(t, newEngine)
}

func TestAddBase32Magnet(t *testing.T) {
	e := fake.New()
	hash := enginetest.Hash(t.Name())
	for _, encoded := range []string{
		base32.StdEncoding.EncodeToString(hash[:]),
		strings.ToLower(base32.StdEncoding.EncodeToString(hash[:])),
	} {
		st, err := e.Add(t.Context(), engine.AddRequest{Magnet: "magnet:?xt=urn:btih:" + encoded, SavePath: "/dl"})
		if err != nil {
			t.Fatalf("Add(base32 %s) error = %v", encoded, err)
		}
		if st.InfoHash != hash {
			t.Errorf("InfoHash = %s, want %s", st.InfoHash, hash)
		}
		if err := e.Remove(t.Context(), hash, false); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAddMagnetWithSeveralXT(t *testing.T) {
	e := fake.New()
	hash := enginetest.Hash(t.Name())
	magnet := "magnet:?xt=urn:btmh:1220" + strings.Repeat("ab", 32) + "&xt=urn:btih:" + hash.String()
	st, err := e.Add(t.Context(), engine.AddRequest{Magnet: magnet, SavePath: "/dl"})
	if err != nil || st.InfoHash != hash {
		t.Errorf("Add() = %s, %v; want %s", st.InfoHash, err, hash)
	}
}

func TestAddMultiFileTorrent(t *testing.T) {
	info := "d5:filesld6:lengthi300e4:pathl5:a.txteed6:lengthi700e4:pathl3:sub5:b.txteee" +
		"4:name3:dir12:piece lengthi16384e6:pieces20:" + strings.Repeat("\x00", 20) + "e"
	data := []byte("d8:announce14:http://tracker4:info" + info + "e")

	e := fake.New()
	st, err := e.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: "/dl"})
	if err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	if want := engine.InfoHash(sha1.Sum([]byte(info))); st.InfoHash != want {
		t.Errorf("InfoHash = %s, want %s", st.InfoHash, want)
	}
	if st.Name != "dir" || st.Size != 1000 {
		t.Errorf("Name, Size = %q, %d; want dir, 1000", st.Name, st.Size)
	}
}

// TestFilesFillInOrder checks that the fake spreads the downloaded bytes over
// the files from the first on, padding files included but not listed.
func TestFilesFillInOrder(t *testing.T) {
	data, hash := enginetest.MultiFileTorrent("dir",
		enginetest.TorrentFile{Path: "a", Size: 100},
		enginetest.TorrentFile{Path: ".pad/50", Size: 50, Padding: true},
		enginetest.TorrentFile{Path: "b", Size: 200},
		enginetest.TorrentFile{Path: "c", Size: 300},
	)
	e := fake.New()
	if _, err := e.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: "/dl"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		completed int64
		want      []int64
	}{
		{0, []int64{0, 0, 0}},
		{120, []int64{100, 0, 0}},
		{250, []int64{100, 100, 0}},
		{650, []int64{100, 200, 300}},
	} {
		if err := e.Update(hash, func(st *engine.Status) { st.BytesCompleted = tc.completed }); err != nil {
			t.Fatal(err)
		}
		files, err := e.Files(t.Context(), hash)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]int64, len(files))
		for i, f := range files {
			got[i] = f.BytesCompleted
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("BytesCompleted %d: files have %v, want %v", tc.completed, got, tc.want)
		}
	}
}

// TestFilesFillSelected skips files: BytesCompleted fills the selected ones,
// and a skipped file keeps what it had.
func TestFilesFillSelected(t *testing.T) {
	ctx := t.Context()
	data, hash := enginetest.MultiFileTorrent("dir",
		enginetest.TorrentFile{Path: "a", Size: 100},
		enginetest.TorrentFile{Path: ".pad/50", Size: 50, Padding: true},
		enginetest.TorrentFile{Path: "b", Size: 200},
		enginetest.TorrentFile{Path: "c", Size: 300},
	)
	e := fake.New()
	if _, err := e.Add(ctx, engine.AddRequest{Torrent: data, SavePath: "/dl", SkipFiles: []int{1}}); err != nil {
		t.Fatal(err)
	}
	done := func() []int64 {
		t.Helper()
		files, err := e.Files(ctx, hash)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]int64, len(files))
		for i, f := range files {
			got[i] = f.BytesCompleted
		}
		return got
	}
	want := func(state engine.State, size, completed int64, files ...int64) {
		t.Helper()
		st, err := e.Get(ctx, hash)
		if err != nil {
			t.Fatal(err)
		}
		if st.State != state || st.Size != size || st.BytesCompleted != completed {
			t.Errorf("State, Size, BytesCompleted = %s, %d, %d; want %s, %d, %d", st.State, st.Size, st.BytesCompleted, state, size, completed)
		}
		if got := done(); !slices.Equal(got, files) {
			t.Errorf("files have %v, want %v", got, files)
		}
	}
	if got := e.Skipped(hash); !slices.Equal(got, []int{1}) {
		t.Errorf("Skipped() = %v, want [1]", got)
	}
	want(engine.StateDownloading, 400, 0, 0, 0, 0)

	if err := e.Update(hash, func(st *engine.Status) { st.BytesCompleted, st.State = 400, engine.StateSeeding }); err != nil {
		t.Fatal(err)
	}
	want(engine.StateSeeding, 400, 400, 100, 0, 300)

	// Skipping c keeps its bytes; selecting b leaves the torrent to download.
	if err := e.SetFileSelection(ctx, hash, []int{2}); err != nil {
		t.Fatal(err)
	}
	want(engine.StateDownloading, 300, 100, 100, 0, 300)
	if got := e.Skipped(hash); !slices.Equal(got, []int{2}) {
		t.Errorf("Skipped() = %v, want [2]", got)
	}

	// Every file selected again: the padding counts in Size again.
	if err := e.SetFileSelection(ctx, hash, nil); err != nil {
		t.Fatal(err)
	}
	if got := e.Skipped(hash); got != nil {
		t.Errorf("Skipped() = %v, want nil", got)
	}
	if st, _ := e.Get(ctx, hash); st.Size != 650 || st.State != engine.StateDownloading {
		t.Errorf("State, Size with every file selected = %s, %d; want downloading, 650", st.State, st.Size)
	}
}

// TestGotMetadataSkipFiles applies the SkipFiles of a magnet link once the
// metadata is there, ignoring an index out of range.
func TestGotMetadataSkipFiles(t *testing.T) {
	ctx := t.Context()
	data, hash := enginetest.MultiFileTorrent("dir",
		enginetest.TorrentFile{Path: "a", Size: 100},
		enginetest.TorrentFile{Path: "b", Size: 200},
	)
	for _, tt := range []struct {
		name string
		skip []int
		want []int
	}{
		{"in range", []int{1, 5}, []int{1}},
		// Skipping every file would leave nothing: all are selected.
		{"all", []int{0, 1}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := fake.New()
			if _, err := e.Add(ctx, engine.AddRequest{Magnet: enginetest.Magnet(hash, ""), SavePath: "/dl", SkipFiles: tt.skip}); err != nil {
				t.Fatal(err)
			}
			if got := e.Skipped(hash); got != nil {
				t.Errorf("Skipped() before the metadata = %v, want nil", got)
			}
			if err := e.GotMetadata(hash, data); err != nil {
				t.Fatal(err)
			}
			if got := e.Skipped(hash); !slices.Equal(got, tt.want) {
				t.Errorf("Skipped() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAddInvalidTorrent(t *testing.T) {
	pieces := "6:pieces20:" + strings.Repeat("\x00", 20)
	for name, data := range map[string]string{
		"empty info":          "d4:infodee",
		"no name":             "d4:infod6:lengthi1e12:piece lengthi1e" + pieces + "ee",
		"no piece length":     "d4:infod6:lengthi1e4:name1:x" + pieces + "ee",
		"bad pieces length":   "d4:infod6:lengthi1e4:name1:x12:piece lengthi1e6:pieces3:abcee",
		"negative length":     "d4:infod6:lengthi-1e4:name1:x12:piece lengthi1e" + pieces + "ee",
		"no length nor files": "d4:infod4:name1:x12:piece lengthi1e" + pieces + "ee",
		"file without length": "d4:infod5:filesld4:pathl1:aeee4:name1:x12:piece lengthi1e" + pieces + "ee",
		"trailing data":       "d4:infod6:lengthi1e4:name1:x12:piece lengthi1e" + pieces + "eeXX",
		"string too long":     "d4:info99:x",
		"bad integer":         "d4:infod6:lengthi1x2e4:name1:x12:piece lengthi1e" + pieces + "ee",
		"too deep":            "d4:info" + strings.Repeat("l", 100) + strings.Repeat("e", 100) + "e",
		"not a dictionary":    "l4:infoe",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := fake.New().Add(t.Context(), engine.AddRequest{Torrent: []byte(data), SavePath: "/dl"})
			if !errors.Is(err, engine.ErrInvalidInput) {
				t.Errorf("Add(%q) error = %v, want ErrInvalidInput", data, err)
			}
		})
	}
}

func TestUpdate(t *testing.T) {
	ctx := t.Context()
	e := fake.New()
	hash := enginetest.Hash(t.Name())
	added, err := e.Add(ctx, engine.AddRequest{Magnet: enginetest.Magnet(hash, ""), SavePath: "/dl"})
	if err != nil {
		t.Fatal(err)
	}

	// The metadata arrives and the download finishes.
	err = e.Update(hash, func(st *engine.Status) {
		st.Name, st.Size, st.BytesCompleted, st.Progress = "done.iso", 100, 100, 1
		st.State = engine.StateSeeding
		st.SavePath, st.AddedAt = "/elsewhere", added.AddedAt.Add(1) // ignored
	})
	if err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	st, _ := e.Get(ctx, hash)
	if st.State != engine.StateSeeding || st.Name != "done.iso" || st.Progress != 1 {
		t.Errorf("after Update: %+v", st)
	}
	if st.SavePath != "/dl" || !st.AddedAt.Equal(added.AddedAt) {
		t.Errorf("Update changed SavePath or AddedAt: %q, %v", st.SavePath, st.AddedAt)
	}

	// With the metadata and every byte there, Resume after Pause gives seeding.
	if err := e.Pause(ctx, hash); err != nil {
		t.Fatal(err)
	}
	if err := e.Resume(ctx, hash); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.Get(ctx, hash); st.State != engine.StateSeeding {
		t.Errorf("State after Pause and Resume = %s, want seeding", st.State)
	}

	if err := e.Update(enginetest.Hash("missing"), func(*engine.Status) {}); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Update of a missing torrent error = %v, want ErrNotFound", err)
	}
}

func TestPauseZeroesRates(t *testing.T) {
	ctx := t.Context()
	e := fake.New()
	data, hash := enginetest.Torrent("rates.bin", 1000)
	if _, err := e.Add(ctx, engine.AddRequest{Torrent: data, SavePath: "/dl"}); err != nil {
		t.Fatal(err)
	}
	_ = e.Update(hash, func(st *engine.Status) { st.DownloadRate, st.UploadRate = 500, 200 })
	if err := e.Pause(ctx, hash); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.Get(ctx, hash); st.DownloadRate != 0 || st.UploadRate != 0 {
		t.Errorf("rates after Pause = %d, %d; want 0, 0", st.DownloadRate, st.UploadRate)
	}
}

func TestCancelledContext(t *testing.T) {
	e := fake.New()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	hash := enginetest.Hash(t.Name())
	if _, err := e.Add(ctx, engine.AddRequest{Magnet: enginetest.Magnet(hash, ""), SavePath: "/dl"}); !errors.Is(err, context.Canceled) {
		t.Errorf("Add with a cancelled context: error = %v, want context.Canceled", err)
	}
	if _, err := e.List(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("List with a cancelled context: error = %v, want context.Canceled", err)
	}
	if _, err := e.Get(ctx, hash); !errors.Is(err, context.Canceled) {
		t.Errorf("Get with a cancelled context: error = %v, want context.Canceled", err)
	}
}

func TestGotMetadata(t *testing.T) {
	ctx := t.Context()
	e := fake.New()
	defer e.Close() //nolint:errcheck // test cleanup
	data, hash := enginetest.Torrent("Debian.iso", 4096)
	if _, err := e.Add(ctx, engine.AddRequest{Magnet: enginetest.Magnet(hash, ""), SavePath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	other, _ := enginetest.Torrent("other.iso", 4096)
	if err := e.GotMetadata(hash, other); !errors.Is(err, engine.ErrInvalidInput) {
		t.Errorf("GotMetadata() with another torrent's file error = %v, want ErrInvalidInput", err)
	}
	if err := e.GotMetadata(enginetest.Hash("unknown"), data); err == nil {
		t.Error("GotMetadata() of an unknown torrent error = nil")
	}

	if err := e.GotMetadata(hash, data); err != nil {
		t.Fatalf("GotMetadata() error = %v", err)
	}
	st, err := e.Get(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != engine.StateDownloading || st.Name != "Debian.iso" || st.Size != 4096 {
		t.Errorf("status after GotMetadata = %+v, want downloading Debian.iso of 4096 bytes", st)
	}
	if mi, err := e.MetaInfo(ctx, hash); err != nil || string(mi) != string(data) {
		t.Errorf("MetaInfo() after GotMetadata = %d bytes, %v; want the .torrent file", len(mi), err)
	}

	// A paused magnet stays paused.
	data2, hash2 := enginetest.Torrent("paused.iso", 4096)
	if _, err := e.Add(ctx, engine.AddRequest{Magnet: enginetest.Magnet(hash2, ""), SavePath: t.TempDir(), Paused: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.GotMetadata(hash2, data2); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.Get(ctx, hash2); st.State != engine.StatePaused {
		t.Errorf("state of a paused magnet after GotMetadata = %s, want paused", st.State)
	}
}

// writeSized creates the file rel under dir with size bytes.
func writeSized(t *testing.T, dir, rel string, size int) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAddCompleted(t *testing.T) {
	info := "d5:filesld6:lengthi300e4:pathl5:a.txteed6:lengthi700e4:pathl3:sub5:b.txteee" +
		"4:name3:dir12:piece lengthi16384e6:pieces20:" + strings.Repeat("\x00", 20) + "e"
	data := []byte("d4:info" + info + "e")

	for _, tt := range []struct {
		name    string
		files   map[string]int // path under the save path: size
		paused  bool
		want    engine.State
		missing string // the file the error names
	}{
		{name: "all there", files: map[string]int{"dir/a.txt": 300, "dir/sub/b.txt": 700}, want: engine.StateSeeding},
		{name: "paused", files: map[string]int{"dir/a.txt": 300, "dir/sub/b.txt": 700}, paused: true, want: engine.StatePaused},
		{name: "part file", files: map[string]int{"dir/a.txt": 300, "dir/sub/b.txt.part": 700}, want: engine.StateSeeding},
		{name: "one gone", files: map[string]int{"dir/a.txt": 300}, want: engine.StateError, missing: "dir/sub/b.txt"},
		{name: "one short", files: map[string]int{"dir/a.txt": 299, "dir/sub/b.txt": 700}, want: engine.StateError, missing: "dir/a.txt"},
		{name: "paused and gone", paused: true, want: engine.StateError, missing: "dir/a.txt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for rel, size := range tt.files {
				writeSized(t, dir, rel, size)
			}
			st, err := fake.New().Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: dir, Paused: tt.paused, Completed: true})
			if err != nil {
				t.Fatalf("Add() error = %v", err)
			}
			if st.State != tt.want {
				t.Errorf("State = %s (%s), want %s", st.State, st.Error, tt.want)
			}
			if tt.missing == "" {
				if st.BytesCompleted != 1000 || st.Progress != 1 || st.Error != "" {
					t.Errorf("BytesCompleted, Progress, Error = %d, %v, %q; want 1000, 1, none", st.BytesCompleted, st.Progress, st.Error)
				}
				return
			}
			if want := engine.ErrFilesMissing.Error() + ": " + tt.missing; !strings.HasPrefix(st.Error, want) {
				t.Errorf("Error = %q, want it to start with %q", st.Error, want)
			}
			if st.BytesCompleted != 0 {
				t.Errorf("BytesCompleted = %d, want 0", st.BytesCompleted)
			}
		})
	}
}

func TestGotMetadataCompleted(t *testing.T) {
	data, hash := enginetest.Torrent("film.mkv", 1000)
	for _, tt := range []struct {
		name  string
		size  int // of the file on the disk; 0: none
		want  engine.State
		bytes int64
	}{
		{name: "files there", size: 1000, want: engine.StateSeeding, bytes: 1000},
		{name: "files gone", want: engine.StateError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.size > 0 {
				writeSized(t, dir, "film.mkv", tt.size)
			}
			e := fake.New()
			st, err := e.Add(t.Context(), engine.AddRequest{Magnet: enginetest.Magnet(hash, ""), SavePath: dir, Completed: true})
			if err != nil {
				t.Fatal(err)
			}
			if st.State != engine.StateMetadata {
				t.Fatalf("State before the metadata = %s, want %s", st.State, engine.StateMetadata)
			}
			if err := e.GotMetadata(hash, data); err != nil {
				t.Fatal(err)
			}
			st, err = e.Get(t.Context(), hash)
			if err != nil {
				t.Fatal(err)
			}
			if st.State != tt.want || st.BytesCompleted != tt.bytes {
				t.Errorf("after GotMetadata: State %s (%s), %d bytes; want %s, %d bytes", st.State, st.Error, st.BytesCompleted, tt.want, tt.bytes)
			}
		})
	}
}

func TestRateLimits(t *testing.T) {
	e := fake.New()
	t.Cleanup(func() { _ = e.Close() })
	if got := e.RateLimits(); got != (engine.RateLimits{}) {
		t.Errorf("RateLimits() of a new engine = %+v, want none", got)
	}
	want := engine.RateLimits{Download: 1000, Upload: 2000}
	if err := e.SetRateLimits(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	if err := e.SetRateLimits(t.Context(), engine.RateLimits{Download: -1}); err == nil {
		t.Fatal("SetRateLimits(-1) error = nil")
	}
	if got := e.RateLimits(); got != want {
		t.Errorf("RateLimits() = %+v, want %+v: a refused call changes nothing", got, want)
	}
}
