package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/store"
)

var _ store.WatchFiles = (*DB)(nil)

// GetWatchFile implements store.WatchFiles.
func (d *DB) GetWatchFile(ctx context.Context, path string) (store.WatchFile, error) {
	f := store.WatchFile{Path: path}
	var modTime, processedAt, hash sql.NullString
	err := d.db.QueryRowContext(ctx,
		`SELECT size, mod_time, info_hash, result, processed_at FROM watch_files WHERE path = ?`, path,
	).Scan(&f.Size, &modTime, &hash, &f.Result, &processedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return store.WatchFile{}, fmt.Errorf("get watched file %s: %w", path, store.ErrNotFound)
	}
	if err != nil {
		return store.WatchFile{}, fmt.Errorf("get watched file %s: %w", path, err)
	}
	if f.ModTime, err = parseTime(modTime); err != nil {
		return store.WatchFile{}, fmt.Errorf("get watched file %s: %w", path, err)
	}
	if f.ProcessedAt, err = parseTime(processedAt); err != nil {
		return store.WatchFile{}, fmt.Errorf("get watched file %s: %w", path, err)
	}
	if hash.Valid {
		if f.InfoHash, err = engine.ParseInfoHash(hash.String); err != nil {
			return store.WatchFile{}, fmt.Errorf("get watched file %s: %w", path, err)
		}
	}
	return f, nil
}

// PutWatchFile implements store.WatchFiles.
func (d *DB) PutWatchFile(ctx context.Context, f store.WatchFile) error {
	switch {
	case f.Path == "":
		return fmt.Errorf("put watched file: %w: no path", store.ErrInvalid)
	case f.ProcessedAt.IsZero():
		return fmt.Errorf("put watched file %s: %w: no time processed", f.Path, store.ErrInvalid)
	}
	var hash sql.NullString
	if !f.InfoHash.IsZero() {
		hash = sql.NullString{String: f.InfoHash.String(), Valid: true}
	}
	// A zero ModTime is stored as the zero time, not NULL: the column is
	// required, and the zero time compares equal again when read back.
	modTime := f.ModTime.UTC().Format(timeFormat)
	_, err := d.db.ExecContext(ctx, `
		INSERT INTO watch_files (path, size, mod_time, info_hash, result, processed_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (path) DO UPDATE SET
			size = excluded.size, mod_time = excluded.mod_time, info_hash = excluded.info_hash,
			result = excluded.result, processed_at = excluded.processed_at`,
		f.Path, f.Size, modTime, hash, f.Result, formatTime(f.ProcessedAt))
	if err != nil {
		return fmt.Errorf("put watched file %s: %w", f.Path, err)
	}
	return nil
}

// WatchFilePaths implements store.WatchFiles.
func (d *DB) WatchFilePaths(ctx context.Context, after string, limit int) ([]string, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT path FROM watch_files WHERE path > ? ORDER BY path LIMIT ?`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("list watched files: %w", err)
	}
	defer rows.Close() //nolint:errcheck // rows.Err reports what matters
	paths := []string{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("list watched files: %w", err)
		}
		paths = append(paths, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list watched files: %w", err)
	}
	return paths, nil
}

// DeleteWatchFile implements store.WatchFiles.
func (d *DB) DeleteWatchFile(ctx context.Context, path string) error {
	if _, err := d.db.ExecContext(ctx, `DELETE FROM watch_files WHERE path = ?`, path); err != nil {
		return fmt.Errorf("delete watched file %s: %w", path, err)
	}
	return nil
}
