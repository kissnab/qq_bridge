-- 11 §8：样例与回放。正式数据库中只有样例和结果；回放空间是单独的数据库文件
CREATE TABLE samples (
    smp_id       TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    source       TEXT NOT NULL,            -- forward、chat
    state        TEXT NOT NULL,            -- importing、draft、approved、deleted
    count        INTEGER NOT NULL DEFAULT 0,
    flags        TEXT NOT NULL DEFAULT '', -- SAMPLE_STITCH_AMBIGUOUS 等
    content_hash TEXT NOT NULL DEFAULT '', -- 确认时的内容哈希；回放前核对（AC-11-25）
    created_at   BIGINT NOT NULL,
    approved_at  BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE sample_messages (
    smp_id        TEXT NOT NULL,
    seq           INTEGER NOT NULL,
    speaker       TEXT NOT NULL,           -- self、account、member
    alias         TEXT NOT NULL DEFAULT '',
    at            BIGINT NOT NULL,
    segments_json TEXT NOT NULL,
    signals       TEXT NOT NULL DEFAULT '', -- at_me、reply_to_me、name_mention，逗号分隔
    PRIMARY KEY (smp_id, seq)
);

CREATE TABLE sample_sources (
    smp_id  TEXT NOT NULL,
    seq     INTEGER NOT NULL,
    msg_seq BIGINT NOT NULL,
    PRIMARY KEY (smp_id, seq)
);

CREATE TABLE sample_aliases (
    smp_id   TEXT NOT NULL,
    original TEXT NOT NULL,
    alias    TEXT NOT NULL,
    PRIMARY KEY (smp_id, original)
);

CREATE TABLE sample_points (
    smp_id TEXT NOT NULL,
    seq    INTEGER NOT NULL,
    kind   TEXT NOT NULL,                  -- question、quiet、random、mention、manual
    PRIMARY KEY (smp_id, seq)
);

CREATE TABLE sample_baselines (
    smp_id  TEXT NOT NULL,
    seq     INTEGER NOT NULL,
    outcome TEXT NOT NULL,                 -- not_woken、wake_failed、silent、replied_sent、replied_unsent、outside_sample
    reply   TEXT NOT NULL DEFAULT '',      -- 匿名化后的实际回复
    PRIMARY KEY (smp_id, seq)
);

CREATE TABLE sample_media (
    smp_id TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    name   TEXT NOT NULL,
    size   BIGINT NOT NULL,
    PRIMARY KEY (smp_id, sha256)
);

CREATE TABLE replay_runs (
    rpl_id     TEXT PRIMARY KEY,
    samples    TEXT NOT NULL,
    candidates TEXT NOT NULL,
    state      TEXT NOT NULL,              -- running、paused、done、failed
    reason     TEXT NOT NULL DEFAULT '',
    started_at BIGINT NOT NULL,
    ended_at   BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE replay_items (
    rpl_id        TEXT NOT NULL,
    smp_id        TEXT NOT NULL,
    seq           INTEGER NOT NULL,
    candidate     TEXT NOT NULL,
    base_hash     TEXT NOT NULL DEFAULT '',
    cand_hash     TEXT NOT NULL DEFAULT '',
    att_id        TEXT NOT NULL DEFAULT '',
    state         TEXT NOT NULL,           -- pending、done、failed、mismatch
    silent        BOOLEAN NOT NULL DEFAULT FALSE,
    reply         TEXT NOT NULL DEFAULT '', -- 回复的消息，每条一行；长内容在最后
    messages      INTEGER NOT NULL DEFAULT 0,
    quotes        INTEGER NOT NULL DEFAULT 0,
    long_form     BOOLEAN NOT NULL DEFAULT FALSE,
    main_invalid  BOOLEAN NOT NULL DEFAULT FALSE,
    fixed         BOOLEAN NOT NULL DEFAULT FALSE,
    error_class   TEXT NOT NULL DEFAULT '',
    input_tokens  BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    label         TEXT NOT NULL DEFAULT '', -- 盲评中的匿名标签
    PRIMARY KEY (rpl_id, smp_id, seq, candidate)
);

CREATE TABLE replay_scores (
    rpl_id    TEXT NOT NULL,
    smp_id    TEXT NOT NULL,
    seq       INTEGER NOT NULL,
    label     TEXT NOT NULL,
    candidate TEXT NOT NULL,
    score     INTEGER NOT NULL,
    tags      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (rpl_id, smp_id, seq, label)
);
