package sqlite

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"testing/fstest"
	"time"

	"github.com/tamas-labs/vela/internal/store"
)

// watchFile returns a processed file at path, with times outside UTC and
// with nanoseconds.
func watchFile(path string) store.WatchFile {
	return store.WatchFile{
		Path:        path,
		Size:        1234,
		ModTime:     time.Date(2026, 12, 20, 10, 11, 12, 987654321, budapest()),
		InfoHash:    hash(7),
		Result:      "added",
		ProcessedAt: added(),
	}
}

// getWatchFile returns the stored file at path.
func getWatchFile(t *testing.T, db *DB, path string) store.WatchFile {
	t.Helper()
	f, err := db.GetWatchFile(t.Context(), path)
	if err != nil {
		t.Fatalf("GetWatchFile(%q) error = %v", path, err)
	}
	return f
}

// wantWatchFile fails unless got is want, its times in UTC.
func wantWatchFile(t *testing.T, got, want store.WatchFile) {
	t.Helper()
	want.ModTime = want.ModTime.UTC()
	want.ProcessedAt = want.ProcessedAt.UTC()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("watched file = %+v, want %+v", got, want)
	}
}

func TestPutWatchFile(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	f := watchFile("Filmek/x.torrent")
	if err := db.PutWatchFile(ctx, f); err != nil {
		t.Fatalf("PutWatchFile() error = %v", err)
	}
	wantWatchFile(t, getWatchFile(t, db, f.Path), f)

	// A second put replaces the row, and an invalid file has no hash.
	f.Size, f.ModTime, f.InfoHash, f.Result = 99, time.Time{}, [20]byte{}, "invalid"
	f.ProcessedAt = f.ProcessedAt.Add(time.Hour)
	if err := db.PutWatchFile(ctx, f); err != nil {
		t.Fatalf("PutWatchFile() again error = %v", err)
	}
	got := getWatchFile(t, db, f.Path)
	if !got.ModTime.IsZero() {
		t.Errorf("ModTime = %v, want the zero time", got.ModTime)
	}
	got.ModTime = time.Time{}
	wantWatchFile(t, got, f)
}

func TestPutWatchFileInvalid(t *testing.T) {
	db := newDB(t)
	for _, f := range []store.WatchFile{
		{ProcessedAt: added()},
		{Path: "x.torrent"},
	} {
		if err := db.PutWatchFile(t.Context(), f); !errors.Is(err, store.ErrInvalid) {
			t.Errorf("PutWatchFile(%+v) error = %v, want ErrInvalid", f, err)
		}
	}
}

func TestGetWatchFileNotFound(t *testing.T) {
	db := newDB(t)
	if _, err := db.GetWatchFile(t.Context(), "nope.torrent"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetWatchFile() error = %v, want ErrNotFound", err)
	}
}

func TestWatchFilePaths(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	// Not in byte order, and "B" sorts before "a".
	for _, p := range []string{"b.torrent", "a/c.torrent", "B.torrent", "a.torrent", "a/b.torrent"} {
		if err := db.PutWatchFile(ctx, watchFile(p)); err != nil {
			t.Fatal(err)
		}
	}
	var pages [][]string
	after := ""
	for {
		page, err := db.WatchFilePaths(ctx, after, 2)
		if err != nil {
			t.Fatalf("WatchFilePaths(%q) error = %v", after, err)
		}
		if len(page) == 0 {
			break
		}
		pages = append(pages, page)
		after = page[len(page)-1]
	}
	want := [][]string{{"B.torrent", "a.torrent"}, {"a/b.torrent", "a/c.torrent"}, {"b.torrent"}}
	if !reflect.DeepEqual(pages, want) {
		t.Errorf("pages = %q, want %q", pages, want)
	}
}

func TestDeleteWatchFile(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	for _, p := range []string{"a.torrent", "b.torrent"} {
		if err := db.PutWatchFile(ctx, watchFile(p)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.DeleteWatchFile(ctx, "a.torrent"); err != nil {
		t.Fatalf("DeleteWatchFile() error = %v", err)
	}
	if err := db.DeleteWatchFile(ctx, "missing.torrent"); err != nil {
		t.Errorf("DeleteWatchFile() of a missing file error = %v, want nil", err)
	}
	paths, err := db.WatchFilePaths(ctx, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"b.torrent"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("paths = %q, want %q", paths, want)
	}
}

func TestWatchFilesClosed(t *testing.T) {
	db := newDB(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for name, err := range map[string]error{
		"GetWatchFile":    func() error { _, err := db.GetWatchFile(ctx, "a"); return err }(),
		"PutWatchFile":    db.PutWatchFile(ctx, watchFile("a")),
		"WatchFilePaths":  func() error { _, err := db.WatchFilePaths(ctx, "", 1); return err }(),
		"DeleteWatchFile": db.DeleteWatchFile(ctx, "a"),
	} {
		if err == nil || errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s on a closed database error = %v, want a database error", name, err)
		}
	}
}

func TestMigrateWatchFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	old := fstest.MapFS{}
	for _, name := range migrations(t)[:5] {
		data, err := embedded.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		old[name] = &fstest.MapFile{Data: data}
	}
	ctx := t.Context()
	first, err := open(ctx, path, old, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := create(t, first, fileTorrent(1))
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	db := openPath(t, path)
	if got := userVersion(t, db); got != 6 {
		t.Errorf("schema version = %d, want 6", got)
	}
	wantTorrent(t, get(t, db, want.InfoHash), want)
	if err := db.PutWatchFile(ctx, watchFile("x.torrent")); err != nil {
		t.Errorf("PutWatchFile() after the migration error = %v", err)
	}
	if _, err := db.GetWatchFile(ctx, "x.torrent"); err != nil {
		t.Errorf("GetWatchFile() after the migration error = %v", err)
	}
}
