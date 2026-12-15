package anacrolix

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"go.etcd.io/bbolt"
)

func pieceKey(hash string, index int) metainfo.PieceKey {
	var h metainfo.Hash
	copy(h[:], hash)
	return metainfo.PieceKey{InfoHash: h, Index: index}
}

func openTestCompletion(t *testing.T, dir string) *pieceCompletion {
	t.Helper()
	c, err := openCompletion(dir, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("openCompletion() error = %v", err)
	}
	return c
}

func closeCompletion(t *testing.T, c *pieceCompletion) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

// wantGet checks what Get returns for key.
func wantGet(t *testing.T, c *pieceCompletion, key metainfo.PieceKey, want g.Option[bool]) {
	t.Helper()
	got, err := c.Get(key)
	if err != nil {
		t.Fatalf("Get(%v) error = %v", key, err)
	}
	if g.OptionFromTuple(got.Complete, got.Ok) != want {
		t.Errorf("Get(%v) = complete %v, ok %v; want %v", key, got.Complete, got.Ok, want)
	}
}

// wantSaved checks what the database itself holds for key, without the
// pending changes.
func wantSaved(t *testing.T, c *pieceCompletion, key metainfo.PieceKey, want g.Option[bool]) {
	t.Helper()
	var got g.Option[bool]
	err := c.db.View(func(tx *bbolt.Tx) error {
		pieces := torrentBucket(tx, key.InfoHash)
		if pieces == nil {
			return nil
		}
		k := pieceIndexKey(key.Index)
		switch string(pieces.Get(k[:])) {
		case valueComplete:
			got = g.Some(true)
		case valueIncomplete:
			got = g.Some(false)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("saved completion of %v = %v, want %v", key, got, want)
	}
}

// TestCompletionSyncs: the point of the type.
func TestCompletionSyncs(t *testing.T) {
	c := openTestCompletion(t, t.TempDir())
	defer closeCompletion(t, c)
	if c.db.NoSync {
		t.Error("the bolt database does not sync")
	}
	if !c.Persistent() {
		t.Error("Persistent() = false, want true")
	}
}

// TestCompletionReadsAnacrolixDatabase: the database of an earlier version,
// written by the anacrolix bolt completion, is kept.
func TestCompletionReadsAnacrolixDatabase(t *testing.T) {
	dir := t.TempDir()
	old, err := storage.NewBoltPieceCompletion(dir)
	if err != nil {
		t.Fatal(err)
	}
	complete, incomplete := pieceKey("a", 0), pieceKey("a", 1)
	if err := old.Set(complete, g.Some(true)); err != nil {
		t.Fatal(err)
	}
	if err := old.Set(incomplete, g.Some(false)); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	c := openTestCompletion(t, dir)
	wantGet(t, c, complete, g.Some(true))
	wantGet(t, c, incomplete, g.Some(false))
	wantGet(t, c, pieceKey("a", 2), g.None[bool]())
	wantGet(t, c, pieceKey("b", 0), g.None[bool]())
	closeCompletion(t, c)

	// And the other way round, should an earlier version run again.
	c = openTestCompletion(t, dir)
	if err := c.Set(pieceKey("b", 3), g.Some(true)); err != nil {
		t.Fatal(err)
	}
	closeCompletion(t, c)
	old, err = storage.NewBoltPieceCompletion(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close() //nolint:errcheck // only read
	if got, err := old.Get(pieceKey("b", 3)); err != nil || !got.Ok || !got.Complete {
		t.Errorf("anacrolix Get() = %+v, %v; want complete", got, err)
	}
}

// TestCompletionCheckpoint: a complete piece is saved only when its key is
// checkpointed, after the file storage has flushed its data; incomplete and
// unknown are saved with any checkpoint; Close saves the rest.
func TestCompletionCheckpoint(t *testing.T) {
	dir := t.TempDir()
	c := openTestCompletion(t, dir)
	flushed, notFlushed, failed := pieceKey("a", 0), pieceKey("a", 1), pieceKey("b", 0)
	for key, value := range map[metainfo.PieceKey]g.Option[bool]{
		flushed:    g.Some(true),
		notFlushed: g.Some(true),
		failed:     g.Some(false),
	} {
		if err := c.Set(key, value); err != nil {
			t.Fatal(err)
		}
		wantGet(t, c, key, value)
		wantSaved(t, c, key, g.None[bool]())
	}

	if err := c.Checkpoint([]metainfo.PieceKey{flushed}); err != nil {
		t.Fatalf("Checkpoint() error = %v", err)
	}
	wantSaved(t, c, flushed, g.Some(true))
	wantSaved(t, c, failed, g.Some(false))
	wantSaved(t, c, notFlushed, g.None[bool]())
	wantGet(t, c, notFlushed, g.Some(true))
	if len(c.pending) != 1 {
		t.Errorf("pending changes after Checkpoint() = %v, want only %v", c.pending, notFlushed)
	}

	// Unknown forgets what is saved.
	if err := c.Set(flushed, g.None[bool]()); err != nil {
		t.Fatal(err)
	}
	wantGet(t, c, flushed, g.None[bool]())
	if err := c.Checkpoint(nil); err != nil {
		t.Fatalf("Checkpoint() error = %v", err)
	}
	wantSaved(t, c, flushed, g.None[bool]())

	closeCompletion(t, c)
	c = openTestCompletion(t, dir)
	defer closeCompletion(t, c)
	wantSaved(t, c, notFlushed, g.Some(true))
	wantSaved(t, c, failed, g.Some(false))
	wantSaved(t, c, flushed, g.None[bool]())
}

func TestCompletionDeleteTorrent(t *testing.T) {
	c := openTestCompletion(t, t.TempDir())
	defer closeCompletion(t, c)
	saved, pending, other := pieceKey("a", 0), pieceKey("a", 1), pieceKey("b", 0)
	for _, key := range []metainfo.PieceKey{saved, pending, other} {
		if err := c.Set(key, g.Some(true)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Checkpoint([]metainfo.PieceKey{saved, other}); err != nil {
		t.Fatal(err)
	}

	if err := c.DeleteTorrent(saved.InfoHash); err != nil {
		t.Fatalf("DeleteTorrent() error = %v", err)
	}
	wantGet(t, c, saved, g.None[bool]())
	wantGet(t, c, pending, g.None[bool]())
	wantGet(t, c, other, g.Some(true))
	// Deleting a torrent with nothing saved is not an error.
	if err := c.DeleteTorrent(pieceKey("c", 0).InfoHash); err != nil {
		t.Errorf("DeleteTorrent() of an unknown torrent error = %v", err)
	}
}

// writeCompletion writes a valid database with n complete pieces and
// returns its path.
func writeCompletion(t *testing.T, dir string, n int) string {
	t.Helper()
	c := openTestCompletion(t, dir)
	for i := range n {
		if err := c.Set(pieceKey("a", i), g.Some(true)); err != nil {
			t.Fatal(err)
		}
	}
	closeCompletion(t, c)
	return filepath.Join(dir, completionFileName)
}

// TestCompletionDamaged: a database that cannot be read is set aside with a
// warning, and an empty one takes its place.
func TestCompletionDamaged(t *testing.T) {
	const pageSize = 4096
	tests := []struct {
		name   string
		damage func(t *testing.T, path string)
	}{
		{"garbage", func(t *testing.T, path string) {
			var data bytes.Buffer
			if _, err := io.CopyN(&data, rand.NewChaCha8([32]byte{7}), 16*pageSize); err != nil {
				t.Fatal(err)
			}
			writeFile(t, path, data.Bytes())
		}},
		{"shorter than its meta pages", func(t *testing.T, path string) {
			truncate(t, path, pageSize)
		}},
		{"cut off", func(t *testing.T, path string) {
			// The meta pages are there, the tree and the freelist are not.
			truncate(t, path, 3*pageSize)
		}},
		{"leaf zeroed", func(t *testing.T, path string) {
			// The page keeps its id, the rest is zeros: bolt's cursor
			// takes it for a branch to page 0 and loops until the
			// process runs out of memory.
			data := readFile(t, path)
			id := findPage(t, path, "leaf")
			clear(data[id*pageSize+8 : (id+1)*pageSize])
			writeFile(t, path, data)
		}},
		{"cycle", func(t *testing.T, path string) {
			// A branch points to itself. The page header is 16 bytes, the
			// page id of the first element 8 bytes into it.
			data := readFile(t, path)
			id := findPage(t, path, "branch")
			binary.LittleEndian.PutUint64(data[id*pageSize+16+8:], uint64(id))
			writeFile(t, path, data)
		}},
		{"page past the end", func(t *testing.T, path string) {
			// Within the memory bolt maps, past the end of the file:
			// reading it would be a memory fault (SIGBUS).
			data := readFile(t, path)
			id := findPage(t, path, "branch")
			binary.LittleEndian.PutUint64(data[id*pageSize+16+8:], uint64(len(data)/pageSize+1))
			writeFile(t, path, data)
		}},
		{"freelist count", func(t *testing.T, path string) {
			// A count of 0xFFFF means the real one is the first element:
			// bolt's Open would allocate it.
			data := readFile(t, path)
			id := findPage(t, path, "freelist")
			binary.LittleEndian.PutUint16(data[id*pageSize+10:], 0xFFFF)
			binary.LittleEndian.PutUint64(data[id*pageSize+16:], 1<<40)
			writeFile(t, path, data)
		}},
		{"bad record", func(t *testing.T, path string) {
			db, err := bbolt.Open(path, 0o600, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = db.Update(func(tx *bbolt.Tx) error {
				k := pieceIndexKey(0)
				return torrentBucket(tx, pieceKey("a", 0).InfoHash).Put(k[:], []byte("x"))
			})
			if err := errors.Join(err, db.Close()); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeCompletion(t, dir, 2000)
			tt.damage(t, path)
			damaged := readFile(t, path)

			var logs syncBuffer
			c, err := openCompletion(dir, slog.New(slog.NewTextHandler(&logs, nil)))
			if err != nil {
				t.Fatalf("openCompletion() error = %v", err)
			}
			defer closeCompletion(t, c)
			if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "piece completion database is damaged") {
				t.Errorf("logs = %q, want a warning about the damaged database", out)
			}
			if got := readFile(t, path+damagedSuffix); !bytes.Equal(got, damaged) {
				t.Errorf("the set aside file has %d bytes, want the %d of the damaged one", len(got), len(damaged))
			}
			wantGet(t, c, pieceKey("a", 0), g.None[bool]())
			if err := c.Set(pieceKey("a", 0), g.Some(true)); err != nil {
				t.Fatal(err)
			}
			if err := c.Checkpoint([]metainfo.PieceKey{pieceKey("a", 0)}); err != nil {
				t.Fatalf("Checkpoint() on the new database error = %v", err)
			}
		})
	}
}

// TestCompletionRandomDamage: whatever bytes of a valid database are
// changed, opening it neither crashes nor hangs, and either works or sets
// the database aside.
func TestCompletionRandomDamage(t *testing.T) {
	src := t.TempDir()
	valid := readFile(t, writeCompletion(t, src, 2000))
	rng := rand.New(rand.NewChaCha8([32]byte{42}))
	for i := range 300 {
		data := bytes.Clone(valid)
		for range 1 + rng.IntN(8) {
			// Mostly headers and element tables, where it hurts most.
			page := rng.IntN(len(data) / 4096)
			data[page*4096+rng.IntN(64)] = byte(rng.Uint32())
		}
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, completionFileName), data)
		c, err := openCompletion(dir, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("damage %d: openCompletion() error = %v", i, err)
		}
		// Every record is readable.
		for j := range 2000 {
			if _, err := c.Get(pieceKey("a", j)); err != nil {
				t.Fatalf("damage %d: Get() error = %v", i, err)
			}
		}
		closeCompletion(t, c)
	}
}

// TestCompletionNotDamaged: errors that do not come from the content of the
// database fail, and nothing is set aside.
func TestCompletionNotDamaged(t *testing.T) {
	t.Run("locked", func(t *testing.T) {
		dir := t.TempDir()
		first := openTestCompletion(t, dir)
		defer closeCompletion(t, first)
		if _, err := openCompletion(dir, slog.New(slog.DiscardHandler)); !errors.Is(err, bbolt.ErrTimeout) {
			t.Errorf("second openCompletion() error = %v, want %v", err, bbolt.ErrTimeout)
		}
		assertNotSetAside(t, dir)
	})
	t.Run("directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, completionFileName), 0o750); err != nil {
			t.Fatal(err)
		}
		if _, err := openCompletion(dir, slog.New(slog.DiscardHandler)); err == nil || errors.Is(err, errDamaged) {
			t.Errorf("openCompletion() error = %v, want an error that is not errDamaged", err)
		}
		assertNotSetAside(t, dir)
	})
}

func assertNotSetAside(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, completionFileName+damagedSuffix)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the database was set aside: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, completionFileName)); err != nil {
		t.Errorf("the database is gone: %v", err)
	}
}

// findPage returns the id of the first page of type typ in the bolt
// database at path.
func findPage(t *testing.T, path, typ string) int {
	t.Helper()
	// Not read-only: Tx.Page needs the freelist, which only that loads.
	db, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck // only read
	id := -1
	err = db.View(func(tx *bbolt.Tx) error {
		for i := 2; int64(i)*4096 < tx.Size(); i++ {
			p, err := tx.Page(i)
			if err != nil {
				return err
			}
			if p != nil && p.Type == typ {
				id = i
				return nil
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if id < 0 {
		t.Fatalf("no %s page in %s", typ, path)
	}
	return id
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func truncate(t *testing.T, path string, size int64) {
	t.Helper()
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
}
