-- A removal that has not finished: Remove marks the row before it takes the
-- torrent out of the engine and deletes the row last. If the daemon stops in
-- between, or the row cannot be deleted, the next start finishes the removal
-- instead of putting the torrent back.

ALTER TABLE torrents ADD COLUMN removing INTEGER NOT NULL DEFAULT 0;     -- removed by the user
ALTER TABLE torrents ADD COLUMN delete_files INTEGER NOT NULL DEFAULT 0; -- with its files
