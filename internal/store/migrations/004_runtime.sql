CREATE TABLE runtime_identity (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1),
    owner TEXT NOT NULL
) STRICT;
INSERT INTO runtime_identity VALUES(1,lower(hex(randomblob(16))));

CREATE TABLE nepod_layout (
    nepod_id TEXT PRIMARY KEY,
    layout TEXT NOT NULL
) STRICT;
CREATE TABLE nepod_data (
    nepod_id TEXT NOT NULL REFERENCES nepod_layout(nepod_id),
    data_id TEXT NOT NULL,
    ready INTEGER NOT NULL DEFAULT 0 CHECK(ready IN (0,1)),
    device INTEGER NOT NULL DEFAULT 0,
    inode INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(nepod_id,data_id)
) STRICT;
CREATE TABLE runtime_observations (
    nepod_id TEXT PRIMARY KEY,
    generation INTEGER NOT NULL,
    container_id TEXT NOT NULL,
    state TEXT NOT NULL,
    health TEXT NOT NULL,
    error_code TEXT NOT NULL,
    observed_at INTEGER NOT NULL
) STRICT;
CREATE TABLE reconcile_budget (
    nepod_id TEXT PRIMARY KEY,
    generation INTEGER NOT NULL,
    attempts INTEGER NOT NULL,
    next_at INTEGER NOT NULL
) STRICT;
