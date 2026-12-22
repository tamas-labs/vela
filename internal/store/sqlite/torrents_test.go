package sqlite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/store"
)

// newDB opens a database with the embedded migrations in a temporary
// directory and closes it when the test ends.
func newDB(t *testing.T) *DB {
	t.Helper()
	return openPath(t, filepath.Join(t.TempDir(), FileName))
}

// openPath opens the database at path with the embedded migrations and
// closes it when the test ends.
func openPath(t *testing.T, path string) *DB {
	t.Helper()
	db, err := Open(t.Context(), path, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// hash returns an info hash made of the byte b.
func hash(b byte) engine.InfoHash {
	var h engine.InfoHash
	for i := range h {
		h[i] = b
	}
	return h
}

// budapest returns a zone other than UTC, to check that times are stored in
// UTC.
func budapest() *time.Location { return time.FixedZone("CET", 3600) }

// added is the AddedAt of the test torrents: with nanoseconds, outside UTC.
func added() time.Time { return time.Date(2026, 12, 14, 15, 4, 5, 123456789, budapest()) }

// magnetTorrent returns a torrent added with a magnet link.
func magnetTorrent(b byte) store.Torrent {
	h := hash(b)
	return store.Torrent{
		InfoHash: h,
		Name:     "magnet " + h.String()[:4],
		Magnet:   "magnet:?xt=urn:btih:" + h.String(),
		SavePath: "Filmek",
		AddedAt:  added(),
	}
}

// fileTorrent returns a torrent added from a .torrent file.
func fileTorrent(b byte) store.Torrent {
	h := hash(b)
	return store.Torrent{
		InfoHash: h,
		Name:     "file " + h.String()[:4],
		MetaInfo: []byte("d4:infod4:name4:testee"),
		SavePath: "Sorozatok/Valami/S01",
		Paused:   true,
		AddedAt:  added(),
	}
}

// create stores t and fails the test on an error.
func create(t *testing.T, db *DB, tr store.Torrent) store.Torrent {
	t.Helper()
	got, err := db.CreateTorrent(t.Context(), tr)
	if err != nil {
		t.Fatalf("CreateTorrent(%s) error = %v", tr.InfoHash, err)
	}
	return got
}

// get returns the stored torrent and fails the test on an error.
func get(t *testing.T, db *DB, h engine.InfoHash) store.Torrent {
	t.Helper()
	got, err := db.GetTorrent(t.Context(), h)
	if err != nil {
		t.Fatalf("GetTorrent(%s) error = %v", h, err)
	}
	return got
}

// wantTorrent fails the test if got differs from want.
func wantTorrent(t *testing.T, got, want store.Torrent) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("torrent =\n%+v\nwant\n%+v", got, want)
	}
}

func TestCreateTorrent(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   store.Torrent
	}{
		{"magnet", magnetTorrent(1)},
		{"torrent file", fileTorrent(2)},
		{"both", func() store.Torrent {
			tr := fileTorrent(3)
			tr.Magnet = "magnet:?xt=urn:btih:" + tr.InfoHash.String()
			tr.LastError = "boom"
			return tr
		}()},
		{"removing ignored", func() store.Torrent {
			tr := magnetTorrent(4)
			tr.Removing, tr.DeleteFiles = true, true
			return tr
		}()},
		{"seed limit fields ignored", func() store.Torrent {
			tr := magnetTorrent(5)
			tr.UploadedBytes, tr.PauseReason, tr.SeedLimitExempt = 100, "seedLimit", true
			return tr
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newDB(t)
			want := tc.in
			want.AddedAt = added().UTC()
			want.HasMetaInfo = want.MetaInfo != nil
			want.QueuePos = 1
			want.Removing, want.DeleteFiles = false, false
			want.UploadedBytes, want.PauseReason, want.SeedLimitExempt = 0, "", false

			got := create(t, db, tc.in)
			wantTorrent(t, got, want)
			wantTorrent(t, get(t, db, tc.in.InfoHash), want)
		})
	}
}

