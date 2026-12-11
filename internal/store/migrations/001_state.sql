CREATE TABLE schema_migrations (
    version INTEGER PRIMARY KEY,
    checksum TEXT NOT NULL,
    applied_at INTEGER NOT NULL
) STRICT;

CREATE TABLE resources (
    kind TEXT NOT NULL,
    id TEXT NOT NULL,
    generation INTEGER NOT NULL CHECK (generation > 0),
    applied_generation INTEGER NOT NULL DEFAULT 0 CHECK (applied_generation >= 0 AND applied_generation <= generation),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (kind, id)
) STRICT;

CREATE TABLE resource_generations (
    kind TEXT NOT NULL,
    id TEXT NOT NULL,
    generation INTEGER NOT NULL CHECK (generation > 0),
    document BLOB NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (kind, id, generation),
    FOREIGN KEY (kind, id) REFERENCES resources (kind, id)
) STRICT;

CREATE TABLE operations (
    id TEXT PRIMARY KEY,
    request_id TEXT NOT NULL UNIQUE,
    kind TEXT NOT NULL,
    resource_id TEXT NOT NULL,
    generation INTEGER NOT NULL,
    type TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('queued','running','completed','partial','failed','superseded')),
    step TEXT NOT NULL DEFAULT '',
    revision INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
    error_code TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    FOREIGN KEY (kind, resource_id, generation) REFERENCES resource_generations (kind, id, generation)
) STRICT;

CREATE INDEX operations_pending ON operations (status, created_at, id);
CREATE UNIQUE INDEX operations_one_running ON operations (kind, resource_id) WHERE status = 'running';

CREATE TABLE requests (
    id TEXT PRIMARY KEY,
    fingerprint TEXT NOT NULL,
    operation_id TEXT NOT NULL UNIQUE REFERENCES operations (id)
) STRICT;

CREATE TABLE operation_steps (
    operation_id TEXT NOT NULL REFERENCES operations (id),
    sequence INTEGER NOT NULL CHECK (sequence > 0),
    name TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('running','completed','partial','failed','superseded')),
    error_code TEXT NOT NULL DEFAULT '',
    recorded_at INTEGER NOT NULL,
    PRIMARY KEY (operation_id, sequence)
) STRICT;
