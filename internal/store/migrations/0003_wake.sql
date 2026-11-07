-- P1：唤醒编排（03 §10）、大脑（05 §8）、上下文组装（04 §9）、变更批次（00 §5，P1 只有待发消息进入批次）

CREATE TABLE wakes (
    wak_id           TEXT PRIMARY KEY,
    kind             TEXT NOT NULL,
    chat             TEXT NOT NULL,
    priority         INTEGER NOT NULL,
    state            TEXT NOT NULL,      -- queued、deferred、running、publish_pending、succeeded、cancelled、merged、abandoned
    triggers_json    TEXT NOT NULL,
    created_at       BIGINT NOT NULL,
    not_before       BIGINT NOT NULL,
    first_trigger_at BIGINT NOT NULL,
    range_from_seq   BIGINT,
    range_to_seq     BIGINT,             -- 这次运行的范围末尾；没有运行时为空（03 §5）
    started_at       BIGINT NOT NULL DEFAULT 0,
    ended_at         BIGINT NOT NULL DEFAULT 0,
    attempts_counted INTEGER NOT NULL DEFAULT 0,
    defer_reason     TEXT NOT NULL DEFAULT '',
    end_reason       TEXT NOT NULL DEFAULT '',
    merged_into      TEXT NOT NULL DEFAULT '',
    probe            BOOLEAN NOT NULL DEFAULT FALSE,
    origin_person    TEXT NOT NULL DEFAULT '',
    origin_reason    TEXT NOT NULL DEFAULT ''
);
-- 同一个会话最多一条待执行、一条运行中的唤醒（03 §3.2、§10.1）
CREATE UNIQUE INDEX wakes_one_pending ON wakes(chat) WHERE state IN ('queued', 'deferred');
CREATE UNIQUE INDEX wakes_one_running ON wakes(chat) WHERE state IN ('running', 'publish_pending');
CREATE INDEX wakes_state ON wakes(state, not_before);
CREATE INDEX wakes_origin ON wakes(origin_person, created_at);

