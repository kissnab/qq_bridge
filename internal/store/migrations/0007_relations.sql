-- 04 §9.5：关系网条目的不可变快照。同一个人（群）、同一个内容哈希只存一份
CREATE TABLE relation_snapshots (
    snap_id       TEXT PRIMARY KEY,
    kind          TEXT NOT NULL,   -- person、group
    snap_key      TEXT NOT NULL,   -- 人员键或会话键
    path          TEXT NOT NULL,
    hash          TEXT NOT NULL,
    content       TEXT NOT NULL,
    parsed_json   TEXT NOT NULL,
    first_seen_at BIGINT NOT NULL
);
CREATE UNIQUE INDEX relation_snapshots_hash ON relation_snapshots(kind, snap_key, hash);
