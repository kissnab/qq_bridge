-- 07 记忆与向量：实体版本指针、调用级回滚日志、发布流水、记忆与全文/向量索引、公开授权、想法便签（07 v0.5）

CREATE TABLE entity_heads (
    entity_type   TEXT NOT NULL,
    entity_id     TEXT NOT NULL,
    ver_id        TEXT NOT NULL,
    deleted       INTEGER NOT NULL DEFAULT 0,
    updated_at    BIGINT NOT NULL,
    updated_bat   TEXT NOT NULL,
    PRIMARY KEY (entity_type, entity_id)
);

CREATE TABLE batch_entities (
    bat_id        TEXT NOT NULL,
    entity_type   TEXT NOT NULL,
    entity_id     TEXT NOT NULL,
    base_ver_id   TEXT NOT NULL DEFAULT '',
    staged_ver_id TEXT NOT NULL DEFAULT '',
    op            TEXT NOT NULL,
    PRIMARY KEY (bat_id, entity_type, entity_id)
);
CREATE INDEX batch_entities_bat ON batch_entities(bat_id);

CREATE TABLE batch_entity_ops (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    bat_id             TEXT NOT NULL,
    tc_id              TEXT NOT NULL,
    entity_type        TEXT NOT NULL,
    entity_id          TEXT NOT NULL,
    prev_existed       INTEGER NOT NULL,
    prev_base_ver_id   TEXT NOT NULL DEFAULT '',
    prev_staged_ver_id TEXT NOT NULL DEFAULT '',
    prev_op            TEXT NOT NULL DEFAULT '',
    new_staged_ver_id  TEXT NOT NULL,
    new_op             TEXT NOT NULL,
    created_at         BIGINT NOT NULL
);
CREATE INDEX batch_entity_ops_tc ON batch_entity_ops(bat_id, tc_id, id DESC);

CREATE TABLE entity_publishes (
    pub_seq      INTEGER PRIMARY KEY AUTOINCREMENT,
    bat_id       TEXT NOT NULL,
    published_at BIGINT NOT NULL,
    entity_type  TEXT NOT NULL,
    entity_id    TEXT NOT NULL,
    ver_id       TEXT NOT NULL,
    op           TEXT NOT NULL,
    UNIQUE (bat_id, entity_type, entity_id)
);
CREATE INDEX entity_publishes_lookup ON entity_publishes(entity_type, entity_id, published_at DESC, pub_seq DESC);
CREATE INDEX entity_publishes_window ON entity_publishes(entity_type, published_at, pub_seq);

CREATE TABLE memory_versions (
    ver_id           TEXT PRIMARY KEY,
    mem_id           TEXT NOT NULL,
    bat_id           TEXT NOT NULL,
    tc_id            TEXT NOT NULL DEFAULT '',
    base_ver_id      TEXT NOT NULL DEFAULT '',
    op               TEXT NOT NULL,
    category         TEXT NOT NULL,
    evidence_kind    TEXT NOT NULL,
    provider         TEXT NOT NULL,
    subjects_json    TEXT NOT NULL DEFAULT '[]',
    source_chat      TEXT NOT NULL,
    visibility       TEXT NOT NULL,
    scope_json       TEXT NOT NULL DEFAULT '[]',
    basis_pos        BIGINT NOT NULL DEFAULT 0,
    title            TEXT NOT NULL DEFAULT '',
    content          TEXT NOT NULL,
    tags_json        TEXT NOT NULL DEFAULT '[]',
    confidence       REAL NOT NULL DEFAULT 0.7,
    merged_from_json TEXT NOT NULL DEFAULT '[]',
    revoke_reason    TEXT NOT NULL DEFAULT '',
    created_at       BIGINT NOT NULL
);
CREATE INDEX memory_versions_mem ON memory_versions(mem_id, created_at);
CREATE INDEX memory_versions_bat ON memory_versions(bat_id);
CREATE INDEX memory_versions_tc  ON memory_versions(tc_id) WHERE tc_id <> '';

CREATE TABLE memories (
    mem_id          TEXT PRIMARY KEY,
    ver_id          TEXT NOT NULL,
    category        TEXT NOT NULL,
    evidence_kind   TEXT NOT NULL,
    provider        TEXT NOT NULL,
    subjects_json   TEXT NOT NULL DEFAULT '[]',
    source_chat     TEXT NOT NULL,
    visibility      TEXT NOT NULL,
    scope_json      TEXT NOT NULL DEFAULT '[]',
    basis_pos       BIGINT NOT NULL DEFAULT 0,
    title           TEXT NOT NULL DEFAULT '',
    content         TEXT NOT NULL,
    tags_json       TEXT NOT NULL DEFAULT '[]',
    confidence      REAL NOT NULL DEFAULT 0.7,
    deleted         INTEGER NOT NULL DEFAULT 0,
    created_at      BIGINT NOT NULL,
    updated_at      BIGINT NOT NULL
);
CREATE INDEX memories_active_chat     ON memories(source_chat, basis_pos) WHERE deleted = 0;
CREATE INDEX memories_active_provider ON memories(provider, basis_pos)    WHERE deleted = 0;
CREATE INDEX memories_active_pos      ON memories(basis_pos)             WHERE deleted = 0;

