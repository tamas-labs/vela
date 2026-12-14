package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// testLogger returns a logger that writes to the returned buffer.
func testLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, nil)), &buf
}

// migrationFS returns migrations named 0001_m.sql, 0002_m.sql, ... with the
// given statements.
func migrationFS(stmts ...string) fstest.MapFS {
	fsys := fstest.MapFS{}
	for i, s := range stmts {
		fsys[fmt.Sprintf("%04d_m.sql", i+1)] = &fstest.MapFile{Data: []byte(s)}
	}
	return fsys
}

// openFS opens the database at path with the migrations of fsys and closes
// it when the test ends.
func openFS(t *testing.T, path string, fsys fstest.MapFS, logger *slog.Logger) *DB {
	t.Helper()
	db, err := open(context.Background(), path, fsys, logger)
	if err != nil {
		t.Fatalf("open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// userVersion returns PRAGMA user_version of db.
func userVersion(t *testing.T, db *DB) int {
	t.Helper()
	var v int
	if err := db.db.QueryRowContext(context.Background(), "PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// tableExists reports whether db has a table with the given name.
func tableExists(t *testing.T, db *DB, name string) bool {
	t.Helper()
	var n int
	err := db.db.QueryRowContext(context.Background(),
		"SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = ?", name).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func TestOpenCreatesDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	logger, log := testLogger()
	db, err := Open(context.Background(), path, logger)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer db.Close() //nolint:errcheck // test cleanup

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database file: %v", err)
	}
	sub, err := fs.Sub(embedded, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	migrations, err := loadMigrations(sub)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := userVersion(t, db), len(migrations); got != want {
		t.Errorf("schema version = %d, want %d (every embedded migration)", got, want)
	}
	for _, want := range []string{"msg=\"database migrated\" schema_version=1 migration=0001_init.sql", "msg=\"database opened\""} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log does not contain %q:\n%s", want, log)
		}
	}
}

func TestConnectionSettings(t *testing.T) {
	db := openFS(t, filepath.Join(t.TempDir(), FileName), migrationFS(""), nil)
	for _, tc := range []struct {
		pragma string
		want   string
	}{
		{"journal_mode", "wal"},
		{"synchronous", "1"}, // NORMAL
		{"foreign_keys", "1"},
		{"busy_timeout", "5000"},
		{"cache_size", "-2048"},
	} {
		var got string
		if err := db.db.QueryRowContext(context.Background(), "PRAGMA "+tc.pragma).Scan(&got); err != nil {
			t.Fatalf("PRAGMA %s: %v", tc.pragma, err)
		}
		if got != tc.want {
			t.Errorf("PRAGMA %s = %s, want %s", tc.pragma, got, tc.want)
		}
	}
	if got := db.db.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("MaxOpenConnections = %d, want 1", got)
	}
}

func TestMigrationsRunOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	// The second open fails if a migration runs again: the table exists.
	fsys := migrationFS("CREATE TABLE a (x INTEGER)")
	first := openFS(t, path, fsys, nil)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	logger, log := testLogger()
	db := openFS(t, path, fsys, logger)
	if got := userVersion(t, db); got != 1 {
		t.Errorf("schema version = %d, want 1", got)
	}
	if strings.Contains(log.String(), "database migrated") {
		t.Errorf("second open migrated again:\n%s", log)
	}
}

func TestNewMigrationsOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	first := openFS(t, path, migrationFS("CREATE TABLE a (x INTEGER)"), nil)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	logger, log := testLogger()
	// Two statements in one migration.
	db := openFS(t, path, migrationFS(
		"CREATE TABLE a (x INTEGER)",
		"CREATE TABLE b (x INTEGER); CREATE TABLE c (x INTEGER);",
	), logger)
	if got := userVersion(t, db); got != 2 {
		t.Errorf("schema version = %d, want 2", got)
	}
	for _, table := range []string{"a", "b", "c"} {
		if !tableExists(t, db, table) {
			t.Errorf("table %s is missing", table)
		}
	}
	if got := strings.Count(log.String(), "database migrated"); got != 1 {
		t.Errorf("migrations applied = %d, want 1:\n%s", got, log)
	}
}

func TestFailedMigrationRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	fsys := migrationFS(
		"CREATE TABLE a (x INTEGER)",
		"CREATE TABLE b (x INTEGER); INSERT INTO missing VALUES (1);",
	)
	_, err := open(context.Background(), path, fsys, nil)
	if err == nil || !strings.Contains(err.Error(), "migration 0002_m.sql") {
		t.Fatalf("open() error = %v, want a 0002_m.sql migration error", err)
	}

	// The first migration stays, the second left nothing behind.
	db := openFS(t, path, migrationFS("CREATE TABLE a (x INTEGER)"), nil)
	if got := userVersion(t, db); got != 1 {
		t.Errorf("schema version = %d, want 1", got)
	}
	if !tableExists(t, db, "a") {
		t.Error("table a of the first migration is missing")
	}
	if tableExists(t, db, "b") {
		t.Error("table b of the failed migration exists")
	}
}

func TestNewerSchemaRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	first := openFS(t, path, migrationFS("", ""), nil)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := open(context.Background(), path, migrationFS(""), nil)
	if err == nil || !strings.Contains(err.Error(), "schema version 2 is newer than this vela knows (1)") {
		t.Fatalf("open() error = %v, want a newer schema error", err)
	}
}

func TestInvalidMigrations(t *testing.T) {
	file := &fstest.MapFile{Data: []byte("")}
	for _, tc := range []struct {
		name string
		fsys fstest.MapFS
		want string
	}{
		{"none", fstest.MapFS{}, "no migrations"},
		{"no version", fstest.MapFS{"init.sql": file}, "init.sql: the name does not start with a version number"},
		{"not a number", fstest.MapFS{"one_init.sql": file}, "one_init.sql: the name does not start with a version number"},
		{"starts at 2", fstest.MapFS{"0002_init.sql": file}, "0002_init.sql: version 2, want 1"},
		{"gap", fstest.MapFS{"0001_a.sql": file, "0003_c.sql": file}, "0003_c.sql: version 3, want 2"},
		{"duplicate", fstest.MapFS{"0001_a.sql": file, "0001_b.sql": file}, "0001_b.sql: version 1, want 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), FileName)
			_, err := open(context.Background(), path, tc.fsys, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("open() error = %v, want %q", err, tc.want)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("database file was created (Stat error = %v)", err)
			}
		})
	}
}

func TestOpenErrors(t *testing.T) {
	dir := t.TempDir()
	garbage := filepath.Join(dir, "garbage.db")
	if err := os.WriteFile(garbage, bytes.Repeat([]byte("not a database "), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		path string
	}{
		{"missing directory", filepath.Join(dir, "missing", FileName)},
		{"directory", dir},
		{"not a database", garbage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Open(context.Background(), tc.path, nil); err == nil {
				t.Fatal("Open() error = nil, want an error")
			}
		})
	}
}

func TestPathWithSpecialCharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a b?c#d%20")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, FileName)
	openFS(t, path, migrationFS(""), nil)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database file: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), FileName) {
			t.Errorf("unexpected file %q in the directory", e.Name())
		}
	}
}

func TestCloseLogs(t *testing.T) {
	logger, log := testLogger()
	db, err := open(context.Background(), filepath.Join(t.TempDir(), FileName), migrationFS(""), logger)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if !strings.Contains(log.String(), "database closed") {
		t.Errorf("log does not contain database closed:\n%s", log)
	}
}

func TestCloseCheckpoints(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	db, err := open(context.Background(), path, migrationFS("CREATE TABLE t (v TEXT)"), nil)
	if err != nil {
		t.Fatal(err)
	}
	// A second connection keeps the database open, so SQLite does not
	// delete the log itself when db closes: only the checkpoint empties it.
	other, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close() //nolint:errcheck // test cleanup
	if err := other.PingContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(context.Background(), "INSERT INTO t VALUES ('kept')"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path + "-wal"); err != nil || fi.Size() == 0 {
		t.Fatalf("write-ahead log before Close: %v, %v; want it holding the insert", fi, err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if fi, err := os.Stat(path + "-wal"); err == nil && fi.Size() != 0 {
		t.Errorf("write-ahead log after Close has %d bytes, want it empty", fi.Size())
	}
	var v string
	if err := other.QueryRowContext(context.Background(), "SELECT v FROM t").Scan(&v); err != nil || v != "kept" {
		t.Errorf("row after Close = %q, %v; want kept", v, err)
	}
}

func TestCloseBusyCheckpoint(t *testing.T) {
	logger, log := testLogger()
	path := filepath.Join(t.TempDir(), FileName)
	db, err := open(context.Background(), path, migrationFS("CREATE TABLE t (v TEXT)"), logger)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(context.Background(), "INSERT INTO t VALUES ('kept')"); err != nil {
		t.Fatal(err)
	}
	// An open read transaction on another connection blocks the checkpoint.
	other, err := sql.Open("sqlite", "file:"+path+"?_busy_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close() //nolint:errcheck // test cleanup
	tx, err := other.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck // read-only
	var n int
	if err := tx.QueryRowContext(context.Background(), "SELECT count(*) FROM t").Scan(&n); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v, want only a logged warning", err)
	}
	// Not the 5s busy_timeout of the other statements: the shutdown has a
	// time budget.
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Close took %v with a reader in the way, want about 1s", elapsed)
	}
	if !strings.Contains(log.String(), "database checkpoint failed") || !strings.Contains(log.String(), "database closed") {
		t.Errorf("log does not show the failed checkpoint and the close:\n%s", log)
	}
}
