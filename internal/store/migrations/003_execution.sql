CREATE TABLE operation_execution (
    operation_id TEXT PRIMARY KEY REFERENCES operations(id),
    plan_id TEXT NOT NULL DEFAULT '',
    step_index INTEGER NOT NULL DEFAULT 0 CHECK(step_index >= 0),
    phase TEXT NOT NULL DEFAULT 'queued' CHECK(phase IN ('queued','waiting_driver','ready','intent','verify','retry','blocked','done')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
    checks INTEGER NOT NULL DEFAULT 0 CHECK(checks >= 0),
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    error_code TEXT NOT NULL DEFAULT ''
) STRICT;

CREATE TABLE resource_maintenance (
    kind TEXT NOT NULL,
    resource_id TEXT NOT NULL,
    operation_id TEXT NOT NULL UNIQUE REFERENCES operations(id),
    generation INTEGER NOT NULL,
    reason TEXT NOT NULL,
    PRIMARY KEY(kind,resource_id),
    FOREIGN KEY(kind,resource_id) REFERENCES resources(kind,id)
) STRICT;

-- Old running entries contain no versioned plan or action checkpoint. Do not
-- invent a recovery plan or silently release their maintenance barrier.
INSERT INTO operation_execution(operation_id,phase,error_code)
SELECT id,CASE WHEN status='running' THEN 'blocked' ELSE 'queued' END,
    CASE WHEN status='running' THEN 'legacy_recovery_required' ELSE '' END
FROM operations WHERE status IN ('queued','running');
INSERT INTO resource_maintenance
SELECT kind,resource_id,id,generation,'legacy-recovery' FROM operations WHERE status='running';

CREATE TABLE operation_steps_v3 (
    operation_id TEXT NOT NULL REFERENCES operations(id),
    sequence INTEGER NOT NULL CHECK(sequence > 0),
    name TEXT NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('queued','running','completed','partial','failed','superseded')),
    error_code TEXT NOT NULL DEFAULT '',
    recorded_at INTEGER NOT NULL,
    phase TEXT NOT NULL DEFAULT '',
    step_index INTEGER NOT NULL DEFAULT 0,
    attempt INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(operation_id,sequence)
) STRICT;
INSERT INTO operation_steps_v3(operation_id,sequence,name,status,error_code,recorded_at)
SELECT operation_id,sequence,name,status,error_code,recorded_at FROM operation_steps;
DROP TABLE operation_steps;
ALTER TABLE operation_steps_v3 RENAME TO operation_steps;