CREATE VIRTUAL TABLE memories_fts USING fts5(
    mem_id UNINDEXED,
    tokens
);

CREATE TABLE source_links (
    owner_type   TEXT NOT NULL,
    owner_id     TEXT NOT NULL,
    source_type  TEXT NOT NULL,
    source_ref   TEXT NOT NULL,
    provider     TEXT NOT NULL DEFAULT '',
    source_chat  TEXT NOT NULL DEFAULT '',
    visibility   TEXT NOT NULL DEFAULT '',
    position     BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (owner_type, owner_id, source_type, source_ref)
);
CREATE INDEX source_links_owner  ON source_links(owner_type, owner_id);
CREATE INDEX source_links_source ON source_links(source_type, source_ref);

CREATE TABLE grant_requests (
    req_id           TEXT PRIMARY KEY,
    confirm_code     TEXT NOT NULL UNIQUE,
    confirm_chat     TEXT NOT NULL,
    provider         TEXT NOT NULL,
    mem_id           TEXT NOT NULL,
    mem_ver_id       TEXT NOT NULL,
    covered_sources  TEXT NOT NULL DEFAULT '[]',
    target_scope     TEXT NOT NULL,
    target_chat      TEXT NOT NULL DEFAULT '',
    confirm_att_id   TEXT NOT NULL,
    confirm_msg_seq  BIGINT NOT NULL DEFAULT 0,
    state            TEXT NOT NULL DEFAULT 'pending',
    expires_at       BIGINT NOT NULL,
    created_at       BIGINT NOT NULL
);
CREATE INDEX grant_requests_pending ON grant_requests(confirm_chat, provider, state, expires_at);

CREATE TABLE grants (
    grant_id           TEXT PRIMARY KEY,
    req_id             TEXT NOT NULL DEFAULT '',
    mem_id             TEXT NOT NULL,
    mem_ver_id         TEXT NOT NULL,
    covered_sources    TEXT NOT NULL DEFAULT '[]',
    provider           TEXT NOT NULL,
    action             TEXT NOT NULL,
    target_scope       TEXT NOT NULL,
    target_chat        TEXT NOT NULL DEFAULT '',
    evidence_seq       BIGINT NOT NULL,
    evidence_chat      TEXT NOT NULL,
    evidence_text_hash TEXT NOT NULL,
    created_at         BIGINT NOT NULL,
    att_id             TEXT NOT NULL DEFAULT ''
);
CREATE INDEX grants_mem_seq ON grants(mem_id, evidence_seq DESC, created_at DESC);
CREATE UNIQUE INDEX grants_req_unique ON grants(req_id) WHERE req_id <> '';

CREATE TABLE memory_vectors (
    target_type   TEXT NOT NULL,
    target_id     TEXT NOT NULL,
    ver_id        TEXT NOT NULL,
    model         TEXT NOT NULL,
    dim           INTEGER NOT NULL,
    vec_blob      BLOB NOT NULL,
    created_at    BIGINT NOT NULL,
    PRIMARY KEY (target_type, target_id, model)
);
CREATE INDEX memory_vectors_model ON memory_vectors(target_type, model);

CREATE TABLE memory_access (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    at           BIGINT NOT NULL,
    att_id       TEXT NOT NULL,
    tc_id        TEXT NOT NULL DEFAULT '',
    chat         TEXT NOT NULL,
    mem_id       TEXT NOT NULL,
    ver_id       TEXT NOT NULL,
    outcome      TEXT NOT NULL,
    reason_code  TEXT NOT NULL,
    score_fts    REAL NOT NULL DEFAULT 0,
    score_vec    REAL NOT NULL DEFAULT 0,
    score_final  REAL NOT NULL DEFAULT 0
);
CREATE INDEX memory_access_att ON memory_access(att_id);
CREATE INDEX memory_access_mem ON memory_access(mem_id, at);

CREATE TABLE self_note_versions (
    ver_id        TEXT PRIMARY KEY,
    note_id       TEXT NOT NULL,
    bat_id        TEXT NOT NULL,
    tc_id         TEXT NOT NULL DEFAULT '',
    base_ver_id   TEXT NOT NULL DEFAULT '',
    op            TEXT NOT NULL,
    source_chat   TEXT NOT NULL,
    basis_pos     BIGINT NOT NULL DEFAULT 0,
    content       TEXT NOT NULL,
    status        TEXT NOT NULL DEFAULT 'open',
    created_at    BIGINT NOT NULL
);

CREATE TABLE self_notes (
    note_id       TEXT PRIMARY KEY,
    ver_id        TEXT NOT NULL,
    source_chat   TEXT NOT NULL,
    basis_pos     BIGINT NOT NULL DEFAULT 0,
    content       TEXT NOT NULL,
    status        TEXT NOT NULL DEFAULT 'open',
    deleted       INTEGER NOT NULL DEFAULT 0,
    created_at    BIGINT NOT NULL,
    updated_at    BIGINT NOT NULL
);
CREATE INDEX self_notes_open ON self_notes(status, updated_at) WHERE deleted = 0;
