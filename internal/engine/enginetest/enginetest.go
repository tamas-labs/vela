package enginetest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

// NewEngine creates a fresh, empty engine for one test. It registers the
// engine's Close with t.Cleanup.
type NewEngine func(t *testing.T) engine.Engine

// Run runs the contract test against the engines made by newEngine. The
// tests use only magnet links and .torrent files without peers, so they need
// no network.
func Run(t *testing.T, newEngine NewEngine) {
	t.Helper()
	tests := []struct {
		name string
		fn   func(*testing.T, engine.Engine)
	}{
		{"AddMagnet", testAddMagnet},
		{"AddTorrent", testAddTorrent},
		{"AddPaused", testAddPaused},
		{"GetAndList", testGetAndList},
		{"AddDuplicate", testAddDuplicate},
		{"AddInvalid", testAddInvalid},
		{"NotFound", testNotFound},
		{"PauseResume", testPauseResume},
		{"Remove", testRemove},
		{"Concurrent", testConcurrent},
		{"AddedAt", testAddedAt},
		{"Completed", testCompleted},
		{"ErrorState", testErrorState},
		{"Verify", testVerify},
		{"Files", testFiles},
		{"FileSelection", testFileSelection},
		{"RateLimits", testRateLimits},
		{"Closed", testClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.fn(t, newEngine(t))
		})
	}
	t.Run("MetaInfo", func(t *testing.T) { testMetaInfo(t, newEngine) })
}

// mustAdd adds a torrent, and removes it at the end of t: it must not write
// into a directory of t.TempDir that is being deleted.
func mustAdd(t *testing.T, e engine.Engine, req engine.AddRequest) engine.Status {
	t.Helper()
	st, err := e.Add(t.Context(), req)
	if err != nil {
		t.Fatalf("Add(%s) error = %v", describe(req), err)
	}
	// It fails if the test removed the torrent or closed the engine.
	t.Cleanup(func() { _ = e.Remove(context.Background(), st.InfoHash, false) })
	return st
}

func mustGet(t *testing.T, e engine.Engine, hash engine.InfoHash) engine.Status {
	t.Helper()
	st, err := e.Get(t.Context(), hash)
	if err != nil {
		t.Fatalf("Get(%s) error = %v", hash, err)
	}
	return st
}

func describe(req engine.AddRequest) string {
	src := req.Magnet
	if len(req.Torrent) > 0 {
		src = fmt.Sprintf("%d-byte .torrent", len(req.Torrent))
	}
	return fmt.Sprintf("%s, SavePath %q, Paused %v", src, req.SavePath, req.Paused)
}

func hashes(list []engine.Status) []engine.InfoHash {
	out := make([]engine.InfoHash, len(list))
	for i, st := range list {
		out[i] = st.InfoHash
	}
	return out
}

func testAddMagnet(t *testing.T, e engine.Engine) {
	hash := Hash(t.Name())
	dir := t.TempDir()
	before := time.Now()
	st := mustAdd(t, e, engine.AddRequest{Magnet: Magnet(hash, "Magnet name"), SavePath: dir})
	after := time.Now()

	if st.InfoHash != hash {
		t.Errorf("InfoHash = %s, want %s", st.InfoHash, hash)
	}
	if st.State != engine.StateMetadata {
		t.Errorf("State = %s, want %s: Add must not wait for the metadata", st.State, engine.StateMetadata)
	}
	if st.Name != "Magnet name" {
		t.Errorf("Name = %q, want the display name of the magnet link", st.Name)
	}
	if st.Size != 0 || st.BytesCompleted != 0 || st.Progress != 0 {
		t.Errorf("Size, BytesCompleted, Progress = %d, %d, %v; want zeros before the metadata", st.Size, st.BytesCompleted, st.Progress)
	}
	if st.SavePath != dir {
		t.Errorf("SavePath = %q, want %q", st.SavePath, dir)
	}
	if st.AddedAt.Before(before.Truncate(time.Second)) || st.AddedAt.After(after) {
		t.Errorf("AddedAt = %v, want between %v and %v", st.AddedAt, before, after)
	}
}

func testAddTorrent(t *testing.T, e engine.Engine) {
	data, hash := Torrent("file.bin", 100_000)
	st := mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir()})

	if st.InfoHash != hash {
		t.Errorf("InfoHash = %s, want %s", st.InfoHash, hash)
	}
	if st.State != engine.StateDownloading {
		t.Errorf("State = %s, want %s: a .torrent carries the metadata", st.State, engine.StateDownloading)
	}
	if st.Name != "file.bin" || st.Size != 100_000 {
		t.Errorf("Name, Size = %q, %d; want %q, %d", st.Name, st.Size, "file.bin", 100_000)
	}
	if st.BytesCompleted != 0 || st.Progress != 0 || st.BytesUploaded != 0 {
		t.Errorf("BytesCompleted, Progress, BytesUploaded = %d, %v, %d; want zeros", st.BytesCompleted, st.Progress, st.BytesUploaded)
	}
	if st.TrackerMessage != "" {
		t.Errorf("TrackerMessage = %q, want none for a torrent without a tracker", st.TrackerMessage)
	}
}

