CREATE TABLE repository_data (
    repository_id TEXT PRIMARY KEY,
    ready INTEGER NOT NULL DEFAULT 0,
    device INTEGER NOT NULL DEFAULT 0,
    inode INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE TABLE repository_reconcile_budget (
    nepod_id TEXT PRIMARY KEY,
    generation INTEGER NOT NULL,
    attempts INTEGER NOT NULL,
    next_at INTEGER NOT NULL
) STRICT;
CREATE TABLE repository_observations (
    nepod_id TEXT PRIMARY KEY,
    generation INTEGER NOT NULL,
    container_id TEXT NOT NULL,
    state TEXT NOT NULL,
    health TEXT NOT NULL,
    error_code TEXT NOT NULL,
    observed_at INTEGER NOT NULL
) STRICT;
CREATE TABLE destination_repositories (
    destination_id TEXT NOT NULL,
    generation INTEGER NOT NULL,
    repository_id TEXT NOT NULL,
    PRIMARY KEY(destination_id,generation)
) STRICT;
CREATE TABLE remote_results (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    phase TEXT NOT NULL CHECK(phase IN ('running','completed','failed')),
    error_code TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE TABLE backup_deliveries (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    backup_operation_id TEXT NOT NULL REFERENCES local_backups(operation_id),
    phase TEXT NOT NULL DEFAULT 'pending' CHECK(phase IN ('pending','uploading','completed','failed')),
    snapshot_id TEXT NOT NULL DEFAULT '',
    error_code TEXT NOT NULL DEFAULT '',
    delivered_at INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX deliveries_backup ON backup_deliveries(backup_operation_id);

-- Allow a remote snapshot instead of a local backup reference. Preserve all
-- existing restore rows/events while rebuilding the NOT NULL constraint.
CREATE TABLE restore_events_saved AS SELECT * FROM restore_events;
DROP TABLE restore_events;
CREATE TABLE local_restores_new (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    backup_operation_id TEXT REFERENCES local_backups(operation_id),
    destination_id TEXT NOT NULL DEFAULT '',
    destination_generation INTEGER NOT NULL DEFAULT 0,
    snapshot_id TEXT NOT NULL DEFAULT '',
    phase TEXT NOT NULL CHECK (phase IN ('pending','copying','checking','recovering','verified','failed')),
    container_id TEXT NOT NULL DEFAULT '',
    error_code TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL,
    CHECK ((backup_operation_id IS NOT NULL AND destination_id='' AND destination_generation=0 AND snapshot_id='') OR
           (backup_operation_id IS NULL AND destination_id<>'' AND destination_generation>0 AND length(snapshot_id)=64))
) STRICT;
INSERT INTO local_restores_new(operation_id,backup_operation_id,phase,container_id,error_code,updated_at)
SELECT operation_id,backup_operation_id,phase,container_id,error_code,updated_at FROM local_restores;
DROP TABLE local_restores;
ALTER TABLE local_restores_new RENAME TO local_restores;
CREATE TABLE restore_events (
    sequence INTEGER PRIMARY KEY,
    operation_id TEXT NOT NULL REFERENCES local_restores(operation_id),
    phase TEXT NOT NULL,
    error_code TEXT NOT NULL,
    recorded_at INTEGER NOT NULL
) STRICT;
INSERT INTO restore_events SELECT * FROM restore_events_saved;
DROP TABLE restore_events_saved;
CREATE INDEX restore_events_operation ON restore_events(operation_id,sequence);
