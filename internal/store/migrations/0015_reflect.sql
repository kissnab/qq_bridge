-- 仅当 context_items.outcome = 'partial' 时（包括主上下文 item_kind='msg' 与历史补读 item_kind='backfill'），
-- 保存实际交付给模型的截断文本，确保摘要不会读回被裁掉的后半段；included/omitted/stub/held 为空串。
ALTER TABLE context_items ADD COLUMN rendered_excerpt TEXT NOT NULL DEFAULT '';

ALTER TABLE context_items ADD COLUMN delivery_verified INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN summary_attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_requests ADD COLUMN settled_at BIGINT NOT NULL DEFAULT 0;
CREATE INDEX attempts_summary ON attempts(ses_id,state);

CREATE TABLE episode_versions (
    ver_id        TEXT PRIMARY KEY,          -- ver_<ULID>
    ep_id         TEXT NOT NULL,             -- ep_<ULID>
    bat_id        TEXT NOT NULL,
    base_ver_id   TEXT NOT NULL DEFAULT '',
    op            TEXT NOT NULL,             -- 'create' | 'update' | 'delete'
    chat          TEXT NOT NULL,
    ses_id        TEXT NOT NULL,
    from_seq      BIGINT NOT NULL,           -- 仅作范围索引，真实来源逐条记在 source_links（MR-06）
    to_seq        BIGINT NOT NULL,           -- 仅作范围索引
    basis_pos     BIGINT NOT NULL,           -- 实际参与来源中最大的 msg_seq
    from_time     BIGINT NOT NULL,
    to_time       BIGINT NOT NULL,
    msg_count     INTEGER NOT NULL,
    model         TEXT NOT NULL,
    summary       TEXT NOT NULL,             -- 摘要正文（<= 400 字）
    topics_json   TEXT NOT NULL DEFAULT '[]',
    speakers_json TEXT NOT NULL DEFAULT '[]',
    created_at    BIGINT NOT NULL
);
CREATE INDEX episode_versions_ep  ON episode_versions(ep_id, created_at);
CREATE INDEX episode_versions_ses ON episode_versions(ses_id);

CREATE TABLE episodes (
    ep_id         TEXT PRIMARY KEY,
    ver_id        TEXT NOT NULL,
    chat          TEXT NOT NULL,
    ses_id        TEXT NOT NULL UNIQUE,      -- 一个会话最多一份有效摘要（幂等防重）
    from_seq      BIGINT NOT NULL,
    to_seq        BIGINT NOT NULL,
    basis_pos     BIGINT NOT NULL,
    from_time     BIGINT NOT NULL,
    to_time       BIGINT NOT NULL,
    msg_count     INTEGER NOT NULL,
    summary       TEXT NOT NULL,
    topics_json   TEXT NOT NULL DEFAULT '[]',
    speakers_json TEXT NOT NULL DEFAULT '[]',
    reflected_day TEXT NOT NULL DEFAULT '',  -- MR-07：已被哪一天的复盘消费，空串表示待纳入
    deleted       INTEGER NOT NULL DEFAULT 0,
    created_at    BIGINT NOT NULL,
    updated_at    BIGINT NOT NULL
);
CREATE INDEX episodes_chat_time   ON episodes(chat, to_time DESC) WHERE deleted = 0;
CREATE INDEX episodes_unreflected ON episodes(to_time) WHERE deleted = 0 AND reflected_day = '';

CREATE TABLE mind_doc_versions (
    ver_id        TEXT PRIMARY KEY,
    doc_id        TEXT NOT NULL,
    doc_kind      TEXT NOT NULL,             -- 'self' | 'diary' | 'overview'
    bat_id        TEXT NOT NULL,
    tc_id         TEXT NOT NULL DEFAULT '',
    base_ver_id   TEXT NOT NULL DEFAULT '',
    op            TEXT NOT NULL,             -- 'replace' | 'append' | 'rollback'
    content       TEXT NOT NULL,
    delta_text    TEXT NOT NULL DEFAULT '',
    change_note   TEXT NOT NULL DEFAULT '',
    risk_flags    TEXT NOT NULL DEFAULT '[]',
    created_at    BIGINT NOT NULL
);
CREATE INDEX mind_doc_versions_doc ON mind_doc_versions(doc_id, created_at DESC);

CREATE TABLE mind_docs (
    doc_id        TEXT PRIMARY KEY,
    doc_kind      TEXT NOT NULL,
    ver_id        TEXT NOT NULL,
    content       TEXT NOT NULL,
    updated_bat   TEXT NOT NULL,
    updated_at    BIGINT NOT NULL
);

CREATE TABLE mind_export_state (
    id               INTEGER PRIMARY KEY CHECK (id = 1),
    current_rev      INTEGER NOT NULL DEFAULT 0,
    exported_rev     INTEGER NOT NULL DEFAULT 0,
    last_exported_at BIGINT NOT NULL DEFAULT 0,
    last_error       TEXT NOT NULL DEFAULT ''
);
INSERT OR IGNORE INTO mind_export_state(id) VALUES (1);

-- 业务日按本地固定截止时间划分，窗口左闭右开，使用 UTC 毫秒。
-- cutoff_seq 取 received_at < cutoff_at 的最大消息序号。冻结后重试复用原快照。
-- state 取 pending、running、succeeded、failed 或 skipped。
CREATE TABLE reflection_runs (
    business_day TEXT NOT NULL DEFAULT '',
    trigger_kind TEXT NOT NULL DEFAULT 'daily',
    run_id TEXT PRIMARY KEY,
    prev_cutoff_at      BIGINT NOT NULL,
    cutoff_at           BIGINT NOT NULL,
    cutoff_seq          BIGINT NOT NULL,
    snapshot_frozen     INTEGER NOT NULL DEFAULT 0,
    input_snapshot_json TEXT NOT NULL DEFAULT '{}',
    memories_consumed   INTEGER NOT NULL DEFAULT 0,
    wak_id              TEXT NOT NULL DEFAULT '',
    bat_id              TEXT NOT NULL DEFAULT '',
    state               TEXT NOT NULL,
    scale               TEXT NOT NULL DEFAULT 'full',
    retries             INTEGER NOT NULL DEFAULT 0,
    error_text          TEXT NOT NULL DEFAULT '',
    started_at          BIGINT NOT NULL DEFAULT 0,
    finished_at         BIGINT NOT NULL DEFAULT 0
);

-- 每日运行状态（概要设计 §3.14：只有统计数字，不含任何聊天内容）
CREATE TABLE daily_stats (
    day                TEXT PRIMARY KEY,
    msgs_received      INTEGER NOT NULL DEFAULT 0,
    msgs_sent          INTEGER NOT NULL DEFAULT 0,
    wakes_succeeded    INTEGER NOT NULL DEFAULT 0,
    wakes_abandoned    INTEGER NOT NULL DEFAULT 0,
    images_viewed      INTEGER NOT NULL DEFAULT 0,
    memories_created   INTEGER NOT NULL DEFAULT 0,
    memories_updated   INTEGER NOT NULL DEFAULT 0,
    memories_deleted   INTEGER NOT NULL DEFAULT 0,
    episodes_created   INTEGER NOT NULL DEFAULT 0,
    self_doc_updated   INTEGER NOT NULL DEFAULT 0,
    input_tokens       BIGINT NOT NULL DEFAULT 0,
    output_tokens      BIGINT NOT NULL DEFAULT 0,
    alerts_opened      INTEGER NOT NULL DEFAULT 0,
    generated_at       BIGINT NOT NULL
);