func TestCreateTorrentAssignsQueuePos(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	for i := byte(1); i <= 3; i++ {
		in := magnetTorrent(i)
		in.QueuePos = 99 // ignored
		if got := create(t, db, in).QueuePos; got != int64(i) {
			t.Fatalf("QueuePos of torrent %d = %d, want %d", i, got, i)
		}
	}
	// The next one goes after the largest, also when the first is gone.
	if err := db.DeleteTorrent(ctx, hash(1)); err != nil {
		t.Fatal(err)
	}
	if got := create(t, db, magnetTorrent(4)).QueuePos; got != 4 {
		t.Errorf("QueuePos after deleting the first = %d, want 4", got)
	}
	// After deleting the last, its place is free again.
	if err := db.DeleteTorrent(ctx, hash(4)); err != nil {
		t.Fatal(err)
	}
	if got := create(t, db, magnetTorrent(5)).QueuePos; got != 4 {
		t.Errorf("QueuePos after deleting the last = %d, want 4", got)
	}
}

func TestCreateTorrentConcurrent(t *testing.T) {
	db := newDB(t)
	const n = 10
	var wg sync.WaitGroup
	positions := make(chan int64, n)
	for i := range n {
		wg.Go(func() {
			got, err := db.CreateTorrent(t.Context(), magnetTorrent(byte(i+1)))
			if err != nil {
				t.Errorf("CreateTorrent() error = %v", err)
				return
			}
			positions <- got.QueuePos
		})
	}
	wg.Wait()
	close(positions)
	seen := map[int64]bool{}
	for p := range positions {
		if seen[p] || p < 1 || p > n {
			t.Errorf("QueuePos %d is a duplicate or out of 1..%d", p, n)
		}
		seen[p] = true
	}
}

func TestCreateTorrentAlreadyExists(t *testing.T) {
	db := newDB(t)
	first := create(t, db, magnetTorrent(1))
	again := fileTorrent(1)
	_, err := db.CreateTorrent(t.Context(), again)
	if !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("CreateTorrent() of a stored hash error = %v, want ErrAlreadyExists", err)
	}
	wantTorrent(t, get(t, db, first.InfoHash), first)
}

func TestCreateTorrentInvalid(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(*store.Torrent)
	}{
		{"no info hash", func(tr *store.Torrent) { tr.InfoHash = engine.InfoHash{} }},
		{"no time added", func(tr *store.Torrent) { tr.AddedAt = time.Time{} }},
		{"neither magnet nor metainfo", func(tr *store.Torrent) { tr.Magnet = "" }},
		{"empty metainfo", func(tr *store.Torrent) { tr.Magnet = ""; tr.MetaInfo = []byte{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newDB(t)
			in := magnetTorrent(1)
			tc.modify(&in)
			if _, err := db.CreateTorrent(t.Context(), in); !errors.Is(err, store.ErrInvalid) {
				t.Fatalf("CreateTorrent() error = %v, want ErrInvalid", err)
			}
			if list, err := db.ListTorrents(t.Context()); err != nil || len(list) != 0 {
				t.Errorf("ListTorrents() = %v, %v; want nothing stored", list, err)
			}
		})
	}
}

// TestSourceCheckConstraint checks the schema itself: a row without a magnet
// link and metainfo is refused even if the Go check is bypassed.
func TestSourceCheckConstraint(t *testing.T) {
	db := newDB(t)
	_, err := db.db.ExecContext(t.Context(), `
		INSERT INTO torrents (info_hash, save_path, queue_pos, added_at)
		VALUES ('0101010101010101010101010101010101010101', '', 1, '2026-12-14T00:00:00.000000000Z')`)
	if err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Fatalf("insert without a source error = %v, want a CHECK constraint error", err)
	}
}

