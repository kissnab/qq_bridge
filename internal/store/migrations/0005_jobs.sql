-- 09 §7.1：定时任务
CREATE TABLE jobs (
    job_id        TEXT PRIMARY KEY,
    kind          TEXT NOT NULL,
    dedupe_key    TEXT NOT NULL DEFAULT '',
    chat          TEXT NOT NULL DEFAULT '',
    payload_json  TEXT NOT NULL DEFAULT '{}',
    state         TEXT NOT NULL,           -- pending、running、done、failed、cancelled、expired
    due_at        BIGINT NOT NULL,
    expires_at    BIGINT NOT NULL DEFAULT 0,
    lease_until   BIGINT NOT NULL DEFAULT 0,
    attempts      INTEGER NOT NULL DEFAULT 0,
    last_error    TEXT NOT NULL DEFAULT '',
    followup_spec TEXT NOT NULL DEFAULT '', -- 执行中收到的更新，结束时在同一个事务中落地（09 §3.2）
    created_by    TEXT NOT NULL DEFAULT '',
    created_at    BIGINT NOT NULL,
    started_at    BIGINT NOT NULL DEFAULT 0,
    ended_at      BIGINT NOT NULL DEFAULT 0
);
-- 同一个 dedupe_key 同时最多一个未结束的任务（09 §3.2）
CREATE UNIQUE INDEX jobs_dedupe ON jobs(dedupe_key) WHERE state IN ('pending', 'running') AND dedupe_key <> '';
CREATE INDEX jobs_due ON jobs(state, due_at);

-- 探测被拒绝后的加倍退避（00 §6.2：30 分钟起，最长 4 小时）
ALTER TABLE brain_state ADD COLUMN probe_backoff_ms BIGINT NOT NULL DEFAULT 0;
