package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"
)

// embedded holds the migrations, migrations/NNNN_name.sql. A migration is
// never changed once it is on main: a schema change is a new file with the
// next number.
//
//go:embed migrations/*.sql
var embedded embed.FS

// migration is one step of the schema.
type migration struct {
	version int    // the schema version after the migration, from 1
	name    string // the file name
	sql     string // the statements
}

// loadMigrations reads the *.sql files of fsys. Their names start with the
// version and an underscore, and the versions run from 1 without a gap.
func loadMigrations(fsys fs.FS) ([]migration, error) {
	names, err := fs.Glob(fsys, "*.sql") // sorted
	if err != nil {
		return nil, fmt.Errorf("list migrations: %w", err)
	}
	if len(names) == 0 {
		return nil, errors.New("no migrations")
	}
	migrations := make([]migration, 0, len(names))
	for i, name := range names {
		prefix, _, ok := strings.Cut(name, "_")
		version, err := strconv.Atoi(prefix)
		if !ok || err != nil {
			return nil, fmt.Errorf("migration %s: the name does not start with a version number and _", name)
		}
		if want := i + 1; version != want {
			return nil, fmt.Errorf("migration %s: version %d, want %d (versions run from 1 without a gap)", name, version, want)
		}
		text, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("read migration: %w", err)
		}
		migrations = append(migrations, migration{version: version, name: name, sql: string(text)})
	}
	return migrations, nil
}

// migrate applies the migrations newer than the schema version of the
// database (PRAGMA user_version), in order, each in its own transaction, and
// returns the new schema version. It refuses a database whose schema is newer
// than the migrations, written by a later version of vela.
func migrate(ctx context.Context, db *sql.DB, migrations []migration, logger *slog.Logger) (int, error) {
	var current int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return 0, fmt.Errorf("read schema version: %w", err)
	}
	latest := len(migrations)
	if current > latest {
		return 0, fmt.Errorf("schema version %d is newer than this vela knows (%d)", current, latest)
	}
	for _, m := range migrations[current:] {
		if err := apply(ctx, db, m); err != nil {
			return 0, fmt.Errorf("migration %s: %w", m.name, err)
		}
		logger.Info("database migrated", "schema_version", m.version, "migration", m.name)
	}
	return latest, nil
}

// apply runs one migration and sets the schema version in a transaction, so
// either both happen or neither.
func apply(ctx context.Context, db *sql.DB, m migration) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				err = errors.Join(err, fmt.Errorf("roll back: %w", rbErr))
			}
		}
	}()
	if _, err := tx.ExecContext(ctx, m.sql); err != nil {
		return err
	}
	// PRAGMA takes no bound parameters; the version is an int.
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = "+strconv.Itoa(m.version)); err != nil {
		return fmt.Errorf("set schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