func TestTimesInUTC(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	in := magnetTorrent(1)
	create(t, db, in)
	completed := time.Date(2026, 12, 15, 1, 2, 3, 400, budapest())
	if err := db.SetCompleted(ctx, in.InfoHash, completed); err != nil {
		t.Fatal(err)
	}

	var addedText, completedText string
	err := db.db.QueryRowContext(ctx, `SELECT added_at, completed_at FROM torrents`).Scan(&addedText, &completedText)
	if err != nil {
		t.Fatal(err)
	}
	if want := "2026-12-14T14:04:05.123456789Z"; addedText != want {
		t.Errorf("stored added_at = %s, want %s", addedText, want)
	}
	if want := "2026-12-15T00:02:03.000000400Z"; completedText != want {
		t.Errorf("stored completed_at = %s, want %s", completedText, want)
	}

	got := get(t, db, in.InfoHash)
	for name, tc := range map[string]struct{ got, want time.Time }{
		"AddedAt":     {got.AddedAt, added()},
		"CompletedAt": {got.CompletedAt, completed},
	} {
		if !tc.got.Equal(tc.want) || tc.got.Location() != time.UTC {
			t.Errorf("%s = %v, want %v in UTC", name, tc.got, tc.want.UTC())
		}
	}
}

func TestGetTorrentNotFound(t *testing.T) {
	db := newDB(t)
	create(t, db, magnetTorrent(1))
	if _, err := db.GetTorrent(t.Context(), hash(2)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetTorrent() of an unknown hash error = %v, want ErrNotFound", err)
	}
}

func TestListTorrents(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	list, err := db.ListTorrents(ctx)
	if err != nil || len(list) != 0 {
		t.Fatalf("ListTorrents() of an empty store = %v, %v; want empty", list, err)
	}

	// Created in this order, the hashes sort the other way round.
	var want []store.Torrent
	for i, in := range []store.Torrent{fileTorrent(9), magnetTorrent(5), fileTorrent(1)} {
		got := create(t, db, in)
		if got.QueuePos != int64(i+1) {
			t.Fatalf("QueuePos = %d, want %d", got.QueuePos, i+1)
		}
		got.MetaInfo = nil // left out by ListTorrents
		want = append(want, got)
	}
	list, err = db.ListTorrents(ctx)
	if err != nil {
		t.Fatalf("ListTorrents() error = %v", err)
	}
	if !reflect.DeepEqual(list, want) {
		t.Errorf("ListTorrents() =\n%+v\nwant\n%+v", list, want)
	}
	if !list[0].HasMetaInfo || list[1].HasMetaInfo {
		t.Errorf("HasMetaInfo = %v, %v; want true, false", list[0].HasMetaInfo, list[1].HasMetaInfo)
	}
}

// update is a method that changes one torrent, with a call that works on a
// stored torrent.
type update struct {
	name string
	call func(context.Context, *DB, engine.InfoHash) error
}

// updates returns the methods that change one torrent.
func updates() []update {
	return []update{
		{"SetPaused", func(ctx context.Context, db *DB, h engine.InfoHash) error { return db.SetPaused(ctx, h, true) }},
		{"SetMetainfo", func(ctx context.Context, db *DB, h engine.InfoHash) error {
			return db.SetMetainfo(ctx, h, "name", []byte("d4:infodee"))
		}},
		{"SetCompleted", func(ctx context.Context, db *DB, h engine.InfoHash) error {
			return db.SetCompleted(ctx, h, time.Now())
		}},
		{"SetError", func(ctx context.Context, db *DB, h engine.InfoHash) error { return db.SetError(ctx, h, "boom") }},
		{"SetRemoving", func(ctx context.Context, db *DB, h engine.InfoHash) error { return db.SetRemoving(ctx, h, true, true) }},
		{"SetPauseReason", func(ctx context.Context, db *DB, h engine.InfoHash) error {
			return db.SetPauseReason(ctx, h, "seedLimit", true)
		}},
		{"SetSkipFiles", func(ctx context.Context, db *DB, h engine.InfoHash) error { return db.SetSkipFiles(ctx, h, []int{1}) }},
		{"DeleteTorrent", func(ctx context.Context, db *DB, h engine.InfoHash) error { return db.DeleteTorrent(ctx, h) }},
	}
}