func testAddPaused(t *testing.T, e engine.Engine) {
	data, _ := Torrent("paused.bin", 1000)
	for _, req := range []engine.AddRequest{
		{Magnet: Magnet(Hash(t.Name()), ""), SavePath: t.TempDir(), Paused: true},
		{Torrent: data, SavePath: t.TempDir(), Paused: true},
	} {
		st := mustAdd(t, e, req)
		if st.State != engine.StatePaused {
			t.Errorf("Add(%s): State = %s, want %s", describe(req), st.State, engine.StatePaused)
		}
		if got := mustGet(t, e, st.InfoHash).State; got != engine.StatePaused {
			t.Errorf("Get after Add(%s): State = %s, want %s", describe(req), got, engine.StatePaused)
		}
	}
}

func testGetAndList(t *testing.T, e engine.Engine) {
	list, err := e.List(t.Context())
	if err != nil || len(list) != 0 {
		t.Fatalf("List() on an empty engine = %v, %v; want empty", list, err)
	}

	dir := t.TempDir()
	first := mustAdd(t, e, engine.AddRequest{Magnet: Magnet(Hash(t.Name()), "first"), SavePath: dir})
	data, _ := Torrent("second.bin", 5000)
	second := mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: dir})

	for _, added := range []engine.Status{first, second} {
		got := mustGet(t, e, added.InfoHash)
		if got.InfoHash != added.InfoHash || got.Name != added.Name || got.SavePath != added.SavePath || got.State != added.State {
			t.Errorf("Get(%s) = %+v, want it to match the result of Add %+v", added.InfoHash, got, added)
		}
		if !got.AddedAt.Equal(added.AddedAt) {
			t.Errorf("Get(%s).AddedAt = %v, want %v as returned by Add", added.InfoHash, got.AddedAt, added.AddedAt)
		}
	}

	list, err = e.List(t.Context())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if got, want := hashes(list), []engine.InfoHash{first.InfoHash, second.InfoHash}; !equalHashes(got, want) {
		t.Errorf("List() = %v, want %v (in the order they were added)", got, want)
	}
}

func equalHashes(a, b []engine.InfoHash) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func testAddDuplicate(t *testing.T, e engine.Engine) {
	dir := t.TempDir()
	magnet := Magnet(Hash(t.Name()), "")
	mustAdd(t, e, engine.AddRequest{Magnet: magnet, SavePath: dir})
	if _, err := e.Add(t.Context(), engine.AddRequest{Magnet: magnet, SavePath: dir}); !errors.Is(err, engine.ErrAlreadyExists) {
		t.Errorf("Add of the same magnet again: error = %v, want ErrAlreadyExists", err)
	}

	// The same info hash as a .torrent file and then as a magnet link.
	data, hash := Torrent("dup.bin", 1000)
	mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: dir})
	if _, err := e.Add(t.Context(), engine.AddRequest{Magnet: Magnet(hash, ""), SavePath: t.TempDir()}); !errors.Is(err, engine.ErrAlreadyExists) {
		t.Errorf("Add of a magnet for an added .torrent: error = %v, want ErrAlreadyExists", err)
	}

	list, err := e.List(t.Context())
	if err != nil || len(list) != 2 {
		t.Errorf("List() after duplicates = %d torrents, %v; want 2", len(list), err)
	}
}

func testAddInvalid(t *testing.T, e engine.Engine) {
	dir := t.TempDir()
	magnet := Magnet(Hash(t.Name()), "")
	data, _ := Torrent("x.bin", 1000)

	for name, req := range map[string]engine.AddRequest{
		"no source":               {SavePath: dir},
		"both sources":            {Magnet: magnet, Torrent: data, SavePath: dir},
		"empty SavePath":          {Magnet: magnet},
		"relative SavePath":       {Magnet: magnet, SavePath: "downloads"},
		"not a magnet link":       {Magnet: "https://example.com/x.torrent", SavePath: dir},
		"magnet without xt":       {Magnet: "magnet:?dn=x", SavePath: dir},
		"magnet with a bad hash":  {Magnet: "magnet:?xt=urn:btih:xyz", SavePath: dir},
		"not bencoded":            {Torrent: []byte("not a torrent"), SavePath: dir},
		"torrent without info":    {Torrent: []byte("d3:foo3:bare"), SavePath: dir},
		"truncated .torrent file": {Torrent: data[:len(data)-10], SavePath: dir},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := e.Add(t.Context(), req); !errors.Is(err, engine.ErrInvalidInput) {
				t.Errorf("Add(%s) error = %v, want ErrInvalidInput", describe(req), err)
			}
		})
	}

	list, err := e.List(t.Context())
	if err != nil || len(list) != 0 {
		t.Errorf("List() after invalid adds = %d torrents, %v; want none", len(list), err)
	}
}

