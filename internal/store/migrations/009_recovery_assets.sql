-- Existing in-flight backups may have issued Stop: default conservatively true.
-- New agents clear this bit atomically before preparing image/secrets, then
-- commit intent before the first Docker restart-policy/stop effect.
ALTER TABLE local_backups ADD COLUMN stop_requested INTEGER NOT NULL DEFAULT 1 CHECK(stop_requested IN (0,1));
