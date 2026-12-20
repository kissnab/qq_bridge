ALTER TABLE approvals ADD COLUMN target_epoch INTEGER NOT NULL DEFAULT 0;

CREATE TABLE attempt_exposures (
    att_id TEXT NOT NULL PRIMARY KEY,
    exposure_complete INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL
);