func testNotFound(t *testing.T, e engine.Engine) {
	ctx := t.Context()
	hash := Hash(t.Name())
	mustAdd(t, e, engine.AddRequest{Magnet: Magnet(Hash("another"), ""), SavePath: t.TempDir()})

	if _, err := e.Get(ctx, hash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Get error = %v, want ErrNotFound", err)
	}
	if err := e.Pause(ctx, hash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Pause error = %v, want ErrNotFound", err)
	}
	if err := e.Resume(ctx, hash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Resume error = %v, want ErrNotFound", err)
	}
	if _, err := e.Files(ctx, hash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Files error = %v, want ErrNotFound", err)
	}
	if err := e.Verify(ctx, hash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Verify error = %v, want ErrNotFound", err)
	}
	for _, deleteFiles := range []bool{false, true} {
		if err := e.Remove(ctx, hash, deleteFiles); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("Remove(deleteFiles=%v) error = %v, want ErrNotFound", deleteFiles, err)
		}
	}
}

// testClosed checks that every method returns ErrClosed after Close, so the
// caller can tell a closed engine from a failure.
func testClosed(t *testing.T, e engine.Engine) {
	ctx := t.Context()
	data, hash := Torrent("closed.bin", 1000)
	mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir()})
	if !e.Available() {
		t.Error("Available = false on a running engine")
	}
	info := e.Info()
	if info.Name == "" || info.Version == "" {
		t.Errorf("Info = %+v, want a name and a version", info)
	}
	if err := e.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}
	if e.Available() {
		t.Error("Available = true after Close")
	}
	if got := e.Info(); got != info {
		t.Errorf("Info after Close = %+v, want %+v as before", got, info)
	}

	other, _ := Torrent("other.bin", 1000)
	if _, err := e.Add(ctx, engine.AddRequest{Torrent: other, SavePath: t.TempDir()}); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("Add error = %v, want ErrClosed", err)
	}
	if _, err := e.Get(ctx, hash); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("Get error = %v, want ErrClosed", err)
	}
	if _, err := e.List(ctx); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("List error = %v, want ErrClosed", err)
	}
	if err := e.Pause(ctx, hash); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("Pause error = %v, want ErrClosed", err)
	}
	if err := e.Resume(ctx, hash); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("Resume error = %v, want ErrClosed", err)
	}
	if err := e.Verify(ctx, hash); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("Verify error = %v, want ErrClosed", err)
	}
	if err := e.Remove(ctx, hash, false); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("Remove error = %v, want ErrClosed", err)
	}
	if _, err := e.MetaInfo(ctx, hash); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("MetaInfo error = %v, want ErrClosed", err)
	}
	if _, err := e.Files(ctx, hash); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("Files error = %v, want ErrClosed", err)
	}
	if err := e.SetRateLimits(ctx, engine.RateLimits{Download: 1 << 20}); !errors.Is(err, engine.ErrClosed) {
		t.Errorf("SetRateLimits error = %v, want ErrClosed", err)
	}
}

// testRateLimits checks that SetRateLimits takes no limit (0) and positive
// limits, also with torrents running, and refuses negative ones. That the
// limits slow the transfers down is for the integration tests of each
// engine: the contract test moves no data.
func testRateLimits(t *testing.T, e engine.Engine) {
	ctx := t.Context()
	data, _ := Torrent("limited.bin", 1000)
	mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir()})
	for _, l := range []engine.RateLimits{
		{Download: 1 << 20, Upload: 512 << 10},
		{Download: 1},
		{Upload: 1},
		{},
	} {
		if err := e.SetRateLimits(ctx, l); err != nil {
			t.Errorf("SetRateLimits(%+v) error = %v", l, err)
		}
	}
	for _, l := range []engine.RateLimits{{Download: -1}, {Upload: -1}} {
		if err := e.SetRateLimits(ctx, l); !errors.Is(err, engine.ErrInvalidInput) {
			t.Errorf("SetRateLimits(%+v) error = %v, want ErrInvalidInput", l, err)
		}
	}
}

