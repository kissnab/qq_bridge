ALTER TABLE chats ADD COLUMN chat_epoch INTEGER NOT NULL DEFAULT 1;
ALTER TABLE sessions ADD COLUMN exposure_complete INTEGER NOT NULL DEFAULT 0;

CREATE TABLE session_exposures (
    id INTEGER NOT NULL PRIMARY KEY,
    ses_id TEXT NOT NULL,
    att_id TEXT NOT NULL,
    source_type TEXT NOT NULL,
    source_ref TEXT NOT NULL,
    source_ver TEXT NOT NULL,
    source_chat TEXT NOT NULL,
    visibility TEXT NOT NULL,
    provider TEXT NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX idx_session_exposures_ses_id_source_type_source_ref_source_ver ON session_exposures(ses_id, source_type, source_ref, source_ver);

CREATE TABLE attention_versions (
    ver_id TEXT NOT NULL PRIMARY KEY,
    chat TEXT NOT NULL,
    bat_id TEXT NOT NULL,
    tc_id TEXT NOT NULL,
    base_ver_id TEXT NOT NULL,
    chat_epoch INTEGER NOT NULL,
    interval_min INTEGER NOT NULL,
    note TEXT NOT NULL,
    requested_at INTEGER NOT NULL,
    set_wak TEXT NOT NULL,
    created_at INTEGER NOT NULL
);

CREATE TABLE attention_state (
    chat TEXT NOT NULL PRIMARY KEY,
    ver_id TEXT NOT NULL,
    chat_epoch INTEGER NOT NULL,
    interval_min INTEGER NOT NULL,
    note TEXT NOT NULL,
    requested_at INTEGER NOT NULL,
    set_wak TEXT NOT NULL,
    updated_bat TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE TABLE attention_runtime (
    chat TEXT NOT NULL PRIMARY KEY,
    chat_epoch INTEGER NOT NULL,
    setting_ver TEXT NOT NULL,
    next_due_at INTEGER NOT NULL,
    last_poll_at INTEGER NOT NULL,
    last_read_at INTEGER NOT NULL,
    last_check_at INTEGER NOT NULL,
    last_read_seq INTEGER NOT NULL,
    empty_streak INTEGER NOT NULL,
    failure_streak INTEGER NOT NULL,
    floor_day TEXT NOT NULL,
    cooldown_until INTEGER NOT NULL,
    pending_wak TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX idx_attention_runtime_next_due_at ON attention_runtime(next_due_at);
CREATE INDEX idx_attention_runtime_floor_day ON attention_runtime(floor_day);

CREATE TABLE plan_versions (
    ver_id TEXT NOT NULL PRIMARY KEY,
    plan_id TEXT NOT NULL,
    bat_id TEXT NOT NULL,
    tc_id TEXT NOT NULL,
    base_ver_id TEXT NOT NULL,
    op TEXT NOT NULL,
    target_chat TEXT NOT NULL,
    target_epoch INTEGER NOT NULL,
    origin_kind TEXT NOT NULL,
    origin_chat TEXT NOT NULL,
    origin_wak TEXT NOT NULL,
    due_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    note TEXT NOT NULL,
    exposure_complete INTEGER NOT NULL,
    state TEXT NOT NULL,
    finish_reason TEXT NOT NULL,
    created_at INTEGER NOT NULL
);

CREATE TABLE plans (
    plan_id TEXT NOT NULL PRIMARY KEY,
    ver_id TEXT NOT NULL,
    target_chat TEXT NOT NULL,
    target_epoch INTEGER NOT NULL,
    origin_kind TEXT NOT NULL,
    origin_chat TEXT NOT NULL,
    origin_wak TEXT NOT NULL,
    due_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    note TEXT NOT NULL,
    exposure_complete INTEGER NOT NULL,
    state TEXT NOT NULL,
    job_key TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    finished_at INTEGER NOT NULL,
    finish_reason TEXT NOT NULL
);
CREATE INDEX idx_plans_state_due_at ON plans(state, due_at);
CREATE INDEX idx_plans_target_chat_state_due_at ON plans(target_chat, state, due_at);

CREATE TABLE plan_contact_items (
    plan_id TEXT NOT NULL,
    ver_id TEXT NOT NULL,
    source_type TEXT NOT NULL,
    source_ref TEXT NOT NULL,
    source_ver TEXT NOT NULL,
    source_chat TEXT NOT NULL,
    visibility TEXT NOT NULL,
    provider TEXT NOT NULL,
    PRIMARY KEY (plan_id, ver_id, source_type, source_ref, source_ver)
);

CREATE TABLE plan_dispatches (
    plan_id TEXT NOT NULL,
    ver_id TEXT NOT NULL,
    wak_id TEXT NOT NULL,
    att_id TEXT NOT NULL,
    state TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (plan_id, ver_id)
);
CREATE INDEX idx_plan_dispatches_wak_id ON plan_dispatches(wak_id);

CREATE TABLE plan_notifications (
    plan_id TEXT NOT NULL,
    ver_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    notified_at INTEGER NOT NULL,
    free_time_wak TEXT NOT NULL,
    PRIMARY KEY (plan_id, ver_id, kind)
);

CREATE TABLE autonomy_events (
    event_key TEXT NOT NULL PRIMARY KEY,
    business_day TEXT NOT NULL,
    event_kind TEXT NOT NULL,
    chat TEXT NOT NULL,
    ref_id TEXT NOT NULL,
    state TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX idx_autonomy_events_business_day_event_kind_chat ON autonomy_events(business_day, event_kind, chat);

CREATE TABLE approval_events (
    fingerprint TEXT NOT NULL PRIMARY KEY,
    kind TEXT NOT NULL,
    target_id INTEGER NOT NULL,
    requester_id INTEGER NOT NULL,
    flag TEXT NOT NULL,
    comment TEXT NOT NULL,
    event_time INTEGER NOT NULL,
    received_at INTEGER NOT NULL
);

CREATE TABLE approvals (
    apv_id TEXT NOT NULL PRIMARY KEY,
    revision INTEGER NOT NULL,
    kind TEXT NOT NULL,
    target_id INTEGER NOT NULL,
    requester_id INTEGER NOT NULL,
    flag TEXT NOT NULL,
    comment TEXT NOT NULL,
    state TEXT NOT NULL,
    action TEXT NOT NULL,
    action_id TEXT NOT NULL,
    decided_by INTEGER NOT NULL,
    action_started_at INTEGER NOT NULL,
    verify_attempts INTEGER NOT NULL,
    next_verify_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX idx_approvals_kind_target_id_requester_id ON approvals(kind, target_id, requester_id) WHERE state IN ('pending','processing','verifying','unknown');
CREATE INDEX idx_approvals_state_expires ON approvals(state, expires_at);
CREATE INDEX idx_approvals_state_verify ON approvals(state, next_verify_at);

CREATE TABLE approval_actions (
    action_id TEXT NOT NULL PRIMARY KEY,
    apv_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    action TEXT NOT NULL,
    decided_by INTEGER NOT NULL,
    state TEXT NOT NULL,
    error_text TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    finished_at INTEGER NOT NULL
);
