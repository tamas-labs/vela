-- The torrents the user added and the settings changed at run time. The
-- states queued, downloading and seeding are not stored: they are worked out
-- again at startup.

CREATE TABLE torrents (
  info_hash    TEXT PRIMARY KEY,           -- 40 lowercase hexadecimal digits
  name         TEXT NOT NULL DEFAULT '',
  magnet       TEXT,
  metainfo     BLOB,                       -- the .torrent file
  save_path    TEXT NOT NULL,              -- relative to the download root
  paused       INTEGER NOT NULL DEFAULT 0, -- paused by the user
  queue_pos    INTEGER NOT NULL,
  added_at     TEXT NOT NULL,              -- UTC, RFC 3339
  completed_at TEXT,                       -- UTC, RFC 3339
  last_error   TEXT,
  CHECK (magnet IS NOT NULL OR metainfo IS NOT NULL)
);

CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