func testPauseResume(t *testing.T, e engine.Engine) {
	ctx := t.Context()
	data, hash := Torrent("pause.bin", 1000)
	mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir()})

	for i := range 2 { // the second call must be a no-op
		if err := e.Pause(ctx, hash); err != nil {
			t.Fatalf("Pause #%d error = %v", i+1, err)
		}
		if got := mustGet(t, e, hash).State; got != engine.StatePaused {
			t.Errorf("State after Pause #%d = %s, want %s", i+1, got, engine.StatePaused)
		}
	}
	for i := range 2 {
		if err := e.Resume(ctx, hash); err != nil {
			t.Fatalf("Resume #%d error = %v", i+1, err)
		}
		if got := mustGet(t, e, hash).State; got != engine.StateDownloading {
			t.Errorf("State after Resume #%d = %s, want %s", i+1, got, engine.StateDownloading)
		}
	}

	// A paused magnet goes back to waiting for its metadata.
	magnet := mustAdd(t, e, engine.AddRequest{Magnet: Magnet(Hash(t.Name()), ""), SavePath: t.TempDir(), Paused: true})
	if err := e.Resume(ctx, magnet.InfoHash); err != nil {
		t.Fatalf("Resume of a paused magnet error = %v", err)
	}
	if got := mustGet(t, e, magnet.InfoHash).State; got != engine.StateMetadata {
		t.Errorf("State of a resumed magnet = %s, want %s", got, engine.StateMetadata)
	}
}

func testRemove(t *testing.T, e engine.Engine) {
	ctx := t.Context()
	dir := t.TempDir()
	kept := mustAdd(t, e, engine.AddRequest{Magnet: Magnet(Hash(t.Name()), ""), SavePath: dir})
	data, _ := Torrent("remove.bin", 1000)
	removed := mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: dir})
	data2, _ := Torrent("remove-files.bin", 1000)
	removedFiles := mustAdd(t, e, engine.AddRequest{Torrent: data2, SavePath: dir})

	if err := e.Remove(ctx, removed.InfoHash, false); err != nil {
		t.Fatalf("Remove(deleteFiles=false) error = %v", err)
	}
	if err := e.Remove(ctx, removedFiles.InfoHash, true); err != nil {
		t.Fatalf("Remove(deleteFiles=true) error = %v", err)
	}

	for _, hash := range []engine.InfoHash{removed.InfoHash, removedFiles.InfoHash} {
		if _, err := e.Get(ctx, hash); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("Get after Remove: error = %v, want ErrNotFound", err)
		}
		if err := e.Remove(ctx, hash, false); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("second Remove: error = %v, want ErrNotFound", err)
		}
	}
	list, err := e.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if got, want := hashes(list), []engine.InfoHash{kept.InfoHash}; !equalHashes(got, want) {
		t.Errorf("List() after Remove = %v, want %v", got, want)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("SavePath after Remove(deleteFiles=true): %v; it must never be deleted", err)
	}

	// A removed torrent can be added again.
	mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: dir})
}

func testConcurrent(t *testing.T, e engine.Engine) {
	const n = 8
	dir := t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, 2*n)
	for i := range n {
		wg.Go(func() {
			hash := Hash(fmt.Sprintf("%s-%d", t.Name(), i))
			if _, err := e.Add(t.Context(), engine.AddRequest{Magnet: Magnet(hash, ""), SavePath: dir}); err != nil {
				errs <- fmt.Errorf("add #%d: %w", i, err)
			}
			if _, err := e.List(t.Context()); err != nil {
				errs <- fmt.Errorf("list #%d: %w", i, err)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	list, err := e.List(t.Context())
	if err != nil || len(list) != n {
		t.Errorf("List() after %d concurrent adds = %d torrents, %v", n, len(list), err)
	}
}

func testMetaInfo(t *testing.T, newEngine NewEngine) {
	ctx := t.Context()
	e := newEngine(t)
	data, hash := Torrent("meta.bin", 50_000)
	mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir()})
	magnet := mustAdd(t, e, engine.AddRequest{Magnet: Magnet(Hash(t.Name()), "waiting"), SavePath: t.TempDir()})

	if mi, err := e.MetaInfo(ctx, magnet.InfoHash); err != nil || mi != nil {
		t.Errorf("MetaInfo of a magnet without metadata = %d bytes, %v; want nil, nil", len(mi), err)
	}
	if _, err := e.MetaInfo(ctx, Hash("unknown")); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("MetaInfo of an unknown torrent error = %v, want ErrNotFound", err)
	}

	mi, err := e.MetaInfo(ctx, hash)
	if err != nil || len(mi) == 0 {
		t.Fatalf("MetaInfo of a .torrent = %d bytes, %v; want the metainfo", len(mi), err)
	}
	// The metainfo restores the same torrent in another engine. Both may be
	// on top of the same torrent client, so it is removed from the first.
	if err := e.Remove(ctx, hash, false); err != nil {
		t.Fatalf("Remove error = %v", err)
	}
	st := mustAdd(t, newEngine(t), engine.AddRequest{Torrent: mi, SavePath: t.TempDir()})
	if st.InfoHash != hash || st.Name != "meta.bin" || st.Size != 50_000 {
		t.Errorf("Add of the metainfo = %s %q %d bytes, want %s %q %d bytes", st.InfoHash, st.Name, st.Size, hash, "meta.bin", 50_000)
	}
}