CREATE TABLE attempts (
    att_id           TEXT PRIMARY KEY,
    wak_id           TEXT NOT NULL,
    seq              INTEGER NOT NULL,
    range_from_seq   BIGINT NOT NULL,
    range_to_seq     BIGINT NOT NULL,
    ses_id           TEXT NOT NULL DEFAULT '',
    session_decision TEXT NOT NULL DEFAULT '',
    model            TEXT NOT NULL DEFAULT '',
    bat_id           TEXT NOT NULL DEFAULT '',
    ctx_manifest_id  TEXT NOT NULL DEFAULT '',
    state            TEXT NOT NULL,      -- preparing、running、succeeded、failed、cancelled
    delivery         TEXT NOT NULL,      -- none、intended、spawned：只前进、不回退（03 §5 第 6 步）
    error_class      TEXT NOT NULL DEFAULT '',
    counted          BOOLEAN NOT NULL DEFAULT FALSE,
    started_at       BIGINT NOT NULL,
    ended_at         BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX attempts_wak ON attempts(wak_id, seq);

CREATE TABLE sessions (
    ses_id                     TEXT PRIMARY KEY,
    chat                       TEXT NOT NULL,
    claude_session_id          TEXT NOT NULL DEFAULT '',
    model                      TEXT NOT NULL,
    system_hash                TEXT NOT NULL,
    system_parts_json          TEXT NOT NULL,
    state                      TEXT NOT NULL,   -- active、closed、lost
    opened_at                  BIGINT NOT NULL,
    last_used_at               BIGINT NOT NULL DEFAULT 0,
    closed_at                  BIGINT NOT NULL DEFAULT 0,
    close_reason               TEXT NOT NULL DEFAULT '',
    context_tokens             BIGINT NOT NULL DEFAULT 0,
    model_usage_json           TEXT NOT NULL DEFAULT '{}',
    first_private_injection_at BIGINT NOT NULL DEFAULT 0,
    last_wake                  TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX sessions_one_active ON sessions(chat) WHERE state = 'active';

CREATE TABLE chat_state (
    chat          TEXT PRIMARY KEY,
    processed_seq BIGINT NOT NULL DEFAULT 0,
    muted_until   BIGINT NOT NULL DEFAULT 0,
    last_wake_at  BIGINT NOT NULL DEFAULT 0,
    last_reply_at BIGINT NOT NULL DEFAULT 0
);

-- 全局暂停（03 §4.2、12 的 /pause）
CREATE TABLE pauses (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    until_at   BIGINT NOT NULL,          -- 0：没有暂停；很大的值：一直暂停到 /resume
    by_who     TEXT NOT NULL DEFAULT '',
    at         BIGINT NOT NULL
);

-- 05 §8.3：只有一行
CREATE TABLE brain_state (
    id        INTEGER PRIMARY KEY CHECK (id = 1),
    state     TEXT NOT NULL,             -- healthy、limited、proxy_down、gateway_down、auth_failed、config_error
    ver       BIGINT NOT NULL,           -- 比较后更新用（05 §6.3）
    since     BIGINT NOT NULL,
    reason    TEXT NOT NULL DEFAULT '',
    retry_at  BIGINT NOT NULL DEFAULT 0, -- limited 时的探测时间（03 §4.3）
    probe_att TEXT NOT NULL DEFAULT '',
    check_att TEXT NOT NULL DEFAULT ''
);

-- 05 §8.2
CREATE TABLE attempt_runs (
    att_id                TEXT NOT NULL,
    run_no                INTEGER NOT NULL,
    kind                  TEXT NOT NULL,
    claude_session_id     TEXT NOT NULL DEFAULT '',
    resumed               BOOLEAN NOT NULL DEFAULT FALSE,
    started_at            BIGINT NOT NULL,
    ended_at              BIGINT NOT NULL DEFAULT 0,
    exit_status           TEXT NOT NULL DEFAULT '',
    local_stop            TEXT NOT NULL DEFAULT '',
    init_ok               BOOLEAN,
    result_json           TEXT NOT NULL DEFAULT '{}',
    usage_json            TEXT NOT NULL DEFAULT '{}',
    model_usage_base_json TEXT NOT NULL DEFAULT '{}',
    model_usage_end_json  TEXT NOT NULL DEFAULT '{}',
    error_class           TEXT NOT NULL DEFAULT '',
    invalid_rule          TEXT NOT NULL DEFAULT '',
    log_path              TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (att_id, run_no)
);

-- 00 §5.2。P1 没有可版本化实体，批次中只有待发消息；冲突检查在 P2 加入
CREATE TABLE change_batches (
    bat_id       TEXT PRIMARY KEY,
    att_id       TEXT NOT NULL,
    state        TEXT NOT NULL,          -- open、committed、published、discarded、publish_failed
    created_at   BIGINT NOT NULL,
    committed_at BIGINT NOT NULL DEFAULT 0,
    published_at BIGINT NOT NULL DEFAULT 0
);

-- 06 §9.2
CREATE TABLE outbox_deps (
    att_id     TEXT NOT NULL,
    dep_out_id TEXT NOT NULL,
    PRIMARY KEY (att_id, dep_out_id)
);
CREATE INDEX outbox_att ON outbox(att_id);

-- 04 §9
CREATE TABLE context_manifests (
    manifest_id  TEXT PRIMARY KEY,
    att_id       TEXT NOT NULL,
    ses_id       TEXT NOT NULL,
    chat         TEXT NOT NULL,
    mode         TEXT NOT NULL,          -- new、resume
    delivery     TEXT NOT NULL,          -- built、submitted、succeeded、failed、unsent（04 §8）
    est_tokens   BIGINT NOT NULL,
    system_hash  TEXT NOT NULL,
    created_at   BIGINT NOT NULL,
    submitted_at BIGINT NOT NULL DEFAULT 0,
    settled_at   BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE context_items (
    manifest_id TEXT NOT NULL,
    idx         INTEGER NOT NULL,
    section     TEXT NOT NULL,
    item_kind   TEXT NOT NULL,           -- msg、person、pending、notice、dep、quoted、context
    item_key    TEXT NOT NULL,
    item_ref    TEXT NOT NULL,
    outcome     TEXT NOT NULL,           -- included、partial、stub、omitted、held
    reason_code TEXT NOT NULL DEFAULT '',
    tokens      INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (manifest_id, idx)
);

CREATE TABLE session_injections (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    ses_id   TEXT NOT NULL,
    kind     TEXT NOT NULL,
    item_key TEXT NOT NULL,
    item_ref TEXT NOT NULL,
    outcome  TEXT NOT NULL,
    att_id   TEXT NOT NULL,
    at       BIGINT NOT NULL
);
CREATE INDEX session_injections_key ON session_injections(ses_id, kind, item_key, at);

CREATE TABLE notice_acks (
    ses_id     TEXT NOT NULL,
    out_id     TEXT NOT NULL,
    result_ver INTEGER NOT NULL,
    att_id     TEXT NOT NULL,
    at         BIGINT NOT NULL,
    PRIMARY KEY (ses_id, out_id)
);

CREATE TABLE held_messages (
    chat         TEXT NOT NULL,
    msg_seq      BIGINT NOT NULL,
    held_at      BIGINT NOT NULL,
    first_att_id TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (chat, msg_seq)
);

CREATE TABLE attempt_refs (
    att_id  TEXT NOT NULL,
    msg_seq BIGINT NOT NULL,
    PRIMARY KEY (att_id, msg_seq)
);
