-- The file selection: the files of a torrent that are not downloaded, by
-- their index in the list of its files without the padding files.

ALTER TABLE torrents ADD COLUMN skip_files TEXT; -- JSON array of indexes; NULL if every file is selected