// testFiles lists the files of torrents: none while a magnet link waits for
// its metadata, then every file but the padding, in the order of the
// metadata, with its path under the save path.
func testFiles(t *testing.T, e engine.Engine) {
	ctx := t.Context()
	files := func(t *testing.T, hash engine.InfoHash) []engine.File {
		t.Helper()
		list, err := e.Files(ctx, hash)
		if err != nil {
			t.Fatalf("Files(%s) error = %v", hash, err)
		}
		for _, f := range list {
			if f.BytesCompleted < 0 || f.BytesCompleted > f.Size {
				t.Errorf("Files(%s): %s has BytesCompleted %d, want 0 to its size %d", hash, f.Path, f.BytesCompleted, f.Size)
			}
		}
		return list
	}
	wantPaths := func(t *testing.T, got []engine.File, want []engine.File) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("Files() = %+v, want %+v", got, want)
		}
		for i := range want {
			if got[i].Path != want[i].Path || got[i].Size != want[i].Size {
				t.Errorf("Files()[%d] = %s, %d bytes; want %s, %d bytes", i, got[i].Path, got[i].Size, want[i].Path, want[i].Size)
			}
		}
	}

	t.Run("magnet without metadata", func(t *testing.T) {
		st := mustAdd(t, e, engine.AddRequest{Magnet: Magnet(Hash(t.Name()), "waiting"), SavePath: t.TempDir()})
		if got := files(t, st.InfoHash); len(got) != 0 {
			t.Errorf("Files() = %+v, want an empty list before the metadata", got)
		}
	})

	t.Run("single file", func(t *testing.T) {
		data, hash := Torrent("single.bin", 50_000)
		mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir()})
		got := files(t, hash)
		wantPaths(t, got, []engine.File{{Path: "single.bin", Size: 50_000}})
		if len(got) == 1 && got[0].BytesCompleted != 0 {
			t.Errorf("BytesCompleted = %d, want 0 without any data", got[0].BytesCompleted)
		}
	})

	t.Run("multi-file", func(t *testing.T) {
		data, hash := MultiFileTorrent("album",
			TorrentFile{Path: "cover.jpg", Size: 1000},
			TorrentFile{Path: ".pad/15384", Size: pieceLength - 1000, Padding: true},
			TorrentFile{Path: "disc 1/01.flac", Size: 40_000},
			TorrentFile{Path: "empty.txt", Size: 0},
		)
		// A paused torrent lists its files too.
		mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir(), Paused: true})
		wantPaths(t, files(t, hash), []engine.File{
			{Path: "album/cover.jpg", Size: 1000},
			{Path: "album/disc 1/01.flac", Size: 40_000},
			{Path: "album/empty.txt", Size: 0},
		})
	})
}

func testAddedAt(t *testing.T, e engine.Engine) {
	at := time.Date(2024, 3, 1, 12, 30, 0, 0, time.UTC)
	data, _ := Torrent("restored.bin", 1000)
	for _, req := range []engine.AddRequest{
		{Torrent: data, SavePath: t.TempDir(), AddedAt: at},
		{Magnet: Magnet(Hash(t.Name()), ""), SavePath: t.TempDir(), AddedAt: at, Paused: true},
	} {
		st := mustAdd(t, e, req)
		if !st.AddedAt.Equal(at) {
			t.Errorf("Add(%s).AddedAt = %v, want %v", describe(req), st.AddedAt, at)
		}
		if got := mustGet(t, e, st.InfoHash).AddedAt; !got.Equal(at) {
			t.Errorf("Get after Add(%s): AddedAt = %v, want %v", describe(req), got, at)
		}
	}
}

// testCompleted adds torrents whose download finished before: the engine
// downloads nothing for one whose files are gone.
func testCompleted(t *testing.T, e engine.Engine) {
	const size = 50_000
	wantMissing := func(t *testing.T, st engine.Status, file string) {
		t.Helper()
		if st.State != engine.StateError || !strings.HasPrefix(st.Error, engine.ErrFilesMissing.Error()) {
			t.Errorf("State, Error = %s, %q; want %s and an error that starts with %q", st.State, st.Error, engine.StateError, engine.ErrFilesMissing)
		}
		if !strings.Contains(st.Error, file) {
			t.Errorf("Error = %q, want it to name %s", st.Error, file)
		}
		if st.BytesCompleted != 0 {
			t.Errorf("BytesCompleted = %d, want 0", st.BytesCompleted)
		}
	}

	t.Run("files gone", func(t *testing.T) {
		for _, paused := range []bool{false, true} {
			name := fmt.Sprintf("gone-%v.bin", paused)
			data, hash := Torrent(name, size)
			st := mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir(), Completed: true, Paused: paused})
			wantMissing(t, st, name)
			wantMissing(t, mustGet(t, e, hash), name)
		}
	})

	t.Run("file too short", func(t *testing.T) {
		dir := t.TempDir()
		data, hash := Torrent("short.bin", size)
		writeSparse(t, filepath.Join(dir, "short.bin"), size-1)
		wantMissing(t, mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: dir, Completed: true}), "short.bin")
		wantMissing(t, mustGet(t, e, hash), "short.bin")
	})

	t.Run("files there", func(t *testing.T) {
		dir := t.TempDir()
		data, hash := Torrent("there.bin", size)
		writeSparse(t, filepath.Join(dir, "there.bin"), size)
		mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: dir, Completed: true})
		if st := mustGet(t, e, hash); st.State == engine.StateError {
			t.Errorf("State = %s (%s), want no error: every file is there", st.State, st.Error)
		}
	})

	t.Run("magnet", func(t *testing.T) {
		// The files are checked once the metadata is there.
		st := mustAdd(t, e, engine.AddRequest{Magnet: Magnet(Hash(t.Name()), ""), SavePath: t.TempDir(), Completed: true})
		if st.State != engine.StateMetadata {
			t.Errorf("State = %s, want %s", st.State, engine.StateMetadata)
		}
	})
}

