CREATE TABLE schedules (
    kind TEXT NOT NULL CHECK (kind = 'Nepod'),
    resource_id TEXT NOT NULL,
    generation INTEGER NOT NULL,
    every_ns INTEGER NOT NULL CHECK (every_ns > 0),
    next_run_at INTEGER NOT NULL,
    enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)),
    PRIMARY KEY (kind, resource_id),
    FOREIGN KEY (kind, resource_id, generation) REFERENCES resource_generations (kind, id, generation)
) STRICT;