func TestUpdatesNotFound(t *testing.T) {
	db := newDB(t)
	create(t, db, magnetTorrent(1))
	for _, u := range updates() {
		t.Run(u.name, func(t *testing.T) {
			if err := u.call(t.Context(), db, hash(2)); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s() of an unknown hash error = %v, want ErrNotFound", u.name, err)
			}
		})
	}
	// The stored torrent is untouched.
	wantTorrent(t, get(t, db, hash(1)), func() store.Torrent {
		tr := magnetTorrent(1)
		tr.AddedAt = tr.AddedAt.UTC()
		tr.QueuePos = 1
		return tr
	}())
}

func TestUpdatesTouchOneTorrent(t *testing.T) {
	for _, u := range updates() {
		t.Run(u.name, func(t *testing.T) {
			db := newDB(t)
			create(t, db, magnetTorrent(1))
			other := create(t, db, fileTorrent(2))
			if err := u.call(t.Context(), db, hash(1)); err != nil {
				t.Fatalf("%s() error = %v", u.name, err)
			}
			wantTorrent(t, get(t, db, hash(2)), other)
		})
	}
}

func TestSetPaused(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	h := create(t, db, magnetTorrent(1)).InfoHash
	for _, paused := range []bool{true, true, false} {
		if err := db.SetPaused(ctx, h, paused); err != nil {
			t.Fatalf("SetPaused(%v) error = %v", paused, err)
		}
		if got := get(t, db, h).Paused; got != paused {
			t.Errorf("Paused = %v, want %v", got, paused)
		}
	}
}

func TestSetMetainfo(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	in := magnetTorrent(1)
	in.Name = ""
	h := create(t, db, in).InfoHash
	if get(t, db, h).HasMetaInfo {
		t.Fatal("HasMetaInfo of a magnet without metadata = true")
	}

	if err := db.SetMetainfo(ctx, h, "", nil); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("SetMetainfo() with no metainfo error = %v, want ErrInvalid", err)
	}
	metainfo := []byte("d4:infod4:name6:Debianee")
	if err := db.SetMetainfo(ctx, h, "Debian", metainfo); err != nil {
		t.Fatalf("SetMetainfo() error = %v", err)
	}
	got := get(t, db, h)
	if got.Name != "Debian" || string(got.MetaInfo) != string(metainfo) || !got.HasMetaInfo {
		t.Errorf("after SetMetainfo: Name = %q, MetaInfo = %q, HasMetaInfo = %v; want Debian, %q, true",
			got.Name, got.MetaInfo, got.HasMetaInfo, metainfo)
	}
	if got.Magnet != in.Magnet {
		t.Errorf("Magnet = %q, want it kept: %q", got.Magnet, in.Magnet)
	}
}

func TestSetCompleted(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	h := create(t, db, magnetTorrent(1)).InfoHash
	at := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	if err := db.SetCompleted(ctx, h, at); err != nil {
		t.Fatalf("SetCompleted() error = %v", err)
	}
	if got := get(t, db, h).CompletedAt; !got.Equal(at) {
		t.Errorf("CompletedAt = %v, want %v", got, at)
	}
	if err := db.SetCompleted(ctx, h, time.Time{}); err != nil {
		t.Fatalf("SetCompleted(zero) error = %v", err)
	}
	if got := get(t, db, h).CompletedAt; !got.IsZero() {
		t.Errorf("CompletedAt after clearing = %v, want zero", got)
	}
}

func TestSetError(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	h := create(t, db, magnetTorrent(1)).InfoHash
	for _, msg := range []string{"the files are missing", "other", ""} {
		if err := db.SetError(ctx, h, msg); err != nil {
			t.Fatalf("SetError(%q) error = %v", msg, err)
		}
		if got := get(t, db, h).LastError; got != msg {
			t.Errorf("LastError = %q, want %q", got, msg)
		}
	}
}

