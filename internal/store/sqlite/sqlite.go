package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"path/filepath"
	"strconv"

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver
)

// FileName is the name of the database file in the data directory.
const FileName = "vela.db"

// Connection settings, applied to every connection the driver opens.
const (
	// busyTimeout is how long a statement waits for a lock, in milliseconds.
	busyTimeout = 5000
	// cacheSizeKiB caps the page cache of the connection. The load is small;
	// memory on the NAS is not.
	cacheSizeKiB = 2048
	// checkpointTimeout is how long Close waits for readers to let the
	// write-ahead log be emptied, in milliseconds.
	checkpointTimeout = 1000
)

// DB is the daemon's database. It is safe for concurrent use; the statements
// run one at a time on a single connection.
type DB struct {
	db     *sql.DB
	path   string
	logger *slog.Logger
}

// Open opens the database file at path, creating it if it is missing, and
// applies the migrations it has not had yet, each in its own transaction. A
// failed migration is rolled back and Open returns its error. A nil logger
// discards the log.
func Open(ctx context.Context, path string, logger *slog.Logger) (*DB, error) {
	migrations, err := fs.Sub(embedded, "migrations")
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	return open(ctx, path, migrations, logger)
}

// open is Open with the migrations taken from fsys.
func open(ctx context.Context, path string, fsys fs.FS, logger *slog.Logger) (*DB, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	migrations, err := loadMigrations(fsys)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	name, err := dataSourceName(path)
	if err != nil {
		return nil, fmt.Errorf("open database %s: %w", path, err)
	}
	db, err := sql.Open("sqlite", name)
	if err != nil {
		return nil, fmt.Errorf("open database %s: %w", path, err)
	}
	// One connection: the daemon writes little, and with a single
	// connection no two statements wait for each other's locks.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	version, err := migrate(ctx, db, migrations, logger)
	if err != nil {
		_ = db.Close() // the migration error is the one to report
		return nil, fmt.Errorf("open database %s: %w", path, err)
	}
	logger.Info("database opened", "path", path, "schema_version", version)
	return &DB{db: db, path: path, logger: logger}, nil
}

// Close writes the write-ahead log back into the database file (a
// checkpoint), so the file holds everything on its own, e.g. for a backup,
// and closes the database. A failed checkpoint is only logged: the log stays
// next to the file, and the next Open applies it. The DB must not be used
// after Close.
func (d *DB) Close() error {
	// Close takes no context: checkpointTimeout bounds the checkpoint.
	if err := d.checkpoint(context.Background()); err != nil {
		d.logger.Warn("database checkpoint failed", "path", d.path, "err", err)
	}
	if err := d.db.Close(); err != nil {
		return fmt.Errorf("close database %s: %w", d.path, err)
	}
	d.logger.Info("database closed", "path", d.path)
	return nil
}

// checkpoint copies the write-ahead log into the database file and empties
// the log. It waits at most checkpointTimeout for other connections that
// read the database.
func (d *DB) checkpoint(ctx context.Context) error {
	// The connection is about to close, so its busy timeout can change: the
	// shutdown has a time budget, and the data is safe in the log anyway.
	if _, err := d.db.ExecContext(ctx, "PRAGMA busy_timeout = "+strconv.Itoa(checkpointTimeout)); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	var busy, frames, copied int
	err := d.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &copied)
	if err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("checkpoint: another connection reads the database (%d of %d log frames copied)", copied, frames)
	}
	return nil
}

// dataSourceName returns the driver's data source name for the database file
// at path: a file: URI, so that a '?' or '#' in the path is part of the
// name, with the connection settings as parameters.
func dataSourceName(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	params := url.Values{
		"_journal_mode": {"WAL"},
		"_synchronous":  {"NORMAL"},
		"_foreign_keys": {"on"},
		"_busy_timeout": {strconv.Itoa(busyTimeout)},
		// A negative cache_size is in KiB rather than in pages.
		"_pragma": {"cache_size(-" + strconv.Itoa(cacheSizeKiB) + ")"},
	}
	u := url.URL{Path: filepath.ToSlash(abs)}
	return "file:" + u.EscapedPath() + "?" + params.Encode(), nil
}
