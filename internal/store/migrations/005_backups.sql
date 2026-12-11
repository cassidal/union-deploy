CREATE TABLE local_backups (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    phase TEXT NOT NULL CHECK(phase IN ('pending','copying','recovering','ready','failed')),
    container_id TEXT NOT NULL DEFAULT '',
    stop_confirmed INTEGER NOT NULL DEFAULT 0 CHECK(stop_confirmed IN (0,1)),
    error_code TEXT NOT NULL DEFAULT '',
    captured_at INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL
) STRICT;
CREATE TABLE backup_events (
    sequence INTEGER PRIMARY KEY,
    operation_id TEXT NOT NULL REFERENCES local_backups(operation_id),
    phase TEXT NOT NULL,
    error_code TEXT NOT NULL,
    recorded_at INTEGER NOT NULL
) STRICT;
CREATE INDEX backup_events_operation ON backup_events(operation_id,sequence);
