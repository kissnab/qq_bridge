-- P0：通道、消息入口、追溯、系统消息的发送、告警（00 §4.3；01 §9；06 §9；12 §11）

CREATE TABLE decisions (
    dec_id       TEXT PRIMARY KEY,
    at           INTEGER NOT NULL,
    module       TEXT NOT NULL,
    subject_type TEXT NOT NULL DEFAULT '',
    subject_id   TEXT NOT NULL DEFAULT '',
    outcome      TEXT NOT NULL,
    reason_code  TEXT NOT NULL,
    refs_json    TEXT NOT NULL DEFAULT '[]',
    detail_json  TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX decisions_subject ON decisions(subject_type, subject_id);
CREATE INDEX decisions_at ON decisions(at);

-- 01 §9.1：只保存已准入会话的事件，30 天
CREATE TABLE raw_events (
    raw_id       TEXT PRIMARY KEY,
    post_type    TEXT NOT NULL,
    detail_type  TEXT NOT NULL DEFAULT '',
    chat         TEXT NOT NULL DEFAULT '',
    dedupe_key   TEXT NOT NULL UNIQUE,
    payload_json TEXT NOT NULL,
    received_at  INTEGER NOT NULL
);
CREATE INDEX raw_events_received ON raw_events(received_at);

-- 01 §9.2：没有正文、名字和媒体字段
CREATE TABLE rejected_events (
    id          INTEGER PRIMARY KEY,
    chat        TEXT NOT NULL DEFAULT '',
    post_type   TEXT NOT NULL DEFAULT '',
    detail_type TEXT NOT NULL DEFAULT '',
    reason_code TEXT NOT NULL,
    minute      INTEGER NOT NULL,
    count       INTEGER NOT NULL,
    first_at    INTEGER NOT NULL,
    last_at     INTEGER NOT NULL,
    size        INTEGER NOT NULL DEFAULT 0,
    UNIQUE (chat, post_type, detail_type, reason_code, minute)
);

-- 01 §9.3
CREATE TABLE chats (
    chat          TEXT PRIMARY KEY,
    type          TEXT NOT NULL,
    display_name  TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL,           -- pending、active、disabled、left
    status_by     TEXT NOT NULL DEFAULT '',
    status_at     INTEGER NOT NULL,
    status_epoch  INTEGER NOT NULL DEFAULT 0,
    first_seen_at INTEGER NOT NULL
);

-- 01 §9.7
CREATE TABLE chat_admissions (
    id        INTEGER PRIMARY KEY,
    chat      TEXT NOT NULL,
    from_time INTEGER NOT NULL,
    to_time   INTEGER,                    -- NULL：仍在准入
    epoch     INTEGER NOT NULL
);
CREATE INDEX chat_admissions_chat ON chat_admissions(chat, from_time);

CREATE TABLE chat_sync (
    chat                  TEXT PRIMARY KEY,
    verified_time         INTEGER NOT NULL,   -- 已核对到的平台时间（UTC 毫秒）
    verified_platform_id  TEXT NOT NULL DEFAULT '',
    last_backfill_at      INTEGER NOT NULL DEFAULT 0,
    last_result           TEXT NOT NULL DEFAULT '',
    resync_due_at         INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE chat_gaps (
    id          INTEGER PRIMARY KEY,
    chat        TEXT NOT NULL,
    from_time   INTEGER NOT NULL,
    to_time     INTEGER NOT NULL,
    reason_code TEXT NOT NULL,
    detected_at INTEGER NOT NULL
);

-- 01 §9.8：单行
CREATE TABLE channel_state (
    id             INTEGER PRIMARY KEY CHECK (id = 1),
    state          TEXT NOT NULL,
    since          INTEGER NOT NULL,
    last_frame_at  INTEGER NOT NULL DEFAULT 0,
    last_online_at INTEGER NOT NULL DEFAULT 0,
    reason         TEXT NOT NULL DEFAULT ''
);

-- 01 §9.4：没有“是否维护者”的字段
CREATE TABLE people (
    person          TEXT PRIMARY KEY,
    latest_nickname TEXT NOT NULL DEFAULT '',
    is_friend       INTEGER NOT NULL DEFAULT 0,
    first_seen_at   INTEGER NOT NULL,
    last_seen_at    INTEGER NOT NULL
);

-- 01 §9.5
CREATE TABLE messages (
    msg_seq           INTEGER PRIMARY KEY AUTOINCREMENT,
    chat              TEXT NOT NULL,
    platform_msg_id   TEXT NOT NULL,
    sender            TEXT NOT NULL,
    sender_name       TEXT NOT NULL DEFAULT '',
    sender_card       TEXT NOT NULL DEFAULT '',
    from_self         INTEGER NOT NULL DEFAULT 0,
    self_source       TEXT NOT NULL DEFAULT '',   -- echo、backfill、send_response
    out_id            TEXT UNIQUE,
    kind              TEXT NOT NULL DEFAULT 'chat', -- chat、command、system、system_suspect
    origin            TEXT NOT NULL,              -- realtime、backfill、send_response
    segments_json     TEXT NOT NULL,
    text              TEXT NOT NULL DEFAULT '',
    at_me             INTEGER NOT NULL DEFAULT 0,
    name_mention      INTEGER NOT NULL DEFAULT 0,
    reply_to_me       INTEGER NOT NULL DEFAULT 0,
    reply_platform_id TEXT NOT NULL DEFAULT '',
    reply_to_seq      INTEGER,
    flags             TEXT NOT NULL DEFAULT '[]',  -- JSON 数组
    forward_state     TEXT NOT NULL DEFAULT '',   -- ''、pending、done、unavailable
    forward_count     INTEGER NOT NULL DEFAULT 0,
    platform_time     INTEGER NOT NULL,
    received_at       INTEGER NOT NULL,
    echo_at           INTEGER NOT NULL DEFAULT 0,
    recalled_at       INTEGER NOT NULL DEFAULT 0,
    recalled_by       TEXT NOT NULL DEFAULT '',
    raw_id            TEXT NOT NULL DEFAULT '',
    content_ver       INTEGER NOT NULL DEFAULT 1,
    UNIQUE (chat, platform_msg_id)
);
CREATE INDEX messages_chat_seq ON messages(chat, msg_seq);
CREATE INDEX messages_chat_time ON messages(chat, platform_time);
CREATE INDEX messages_reply ON messages(chat, reply_platform_id) WHERE reply_to_seq IS NULL AND reply_platform_id <> '';

-- 全文搜索：应用层二元切分后写入（00 §1）
CREATE VIRTUAL TABLE messages_fts USING fts5(tokens, content='', contentless_delete=1);

-- 01 §9.6
CREATE TABLE forward_nodes (
    msg_seq       INTEGER NOT NULL,
    idx           INTEGER NOT NULL,
    claimed_name  TEXT NOT NULL DEFAULT '',
    node_time     INTEGER NOT NULL DEFAULT 0,
    segments_json TEXT NOT NULL,
    PRIMARY KEY (msg_seq, idx)
);

-- 撤回先于消息到达（01 §5.9）
CREATE TABLE pending_recalls (
    chat            TEXT NOT NULL,
    platform_msg_id TEXT NOT NULL,
    recalled_at     INTEGER NOT NULL,
    recalled_by     TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (chat, platform_msg_id)
);

-- 06 §9.1。P0 只有系统消息（source=system）
CREATE TABLE outbox (
    out_id              TEXT PRIMARY KEY,
    source              TEXT NOT NULL,          -- reply、system
    wak_id              TEXT NOT NULL DEFAULT '',
    att_id              TEXT NOT NULL DEFAULT '',
    bat_id              TEXT NOT NULL DEFAULT '',
    ses_id              TEXT NOT NULL DEFAULT '',
    chat                TEXT NOT NULL,
    ordinal             INTEGER NOT NULL DEFAULT 0,
    kind                TEXT NOT NULL DEFAULT 'text',
    text                TEXT NOT NULL,
    quote_seq           INTEGER,
    state               TEXT NOT NULL,          -- pending、sending、sent、failed、unknown、expired、blocked、cancelled
    reason_code         TEXT NOT NULL DEFAULT '',
    platform_message_id TEXT UNIQUE,
    retry_count         INTEGER NOT NULL DEFAULT 0,
    next_attempt_at     INTEGER NOT NULL DEFAULT 0,
    published_at        INTEGER NOT NULL,
    send_started_at     INTEGER NOT NULL DEFAULT 0,
    sent_at             INTEGER NOT NULL DEFAULT 0,
    confirm_closed_at   INTEGER NOT NULL DEFAULT 0,
    expires_at          INTEGER NOT NULL,
    result_ver          INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX outbox_chat_state ON outbox(chat, state);

-- 12 §11
CREATE TABLE alerts (
    alt_id           TEXT PRIMARY KEY,
    type             TEXT NOT NULL,
    dedupe_key       TEXT NOT NULL,
    level            TEXT NOT NULL,             -- urgent、normal
    state            TEXT NOT NULL,             -- open、resolved
    count            INTEGER NOT NULL,
    first_at         INTEGER NOT NULL,
    last_at          INTEGER NOT NULL,
    resolved_at      INTEGER NOT NULL DEFAULT 0,
    acked_at         INTEGER NOT NULL DEFAULT 0,
    last_notified_at INTEGER NOT NULL DEFAULT 0,
    detail_json      TEXT NOT NULL DEFAULT '{}'
);
CREATE UNIQUE INDEX alerts_open ON alerts(dedupe_key) WHERE state = 'open';