// testErrorState stops torrents with an error, a completed torrent whose
// files are gone: Pause leaves them in StateError with their error, and
// Resume clears the error and starts them again.
func testErrorState(t *testing.T, e engine.Engine) {
	ctx := t.Context()
	// failed adds a completed torrent without its files and returns its
	// hash and error.
	failed := func(t *testing.T, paused bool) (engine.InfoHash, string) {
		t.Helper()
		data, hash := Torrent(fmt.Sprintf("%s.bin", strings.ReplaceAll(t.Name(), "/", "-")), 50_000)
		st := mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir(), Completed: true, Paused: paused})
		if st.State != engine.StateError || st.Error == "" {
			t.Fatalf("State, Error after Add = %s, %q; want %s and an error", st.State, st.Error, engine.StateError)
		}
		return hash, st.Error
	}
	wantResumed := func(t *testing.T, hash engine.InfoHash, when string) {
		t.Helper()
		if st := mustGet(t, e, hash); st.State != engine.StateDownloading || st.Error != "" {
			t.Errorf("State, Error %s = %s, %q; want %s and no error: Resume clears the error", when, st.State, st.Error, engine.StateDownloading)
		}
	}

	t.Run("resume", func(t *testing.T) {
		hash, _ := failed(t, false)
		for i := range 2 { // the second call must be a no-op
			if err := e.Resume(ctx, hash); err != nil {
				t.Fatalf("Resume #%d error = %v", i+1, err)
			}
			wantResumed(t, hash, fmt.Sprintf("after Resume #%d", i+1))
		}
	})

	t.Run("pause", func(t *testing.T) {
		hash, msg := failed(t, false)
		for i := range 2 {
			if err := e.Pause(ctx, hash); err != nil {
				t.Fatalf("Pause #%d error = %v", i+1, err)
			}
			st := mustGet(t, e, hash)
			if st.State != engine.StateError || st.Error != msg {
				t.Errorf("State, Error after Pause #%d = %s, %q; want %s, %q: Pause keeps the error", i+1, st.State, st.Error, engine.StateError, msg)
			}
			if st.DownloadRate != 0 || st.UploadRate != 0 {
				t.Errorf("rates after Pause #%d = %d, %d; want 0, 0", i+1, st.DownloadRate, st.UploadRate)
			}
		}
		if err := e.Resume(ctx, hash); err != nil {
			t.Fatalf("Resume error = %v", err)
		}
		wantResumed(t, hash, "after Pause and Resume")
	})

	t.Run("added paused", func(t *testing.T) {
		hash, _ := failed(t, true)
		if err := e.Resume(ctx, hash); err != nil {
			t.Fatalf("Resume error = %v", err)
		}
		wantResumed(t, hash, "after Resume")
	})
}

