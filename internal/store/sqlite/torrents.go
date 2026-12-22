package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/store"
)

var _ store.Store = (*DB)(nil)

// timeFormat is RFC 3339 in UTC with a fixed number of fraction digits, so
// that the stored times also sort as text.
const timeFormat = "2006-01-02T15:04:05.000000000Z"

// formatTime returns t in UTC as the database stores it; NULL for the zero
// time.
func formatTime(t time.Time) sql.NullString {
	if t.IsZero() {
		return sql.NullString{}
	}
	return sql.NullString{String: t.UTC().Format(timeFormat), Valid: true}
}

// parseTime reads a time stored by formatTime; NULL is the zero time.
func parseTime(s sql.NullString) (time.Time, error) {
	if !s.Valid {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s.String)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse time %q: %w", s.String, err)
	}
	return t.UTC(), nil
}

// nullString is s, or NULL if it is empty.
func nullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// nullBytes is b, or NULL if it is empty.
func nullBytes(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}

// CreateTorrent implements store.Store.
func (d *DB) CreateTorrent(ctx context.Context, t store.Torrent) (store.Torrent, error) {
	switch {
	case t.InfoHash.IsZero():
		return store.Torrent{}, fmt.Errorf("create torrent: %w: no info hash", store.ErrInvalid)
	case t.AddedAt.IsZero():
		return store.Torrent{}, fmt.Errorf("create torrent %s: %w: no time added", t.InfoHash, store.ErrInvalid)
	case t.Magnet == "" && len(t.MetaInfo) == 0:
		return store.Torrent{}, fmt.Errorf("create torrent %s: %w: neither a magnet link nor metainfo", t.InfoHash, store.ErrInvalid)
	}
	// One statement takes the next place in the order and inserts, so two
	// creates cannot get the same place. The WHERE true is the syntax SQLite
	// asks for before ON CONFLICT after a SELECT.
	err := d.db.QueryRowContext(ctx, `
		INSERT INTO torrents (info_hash, name, magnet, metainfo, save_path, paused, queue_pos, added_at, last_error)
		SELECT ?, ?, ?, ?, ?, ?, COALESCE(MAX(queue_pos), 0) + 1, ?, ? FROM torrents WHERE true
		ON CONFLICT (info_hash) DO NOTHING
		RETURNING queue_pos`,
		t.InfoHash.String(), t.Name, nullString(t.Magnet), nullBytes(t.MetaInfo), t.SavePath, t.Paused,
		formatTime(t.AddedAt), nullString(t.LastError),
	).Scan(&t.QueuePos)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Torrent{}, fmt.Errorf("create torrent %s: %w", t.InfoHash, store.ErrAlreadyExists)
	}
	if err != nil {
		return store.Torrent{}, fmt.Errorf("create torrent %s: %w", t.InfoHash, err)
	}
	t.MetaInfo = nullBytes(t.MetaInfo)
	t.HasMetaInfo = t.MetaInfo != nil
	t.AddedAt = t.AddedAt.UTC()
	t.CompletedAt = time.Time{}
	t.Removing, t.DeleteFiles = false, false
	t.UploadedBytes, t.PauseReason, t.SeedLimitExempt = 0, "", false
	t.SkipFiles = nil
	return t, nil
}

// torrentColumns are the columns scanTorrent reads, after the metainfo
// column the query chooses.
const torrentColumns = `info_hash, name, magnet, metainfo IS NOT NULL, save_path, paused, queue_pos, added_at, completed_at, last_error, removing, delete_files,
	uploaded_bytes, pause_reason, seed_limit_exempt, skip_files`

// scanner is a *sql.Row or *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

// scanTorrent reads a row of the metainfo column (or NULL) and
// torrentColumns.
func scanTorrent(row scanner) (store.Torrent, error) {
	var (
		t                               store.Torrent
		hash                            string
		magnet, lastError, pauseReason  sql.NullString
		addedAt, completedAt, skipFiles sql.NullString
	)
	err := row.Scan(&t.MetaInfo, &hash, &t.Name, &magnet, &t.HasMetaInfo, &t.SavePath, &t.Paused,
		&t.QueuePos, &addedAt, &completedAt, &lastError, &t.Removing, &t.DeleteFiles,
		&t.UploadedBytes, &pauseReason, &t.SeedLimitExempt, &skipFiles)
	if err != nil {
		return store.Torrent{}, err
	}
	if t.InfoHash, err = engine.ParseInfoHash(hash); err != nil {
		return store.Torrent{}, fmt.Errorf("torrent %q: %w", hash, err)
	}
	if t.AddedAt, err = parseTime(addedAt); err != nil {
		return store.Torrent{}, fmt.Errorf("torrent %s: added_at: %w", hash, err)
	}
	if t.CompletedAt, err = parseTime(completedAt); err != nil {
		return store.Torrent{}, fmt.Errorf("torrent %s: completed_at: %w", hash, err)
	}
	if skipFiles.Valid {
		if err := json.Unmarshal([]byte(skipFiles.String), &t.SkipFiles); err != nil {
			return store.Torrent{}, fmt.Errorf("torrent %s: skip_files: %w", hash, err)
		}
	}
	t.Magnet = magnet.String
	t.LastError = lastError.String
	t.PauseReason = pauseReason.String
	return t, nil
}

