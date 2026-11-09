-- 10（P1 只保存原图）：收到时下载，按 sha256 去重存放在 data/media/；媒体文件保留 90 天（00 §4.4）
CREATE TABLE media (
    med_id       TEXT PRIMARY KEY,
    sha256       TEXT NOT NULL UNIQUE,
    mime         TEXT NOT NULL,
    ext          TEXT NOT NULL,
    size         BIGINT NOT NULL,
    width        INTEGER NOT NULL DEFAULT 0,
    height       INTEGER NOT NULL DEFAULT 0,
    created_at   BIGINT NOT NULL,
    last_seen_at BIGINT NOT NULL
);

-- 每个图片段的下载结果：saved、failed、expired（文件已按保留期删除）
CREATE TABLE media_refs (
    msg_seq BIGINT NOT NULL,
    seg_idx INTEGER NOT NULL,
    med_id  TEXT NOT NULL DEFAULT '',
    state   TEXT NOT NULL,
    reason  TEXT NOT NULL DEFAULT '',
    at      BIGINT NOT NULL,
    PRIMARY KEY (msg_seq, seg_idx)
);
CREATE INDEX media_refs_med ON media_refs(med_id);