// testVerify checks torrents again: Verify clears the error as Resume does
// but keeps the pause, and returns before the check ends. Remove stops a
// running check; Close stops the others (the cleanup closes the engine
// while they may still run).
func testVerify(t *testing.T, e engine.Engine) {
	ctx := t.Context()
	// failed adds a completed torrent without its files, as testErrorState.
	failed := func(t *testing.T, paused bool) engine.InfoHash {
		t.Helper()
		data, hash := Torrent(strings.ReplaceAll(t.Name(), "/", "-")+".bin", 500_000)
		st := mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir(), Completed: true, Paused: paused})
		if st.State != engine.StateError {
			t.Fatalf("State after Add = %s, want %s", st.State, engine.StateError)
		}
		return hash
	}
	verify := func(t *testing.T, hash engine.InfoHash, times int) {
		t.Helper()
		for i := range times {
			if err := e.Verify(ctx, hash); err != nil {
				t.Fatalf("Verify #%d error = %v", i+1, err)
			}
		}
	}
	want := func(t *testing.T, hash engine.InfoHash, state engine.State, when string) {
		t.Helper()
		if st := mustGet(t, e, hash); st.State != state || st.Error != "" {
			t.Errorf("State, Error %s = %s, %q; want %s and no error", when, st.State, st.Error, state)
		}
	}

	t.Run("error", func(t *testing.T) {
		hash := failed(t, false)
		// The second call while the first check may still run is no error.
		verify(t, hash, 2)
		// The files are missing, so the check cannot find the torrent
		// complete.
		want(t, hash, engine.StateDownloading, "after Verify")
	})

	t.Run("paused", func(t *testing.T) {
		hash := failed(t, true)
		verify(t, hash, 1)
		want(t, hash, engine.StatePaused, "after Verify")
		if err := e.Resume(ctx, hash); err != nil {
			t.Fatalf("Resume error = %v", err)
		}
		want(t, hash, engine.StateDownloading, "after Verify and Resume")
	})

	t.Run("paused after the error", func(t *testing.T) {
		hash := failed(t, false)
		if err := e.Pause(ctx, hash); err != nil {
			t.Fatalf("Pause error = %v", err)
		}
		verify(t, hash, 1)
		want(t, hash, engine.StatePaused, "after Pause and Verify")
	})

	t.Run("running", func(t *testing.T) {
		data, hash := Torrent("verify-running.bin", 500_000)
		mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir()})
		verify(t, hash, 1)
		want(t, hash, engine.StateDownloading, "after Verify")
	})

	t.Run("magnet", func(t *testing.T) {
		hash := Hash(t.Name())
		mustAdd(t, e, engine.AddRequest{Magnet: Magnet(hash, ""), SavePath: t.TempDir()})
		verify(t, hash, 1)
		want(t, hash, engine.StateMetadata, "after Verify")
	})

	t.Run("remove", func(t *testing.T) {
		hash := failed(t, false)
		verify(t, hash, 1)
		if err := e.Remove(ctx, hash, true); err != nil {
			t.Fatalf("Remove right after Verify error = %v", err)
		}
		if _, err := e.Get(ctx, hash); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("Get after Remove error = %v, want ErrNotFound", err)
		}
	})
}