// GetTorrent implements store.Store.
func (d *DB) GetTorrent(ctx context.Context, hash engine.InfoHash) (store.Torrent, error) {
	row := d.db.QueryRowContext(ctx, `SELECT metainfo, `+torrentColumns+` FROM torrents WHERE info_hash = ?`, hash.String())
	t, err := scanTorrent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Torrent{}, fmt.Errorf("get torrent %s: %w", hash, store.ErrNotFound)
	}
	if err != nil {
		return store.Torrent{}, fmt.Errorf("get torrent %s: %w", hash, err)
	}
	return t, nil
}

// ListTorrents implements store.Store.
func (d *DB) ListTorrents(ctx context.Context) ([]store.Torrent, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT NULL, `+torrentColumns+` FROM torrents ORDER BY queue_pos, info_hash`)
	if err != nil {
		return nil, fmt.Errorf("list torrents: %w", err)
	}
	defer rows.Close() //nolint:errcheck // rows.Err reports the errors that matter
	var torrents []store.Torrent
	for rows.Next() {
		t, err := scanTorrent(rows)
		if err != nil {
			return nil, fmt.Errorf("list torrents: %w", err)
		}
		torrents = append(torrents, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list torrents: %w", err)
	}
	return torrents, nil
}

// update runs a statement that changes the row of one torrent, the info hash
// being its last argument, and returns ErrNotFound if there is no such row.
func (d *DB) update(ctx context.Context, op string, hash engine.InfoHash, query string, args ...any) error {
	res, err := d.db.ExecContext(ctx, query, append(args, hash.String())...)
	if err != nil {
		return fmt.Errorf("%s %s: %w", op, hash, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s %s: %w", op, hash, err)
	}
	if n == 0 {
		return fmt.Errorf("%s %s: %w", op, hash, store.ErrNotFound)
	}
	return nil
}

// SetPaused implements store.Store.
func (d *DB) SetPaused(ctx context.Context, hash engine.InfoHash, paused bool) error {
	return d.update(ctx, "set paused", hash, `UPDATE torrents SET paused = ? WHERE info_hash = ?`, paused)
}

// SetMetainfo implements store.Store.
func (d *DB) SetMetainfo(ctx context.Context, hash engine.InfoHash, name string, metainfo []byte) error {
	if len(metainfo) == 0 {
		return fmt.Errorf("set metainfo %s: %w: the metainfo is empty", hash, store.ErrInvalid)
	}
	return d.update(ctx, "set metainfo", hash, `UPDATE torrents SET name = ?, metainfo = ? WHERE info_hash = ?`, name, metainfo)
}

// SetCompleted implements store.Store.
func (d *DB) SetCompleted(ctx context.Context, hash engine.InfoHash, at time.Time) error {
	return d.update(ctx, "set completed", hash, `UPDATE torrents SET completed_at = ? WHERE info_hash = ?`, formatTime(at))
}

// SetError implements store.Store.
func (d *DB) SetError(ctx context.Context, hash engine.InfoHash, msg string) error {
	return d.update(ctx, "set error", hash, `UPDATE torrents SET last_error = ? WHERE info_hash = ?`, nullString(msg))
}

// SetRemoving implements store.Store.
func (d *DB) SetRemoving(ctx context.Context, hash engine.InfoHash, removing, deleteFiles bool) error {
	return d.update(ctx, "set removing", hash, `UPDATE torrents SET removing = ?, delete_files = ? WHERE info_hash = ?`,
		removing, removing && deleteFiles)
}

// SetUploaded implements store.Store.
func (d *DB) SetUploaded(ctx context.Context, uploaded map[engine.InfoHash]int64) (err error) {
	if len(uploaded) == 0 {
		return nil
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("set uploaded: %w", err)
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				err = errors.Join(err, fmt.Errorf("roll back: %w", rbErr))
			}
		}
	}()
	stmt, err := tx.PrepareContext(ctx, `UPDATE torrents SET uploaded_bytes = ? WHERE info_hash = ?`)
	if err != nil {
		return fmt.Errorf("set uploaded: %w", err)
	}
	defer stmt.Close() //nolint:errcheck // the commit reports the errors that matter
	// In the order of the hashes, so the writes are the same every time.
	for _, hash := range slices.SortedFunc(maps.Keys(uploaded), func(a, b engine.InfoHash) int {
		return bytes.Compare(a[:], b[:])
	}) {
		if _, err := stmt.ExecContext(ctx, uploaded[hash], hash.String()); err != nil {
			return fmt.Errorf("set uploaded %s: %w", hash, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("set uploaded: %w", err)
	}
	return nil
}

// SetPauseReason implements store.Store.
func (d *DB) SetPauseReason(ctx context.Context, hash engine.InfoHash, reason string, seedLimitExempt bool) error {
	return d.update(ctx, "set pause reason", hash, `UPDATE torrents SET pause_reason = ?, seed_limit_exempt = ? WHERE info_hash = ?`,
		nullString(reason), seedLimitExempt)
}

// SetSkipFiles implements store.Store.
func (d *DB) SetSkipFiles(ctx context.Context, hash engine.InfoHash, skip []int) error {
	var value sql.NullString
	if len(skip) > 0 {
		sorted := slices.Compact(slices.Sorted(slices.Values(skip)))
		if sorted[0] < 0 {
			return fmt.Errorf("set skip files %s: %w: file index %d is negative", hash, store.ErrInvalid, sorted[0])
		}
		data, err := json.Marshal(sorted)
		if err != nil {
			return fmt.Errorf("set skip files %s: %w", hash, err)
		}
		value = sql.NullString{String: string(data), Valid: true}
	}
	return d.update(ctx, "set skip files", hash, `UPDATE torrents SET skip_files = ? WHERE info_hash = ?`, value)
}

// MoveTorrent implements store.Store.
func (d *DB) MoveTorrent(ctx context.Context, hash engine.InfoHash, pos int64) (order []engine.InfoHash, err error) {
	if pos < 1 {
		return nil, fmt.Errorf("move torrent %s: %w: place %d is less than 1", hash, store.ErrInvalid, pos)
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("move torrent %s: %w", hash, err)
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				err = errors.Join(err, fmt.Errorf("roll back: %w", rbErr))
			}
		}
	}()

	type place struct {
		hash engine.InfoHash
		pos  int64
	}
	var places []place
	found := false
	rows, err := tx.QueryContext(ctx, `SELECT info_hash, queue_pos FROM torrents ORDER BY queue_pos, info_hash`)
	if err != nil {
		return nil, fmt.Errorf("move torrent %s: %w", hash, err)
	}
	for rows.Next() {
		var p place
		var h string
		if err := rows.Scan(&h, &p.pos); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("move torrent %s: %w", hash, err)
		}
		if p.hash, err = engine.ParseInfoHash(h); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("move torrent %s: torrent %q: %w", hash, h, err)
		}
		if p.hash == hash {
			found = true
			continue
		}
		places = append(places, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("move torrent %s: %w", hash, err)
	}
	if !found {
		return nil, fmt.Errorf("move torrent %s: %w", hash, store.ErrNotFound)
	}

	at := int(min(pos, int64(len(places))+1)) - 1
	// The moved torrent's old place is not known any more; -1 always
	// differs, so it is written.
	places = slices.Insert(places, at, place{hash: hash, pos: -1})
	stmt, err := tx.PrepareContext(ctx, `UPDATE torrents SET queue_pos = ? WHERE info_hash = ?`)
	if err != nil {
		return nil, fmt.Errorf("move torrent %s: %w", hash, err)
	}
	defer stmt.Close() //nolint:errcheck // the commit reports the errors that matter
	order = make([]engine.InfoHash, len(places))
	for i, p := range places {
		order[i] = p.hash
		if p.pos == int64(i+1) {
			continue
		}
		if _, err := stmt.ExecContext(ctx, i+1, p.hash.String()); err != nil {
			return nil, fmt.Errorf("move torrent %s: renumber %s: %w", hash, p.hash, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("move torrent %s: %w", hash, err)
	}
	return order, nil
}

// DeleteTorrent implements store.Store.
func (d *DB) DeleteTorrent(ctx context.Context, hash engine.InfoHash) error {
	return d.update(ctx, "delete torrent", hash, `DELETE FROM torrents WHERE info_hash = ?`)
}

// GetSetting implements store.Store.
func (d *DB) GetSetting(ctx context.Context, key string) (string, error) {
	var value string
	err := d.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("get setting %s: %w", key, store.ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("get setting %s: %w", key, err)
	}
	return value, nil
}

// upsertSetting is the statement that sets one setting.
const upsertSetting = `
	INSERT INTO settings (key, value) VALUES (?, ?)
	ON CONFLICT (key) DO UPDATE SET value = excluded.value`

// SetSetting implements store.Store.
func (d *DB) SetSetting(ctx context.Context, key, value string) error {
	if _, err := d.db.ExecContext(ctx, upsertSetting, key, value); err != nil {
		return fmt.Errorf("set setting %s: %w", key, err)
	}
	return nil
}

// SetSettings implements store.Store.
func (d *DB) SetSettings(ctx context.Context, values map[string]string) (err error) {
	if len(values) == 0 {
		return nil
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("set settings: %w", err)
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				err = errors.Join(err, fmt.Errorf("roll back: %w", rbErr))
			}
		}
	}()
	// In the order of the keys, so the writes are the same every time.
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if _, err := tx.ExecContext(ctx, upsertSetting, key, values[key]); err != nil {
			return fmt.Errorf("set setting %s: %w", key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("set settings: %w", err)
	}
	return nil
}