func TestSetRemoving(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	h := create(t, db, magnetTorrent(1)).InfoHash
	if got := get(t, db, h); got.Removing || got.DeleteFiles {
		t.Fatalf("new torrent: Removing = %v, DeleteFiles = %v; want false, false", got.Removing, got.DeleteFiles)
	}
	for _, tc := range []struct {
		removing, deleteFiles    bool
		wantRemoving, wantDelete bool
	}{
		{true, true, true, true},
		{true, false, true, false},
		{true, true, true, true},
		// Clearing the removal clears DeleteFiles too.
		{false, true, false, false},
	} {
		if err := db.SetRemoving(ctx, h, tc.removing, tc.deleteFiles); err != nil {
			t.Fatalf("SetRemoving(%v, %v) error = %v", tc.removing, tc.deleteFiles, err)
		}
		got := get(t, db, h)
		if got.Removing != tc.wantRemoving || got.DeleteFiles != tc.wantDelete {
			t.Errorf("after SetRemoving(%v, %v): Removing = %v, DeleteFiles = %v; want %v, %v",
				tc.removing, tc.deleteFiles, got.Removing, got.DeleteFiles, tc.wantRemoving, tc.wantDelete)
		}
	}
	// ListTorrents reads the columns too.
	if err := db.SetRemoving(ctx, h, true, true); err != nil {
		t.Fatal(err)
	}
	list, err := db.ListTorrents(ctx)
	if err != nil || len(list) != 1 || !list[0].Removing || !list[0].DeleteFiles {
		t.Errorf("ListTorrents() = %+v, %v; want the torrent with Removing and DeleteFiles", list, err)
	}
}

func TestSetUploaded(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	a := create(t, db, magnetTorrent(1)).InfoHash
	b := create(t, db, fileTorrent(2)).InfoHash
	c := create(t, db, magnetTorrent(3)).InfoHash
	if err := db.SetUploaded(ctx, nil); err != nil {
		t.Fatalf("SetUploaded(nil) error = %v", err)
	}
	// An unknown torrent is skipped; c is left alone.
	if err := db.SetUploaded(ctx, map[engine.InfoHash]int64{a: 1 << 40, b: 7, hash(9): 5}); err != nil {
		t.Fatalf("SetUploaded() error = %v", err)
	}
	if err := db.SetUploaded(ctx, map[engine.InfoHash]int64{b: 8}); err != nil {
		t.Fatalf("SetUploaded() error = %v", err)
	}
	list, err := db.ListTorrents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[engine.InfoHash]int64{}
	for _, tr := range list {
		got[tr.InfoHash] = tr.UploadedBytes
	}
	if want := map[engine.InfoHash]int64{a: 1 << 40, b: 8, c: 0}; !reflect.DeepEqual(got, want) {
		t.Errorf("UploadedBytes = %v, want %v", got, want)
	}
	if got := get(t, db, a).UploadedBytes; got != 1<<40 {
		t.Errorf("GetTorrent() UploadedBytes = %d, want %d", got, int64(1<<40))
	}
}

