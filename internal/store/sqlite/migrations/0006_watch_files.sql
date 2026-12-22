-- The watch folder: the .torrent files under the download root that were
-- processed, so that each is processed once. A file is processed again only
-- if its size or modification time changes; the rescans delete the rows of
-- the files that are gone.

CREATE TABLE watch_files (
  path         TEXT PRIMARY KEY, -- relative to the download root, slash-separated
  size         INTEGER NOT NULL,
  mod_time     TEXT NOT NULL,    -- UTC, RFC 3339
  info_hash    TEXT,             -- NULL if the file is not a valid .torrent
  result       TEXT NOT NULL,    -- added, alreadyExists, invalid or skipped
  processed_at TEXT NOT NULL     -- UTC, RFC 3339
);