// writeSparse creates a file of size bytes that takes no space on the disk.
func writeSparse(t *testing.T, path string, size int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// selectionTimeout bounds how long an engine may take to find the data of
// a torrent on the disk complete: it may hash the pieces in the background.
const selectionTimeout = 30 * time.Second

// waitState polls Get until the torrent is in state, and returns its status.
func waitState(t *testing.T, e engine.Engine, hash engine.InfoHash, state engine.State) engine.Status {
	t.Helper()
	deadline := time.Now().Add(selectionTimeout)
	for {
		st := mustGet(t, e, hash)
		if st.State == state {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("torrent %s is not %s in time: %+v", hash, state, st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// writeData writes the files of a torrent of DataTorrent named name under
// dir, with their content: each is complete.
func writeData(t *testing.T, dir, name string, files ...TorrentFile) {
	t.Helper()
	for _, f := range files {
		path := filepath.Join(dir, name, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, FileData(f.Path, f.Size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// testFileSelection skips files of torrents: Files tells which are
// selected, the status counts only those, and a torrent whose selected
// files are complete seeds while the skipped ones are not complete. The
// data is on the disk from the start, as for a torrent restored with
// AddRequest.Completed, so no peer is needed.
func testFileSelection(t *testing.T, e engine.Engine) {
	ctx := t.Context()
	a := TorrentFile{Path: "a.bin", Size: 2 * pieceLength}
	b := TorrentFile{Path: "sub/b.bin", Size: 2 * pieceLength}
	c := TorrentFile{Path: "c.bin", Size: pieceLength}
	// The files end at piece boundaries, so no piece is shared by two.
	files := []TorrentFile{a, b, c}

	selected := func(t *testing.T, hash engine.InfoHash) []engine.File {
		t.Helper()
		list, err := e.Files(ctx, hash)
		if err != nil {
			t.Fatalf("Files() error = %v", err)
		}
		return list
	}
	wantSelected := func(t *testing.T, hash engine.InfoHash, want ...bool) {
		t.Helper()
		got := selected(t, hash)
		if len(got) != len(want) {
			t.Fatalf("Files() = %+v, want %d files", got, len(want))
		}
		for i := range want {
			if got[i].Selected != want[i] {
				t.Errorf("Files()[%d] (%s).Selected = %v, want %v", i, got[i].Path, got[i].Selected, want[i])
			}
		}
	}
	setSkip := func(t *testing.T, hash engine.InfoHash, skip ...int) {
		t.Helper()
		if err := e.SetFileSelection(ctx, hash, skip); err != nil {
			t.Fatalf("SetFileSelection(%v) error = %v", skip, err)
		}
	}

	t.Run("select", func(t *testing.T) {
		data, hash := MultiFileTorrent("select", a,
			TorrentFile{Path: ".pad/1", Size: 1, Padding: true}, b, c)
		mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir(), Paused: true})
		wantSelected(t, hash, true, true, true)
		full := mustGet(t, e, hash).Size

		setSkip(t, hash, 1)
		wantSelected(t, hash, true, false, true)
		if got, want := mustGet(t, e, hash).Size, a.Size+c.Size; got != want {
			t.Errorf("Size with b.bin skipped = %d, want %d: only the selected files count", got, want)
		}
		setSkip(t, hash, 0, 2)
		wantSelected(t, hash, false, true, false)

		setSkip(t, hash)
		wantSelected(t, hash, true, true, true)
		if got := mustGet(t, e, hash).Size; got != full {
			t.Errorf("Size with every file selected = %d, want %d", got, full)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		data, hash := MultiFileTorrent("invalid", files...)
		mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: t.TempDir(), Paused: true})
		setSkip(t, hash, 2)
		for _, skip := range [][]int{{3}, {-1}, {0, 1, 2}} {
			if err := e.SetFileSelection(ctx, hash, skip); !errors.Is(err, engine.ErrInvalidInput) {
				t.Errorf("SetFileSelection(%v) error = %v, want ErrInvalidInput", skip, err)
			}
		}
		// A refused selection changes nothing.
		wantSelected(t, hash, true, true, false)

		if err := e.SetFileSelection(ctx, Hash("unknown"), nil); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("SetFileSelection of an unknown torrent error = %v, want ErrNotFound", err)
		}
		magnet := mustAdd(t, e, engine.AddRequest{Magnet: Magnet(Hash(t.Name()), ""), SavePath: t.TempDir()})
		if err := e.SetFileSelection(ctx, magnet.InfoHash, []int{0}); !errors.Is(err, engine.ErrMetadataPending) {
			t.Errorf("SetFileSelection before the metadata error = %v, want ErrMetadataPending", err)
		}

		other, _ := MultiFileTorrent("invalid-add", files...)
		if _, err := e.Add(ctx, engine.AddRequest{Torrent: other, SavePath: t.TempDir(), SkipFiles: []int{3}}); !errors.Is(err, engine.ErrInvalidInput) {
			t.Errorf("Add with SkipFiles out of range error = %v, want ErrInvalidInput", err)
		}
		// A magnet link's files are not known yet: they are checked later.
		mustAdd(t, e, engine.AddRequest{Magnet: Magnet(Hash(t.Name()+"skip"), ""), SavePath: t.TempDir(), SkipFiles: []int{3}})
	})

	t.Run("skipped not downloaded", func(t *testing.T) {
		dir := t.TempDir()
		data, hash := DataTorrent("skipped", files...)
		// The skipped file is not there: only the selected ones are checked.
		writeData(t, dir, "skipped", a, c)
		st := mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: dir, Completed: true, SkipFiles: []int{1}})
		if st.State == engine.StateError {
			t.Fatalf("State after Add = %s (%s), want no error: the selected files are there", st.State, st.Error)
		}
		st = waitState(t, e, hash, engine.StateSeeding)
		if size := a.Size + c.Size; st.Size != size || st.BytesCompleted != size || st.Progress != 1 {
			t.Errorf("Size, BytesCompleted, Progress = %d, %d, %v; want %d, %d, 1: the selected files are complete", st.Size, st.BytesCompleted, st.Progress, size, size)
		}
		list := selected(t, hash)
		if len(list) != 3 || list[1].Selected || list[1].BytesCompleted >= list[1].Size {
			t.Errorf("Files() = %+v, want b.bin skipped and not complete", list)
		}

		// Selected again, the missing file is downloaded again.
		setSkip(t, hash)
		if st := mustGet(t, e, hash); st.State != engine.StateDownloading || st.Size != a.Size+b.Size+c.Size {
			t.Errorf("State, Size with every file selected = %s, %d; want %s, %d", st.State, st.Size, engine.StateDownloading, a.Size+b.Size+c.Size)
		}
	})

	t.Run("skip keeps data", func(t *testing.T) {
		dir := t.TempDir()
		data, hash := DataTorrent("kept", files...)
		writeData(t, dir, "kept", files...)
		mustAdd(t, e, engine.AddRequest{Torrent: data, SavePath: dir, Completed: true})
		waitState(t, e, hash, engine.StateSeeding)

		setSkip(t, hash, 1)
		if st := mustGet(t, e, hash); st.State != engine.StateSeeding {
			t.Errorf("State with b.bin skipped = %s, want %s", st.State, engine.StateSeeding)
		}
		if list := selected(t, hash); len(list) != 3 || list[1].BytesCompleted != b.Size {
			t.Errorf("Files() = %+v, want b.bin still complete: skipping a file deletes nothing", list)
		}
		if _, err := os.Stat(filepath.Join(dir, "kept", "sub", "b.bin")); err != nil {
			t.Errorf("b.bin after it was skipped: %v", err)
		}
	})
}
