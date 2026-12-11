ALTER TABLE schedules ADD COLUMN run_sequence INTEGER NOT NULL DEFAULT 0;
ALTER TABLE schedules ADD COLUMN last_run_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE schedules ADD COLUMN last_operation_id TEXT NOT NULL DEFAULT '';
ALTER TABLE schedules ADD COLUMN error_code TEXT NOT NULL DEFAULT '';
CREATE TABLE automation_clock (id INTEGER PRIMARY KEY CHECK(id=1), last_tick INTEGER NOT NULL);
INSERT INTO automation_clock VALUES(1,0);
CREATE TABLE delivery_jobs (
 root_id TEXT PRIMARY KEY REFERENCES backup_deliveries(operation_id),
 latest_id TEXT NOT NULL UNIQUE REFERENCES backup_deliveries(operation_id),
 attempts INTEGER NOT NULL CHECK(attempts BETWEEN 1 AND 5),
 next_at INTEGER NOT NULL DEFAULT 0,
 state TEXT NOT NULL DEFAULT 'active' CHECK(state IN ('active','waiting','completed','exhausted','stopped')),
 error_code TEXT NOT NULL DEFAULT ''
) STRICT;
-- Existing deliveries are enrolled once; immutable completed operations remain unchanged.
INSERT INTO delivery_jobs(root_id,latest_id,attempts) SELECT operation_id,operation_id,1 FROM backup_deliveries;
CREATE TABLE delivery_attempts (
 operation_id TEXT PRIMARY KEY REFERENCES backup_deliveries(operation_id),
 root_id TEXT NOT NULL REFERENCES delivery_jobs(root_id),
 attempt INTEGER NOT NULL,
 UNIQUE(root_id,attempt)
) STRICT;
INSERT INTO delivery_attempts SELECT operation_id,operation_id,1 FROM backup_deliveries;
CREATE TABLE staging_gc (
 operation_id TEXT PRIMARY KEY REFERENCES local_backups(operation_id),
 state TEXT NOT NULL CHECK(state IN ('deleting','deleted')),
 reason TEXT NOT NULL,
 updated_at INTEGER NOT NULL
) STRICT;
CREATE TABLE staging_observation (
 id INTEGER PRIMARY KEY CHECK(id=1),
 bytes INTEGER NOT NULL, copies INTEGER NOT NULL, free_bytes INTEGER NOT NULL,
 max_bytes INTEGER NOT NULL, max_copies INTEGER NOT NULL,
 error_code TEXT NOT NULL, observed_at INTEGER NOT NULL
) STRICT;
