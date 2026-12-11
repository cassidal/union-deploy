CREATE TABLE local_restores (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    backup_operation_id TEXT NOT NULL REFERENCES local_backups(operation_id),
    phase TEXT NOT NULL CHECK (phase IN ('pending','copying','checking','recovering','verified','failed')),
    container_id TEXT NOT NULL DEFAULT '',
    error_code TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL
) STRICT;
CREATE TABLE restore_events (
    sequence INTEGER PRIMARY KEY,
    operation_id TEXT NOT NULL REFERENCES local_restores(operation_id),
    phase TEXT NOT NULL,
    error_code TEXT NOT NULL,
    recorded_at INTEGER NOT NULL
) STRICT;
CREATE INDEX restore_events_operation ON restore_events(operation_id,sequence);