func TestSetUploadedAllOrNothing(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	a := create(t, db, magnetTorrent(1)).InfoHash
	b := create(t, db, magnetTorrent(2)).InfoHash
	// The hashes are written in order: a, then b, which the trigger refuses.
	if _, err := db.db.ExecContext(ctx, `
		CREATE TRIGGER refuse_b BEFORE UPDATE OF uploaded_bytes ON torrents WHEN NEW.info_hash = '`+b.String()+`'
		BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := db.SetUploaded(ctx, map[engine.InfoHash]int64{a: 10, b: 20}); err == nil {
		t.Fatal("SetUploaded() error = nil, want the trigger's error")
	}
	if got := get(t, db, a).UploadedBytes; got != 0 {
		t.Errorf("UploadedBytes of a after the failed SetUploaded = %d, want 0", got)
	}
}

func TestSetPauseReason(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	h := create(t, db, magnetTorrent(1)).InfoHash
	for _, tc := range []struct {
		reason string
		exempt bool
	}{
		{"seedLimit", false},
		{"", true},
		{"lowDiskSpace", true},
		{"", false},
	} {
		if err := db.SetPauseReason(ctx, h, tc.reason, tc.exempt); err != nil {
			t.Fatalf("SetPauseReason(%q, %v) error = %v", tc.reason, tc.exempt, err)
		}
		got := get(t, db, h)
		if got.PauseReason != tc.reason || got.SeedLimitExempt != tc.exempt {
			t.Errorf("after SetPauseReason(%q, %v): PauseReason = %q, SeedLimitExempt = %v",
				tc.reason, tc.exempt, got.PauseReason, got.SeedLimitExempt)
		}
		if got.Paused {
			t.Error("SetPauseReason() set Paused, the pause of the user")
		}
	}
	// ListTorrents reads the columns too.
	if err := db.SetPauseReason(ctx, h, "seedLimit", true); err != nil {
		t.Fatal(err)
	}
	list, err := db.ListTorrents(ctx)
	if err != nil || len(list) != 1 || list[0].PauseReason != "seedLimit" || !list[0].SeedLimitExempt {
		t.Errorf("ListTorrents() = %+v, %v; want the torrent with PauseReason seedLimit, SeedLimitExempt", list, err)
	}
}

// TestMigrateSeedLimits opens a database of schema version 3, before the
// seed limits, with a torrent in it: the migration keeps the torrent, which
// has uploaded nothing, has no pause reason and is not exempt.
func TestMigrateSeedLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	old := fstest.MapFS{}
	for _, name := range []string{"0001_init.sql", "0002_torrents_settings.sql", "0003_removing.sql"} {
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
	if err := first.SetCompleted(ctx, want.InfoHash, added()); err != nil {
		t.Fatal(err)
	}
	want.CompletedAt = added().UTC()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	db := openPath(t, path)
	if got := userVersion(t, db); got != len(migrations(t)) {
		t.Errorf("schema version = %d, want %d", got, len(migrations(t)))
	}
	wantTorrent(t, get(t, db, want.InfoHash), want)
	if err := db.SetPauseReason(ctx, want.InfoHash, "seedLimit", false); err != nil {
		t.Errorf("SetPauseReason() on the migrated torrent error = %v", err)
	}
	if err := db.SetUploaded(ctx, map[engine.InfoHash]int64{want.InfoHash: 42}); err != nil {
		t.Errorf("SetUploaded() on the migrated torrent error = %v", err)
	}
}

// migrations returns the names of the embedded migrations.
func migrations(t *testing.T) []string {
	t.Helper()
	entries, err := embedded.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names
}

// TestMigrateFileSelection opens a database of schema version 4, before the
// file selection, with a torrent in it: the migration keeps the torrent,
// with every file selected.
func TestMigrateFileSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	old := fstest.MapFS{}
	for _, name := range migrations(t)[:4] {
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
	if got, want := userVersion(t, db), len(migrations(t)); got != want {
		t.Errorf("schema version = %d, want %d", got, want)
	}
	wantTorrent(t, get(t, db, want.InfoHash), want)
	if err := db.SetSkipFiles(ctx, want.InfoHash, []int{0}); err != nil {
		t.Errorf("SetSkipFiles() on the migrated torrent error = %v", err)
	}
}

func TestSetSkipFiles(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	h := create(t, db, magnetTorrent(1)).InfoHash
	for _, tc := range []struct {
		skip, want []int
	}{
		{[]int{2, 0}, []int{0, 2}},
		{[]int{3, 3, 1}, []int{1, 3}},
		{nil, nil},
		{[]int{5}, []int{5}},
		{[]int{}, nil},
	} {
		if err := db.SetSkipFiles(ctx, h, tc.skip); err != nil {
			t.Fatalf("SetSkipFiles(%v) error = %v", tc.skip, err)
		}
		if got := get(t, db, h).SkipFiles; !slices.Equal(got, tc.want) || (got == nil) != (tc.want == nil) {
			t.Errorf("after SetSkipFiles(%v): SkipFiles = %#v, want %#v", tc.skip, got, tc.want)
		}
	}
	if err := db.SetSkipFiles(ctx, h, []int{1, -1}); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("SetSkipFiles with a negative index error = %v, want ErrInvalid", err)
	}
	// ListTorrents reads the column too.
	if err := db.SetSkipFiles(ctx, h, []int{4}); err != nil {
		t.Fatal(err)
	}
	list, err := db.ListTorrents(ctx)
	if err != nil || len(list) != 1 || !slices.Equal(list[0].SkipFiles, []int{4}) {
		t.Errorf("ListTorrents() = %+v, %v; want the torrent with SkipFiles [4]", list, err)
	}
}

func TestMoveTorrent(t *testing.T) {
	ctx := t.Context()
	// order returns the hashes by QueuePos, which must run from 1 without
	// gaps.
	order := func(t *testing.T, db *DB) []engine.InfoHash {
		t.Helper()
		list, err := db.ListTorrents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		hashes := make([]engine.InfoHash, len(list))
		for i, tr := range list {
			if tr.QueuePos != int64(i+1) {
				t.Errorf("torrent %s at place %d has QueuePos %d", tr.InfoHash, i+1, tr.QueuePos)
			}
			hashes[i] = tr.InfoHash
		}
		return hashes
	}
	h := func(bs ...byte) []engine.InfoHash {
		out := make([]engine.InfoHash, len(bs))
		for i, b := range bs {
			out[i] = hash(b)
		}
		return out
	}
	for _, tc := range []struct {
		name string
		move byte
		pos  int64
		want []engine.InfoHash
	}{
		{"to the front", 4, 1, h(4, 1, 2, 3)},
		{"forward", 3, 2, h(1, 3, 2, 4)},
		{"back", 1, 3, h(2, 3, 1, 4)},
		{"to the end", 2, 4, h(1, 3, 4, 2)},
		{"past the end", 1, 99, h(2, 3, 4, 1)},
		{"in place", 2, 2, h(1, 2, 3, 4)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newDB(t)
			for b := byte(1); b <= 4; b++ {
				create(t, db, magnetTorrent(b))
			}
			got, err := db.MoveTorrent(ctx, hash(tc.move), tc.pos)
			if err != nil {
				t.Fatalf("MoveTorrent() error = %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("MoveTorrent() = %v, want %v", got, tc.want)
			}
			if got := order(t, db); !slices.Equal(got, tc.want) {
				t.Errorf("order after the move = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("closes gaps", func(t *testing.T) {
		db := newDB(t)
		for b := byte(1); b <= 4; b++ {
			create(t, db, magnetTorrent(b))
		}
		if err := db.DeleteTorrent(ctx, hash(2)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.MoveTorrent(ctx, hash(4), 2); err != nil {
			t.Fatal(err)
		}
		if got, want := order(t, db), h(1, 4, 3); !slices.Equal(got, want) {
			t.Errorf("order = %v, want %v", got, want)
		}
		// A new torrent comes after the last, still without a gap.
		if got := create(t, db, magnetTorrent(5)).QueuePos; got != 4 {
			t.Errorf("QueuePos of a new torrent = %d, want 4", got)
		}
	})

	t.Run("errors", func(t *testing.T) {
		db := newDB(t)
		create(t, db, magnetTorrent(1))
		create(t, db, magnetTorrent(2))
		if _, err := db.MoveTorrent(ctx, hash(3), 1); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("MoveTorrent() of an unknown torrent error = %v, want ErrNotFound", err)
		}
		for _, pos := range []int64{0, -1} {
			if _, err := db.MoveTorrent(ctx, hash(2), pos); !errors.Is(err, store.ErrInvalid) {
				t.Errorf("MoveTorrent(%d) error = %v, want ErrInvalid", pos, err)
			}
		}
		if got, want := order(t, db), h(1, 2); !slices.Equal(got, want) {
			t.Errorf("order after the failed moves = %v, want %v", got, want)
		}
	})
}

func TestDeleteTorrent(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	h := create(t, db, magnetTorrent(1)).InfoHash
	if err := db.DeleteTorrent(ctx, h); err != nil {
		t.Fatalf("DeleteTorrent() error = %v", err)
	}
	if _, err := db.GetTorrent(ctx, h); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetTorrent() after delete error = %v, want ErrNotFound", err)
	}
	if err := db.DeleteTorrent(ctx, h); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("second DeleteTorrent() error = %v, want ErrNotFound", err)
	}
	// The same torrent can be added again.
	create(t, db, magnetTorrent(1))
}

func TestSettings(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	if _, err := db.GetSetting(ctx, "MaxActiveDownloads"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetSetting() of an unset key error = %v, want ErrNotFound", err)
	}
	for _, value := range []string{"3", "5", ""} {
		if err := db.SetSetting(ctx, "MaxActiveDownloads", value); err != nil {
			t.Fatalf("SetSetting(%q) error = %v", value, err)
		}
		got, err := db.GetSetting(ctx, "MaxActiveDownloads")
		if err != nil || got != value {
			t.Errorf("GetSetting() = %q, %v; want %q", got, err, value)
		}
	}
	if err := db.SetSetting(ctx, "other", "x"); err != nil {
		t.Fatal(err)
	}
	if got, err := db.GetSetting(ctx, "MaxActiveDownloads"); err != nil || got != "" {
		t.Errorf("GetSetting() after setting another key = %q, %v; want unchanged", got, err)
	}
}

func TestSetSettings(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	if err := db.SetSetting(ctx, "a", "old"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSettings(ctx, nil); err != nil {
		t.Fatalf("SetSettings(nil) error = %v", err)
	}
	if err := db.SetSettings(ctx, map[string]string{"a": "1", "b": "2"}); err != nil {
		t.Fatalf("SetSettings() error = %v", err)
	}
	for key, want := range map[string]string{"a": "1", "b": "2"} {
		if got, err := db.GetSetting(ctx, key); err != nil || got != want {
			t.Errorf("GetSetting(%q) = %q, %v; want %q", key, got, err, want)
		}
	}
}

// TestSetSettingsAllOrNothing checks that a write that fails takes back the
// writes before it.
func TestSetSettingsAllOrNothing(t *testing.T) {
	db := newDB(t)
	ctx := t.Context()
	if err := db.SetSetting(ctx, "a", "old"); err != nil {
		t.Fatal(err)
	}
	// The keys are written in order: a, then z, which the trigger refuses.
	if _, err := db.db.ExecContext(ctx, `
		CREATE TRIGGER refuse_z BEFORE INSERT ON settings WHEN NEW.key = 'z'
		BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := db.SetSettings(ctx, map[string]string{"a": "new", "z": "1"}); err == nil {
		t.Fatal("SetSettings() error = nil, want the trigger's error")
	}
	if got, err := db.GetSetting(ctx, "a"); err != nil || got != "old" {
		t.Errorf("GetSetting(a) after the failed SetSettings = %q, %v; want old", got, err)
	}
}

func TestPersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	ctx := t.Context()
	first, err := Open(ctx, path, nil)
	if err != nil {
		t.Fatal(err)
	}
	var want []store.Torrent
	for _, in := range []store.Torrent{magnetTorrent(1), fileTorrent(2)} {
		want = append(want, create(t, first, in))
	}
	if err := first.SetSetting(ctx, "k", "v"); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	db := openPath(t, path)
	for _, w := range want {
		wantTorrent(t, get(t, db, w.InfoHash), w)
	}
	if got, err := db.GetSetting(ctx, "k"); err != nil || got != "v" {
		t.Errorf("GetSetting() after reopen = %q, %v; want v", got, err)
	}
}

func TestCanceledContext(t *testing.T) {
	db := newDB(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := db.CreateTorrent(ctx, magnetTorrent(1)); !errors.Is(err, context.Canceled) {
		t.Errorf("CreateTorrent() with a canceled context error = %v, want context.Canceled", err)
	}
	if _, err := db.ListTorrents(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("ListTorrents() with a canceled context error = %v, want context.Canceled", err)
	}
}

// TestErrorMessages checks that a wrapped error names the operation and the
// torrent.
func TestErrorMessages(t *testing.T) {
	db := newDB(t)
	err := db.SetPaused(t.Context(), hash(0xab), true)
	want := fmt.Sprintf("set paused %s: not found", hash(0xab))
	if err == nil || err.Error() != want {
		t.Errorf("error = %v, want %q", err, want)
	}
}
