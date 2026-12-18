-- The seed limits: how much of each torrent was uploaded, over every run of
-- the daemon, and why the service paused a torrent on its own. The pause of
-- the user stays in the paused column.

ALTER TABLE torrents ADD COLUMN uploaded_bytes INTEGER NOT NULL DEFAULT 0;    -- uploaded, over every run
ALTER TABLE torrents ADD COLUMN pause_reason TEXT;                            -- why the service paused it; NULL if it did not
ALTER TABLE torrents ADD COLUMN seed_limit_exempt INTEGER NOT NULL DEFAULT 0; -- the seed limits skip it
