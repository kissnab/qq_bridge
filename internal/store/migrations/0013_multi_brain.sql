-- 1. 热切换运行时状态（以数据库事务为唯一发布点）
CREATE TABLE brain_runtime (
    id             INTEGER PRIMARY KEY CHECK (id = 1),
    provider       TEXT NOT NULL,              -- "claude" | "antigravity"
    gen            BIGINT NOT NULL DEFAULT 1,
    model_chat     TEXT NOT NULL,
    model_chat_low TEXT NOT NULL,
    model_digest   TEXT NOT NULL,
    model_check    TEXT NOT NULL,
    updated_by     TEXT NOT NULL DEFAULT '',
    updated_at     BIGINT NOT NULL DEFAULT 0
);

-- 2. 各驱动私有故障与租约状态（与共享 brain_state 分离）
CREATE TABLE brain_provider_states (
    provider         TEXT PRIMARY KEY,
    state            TEXT NOT NULL,            -- healthy、limited、proxy_down、auth_failed、config_error
    ver              BIGINT NOT NULL DEFAULT 0,
    since            BIGINT NOT NULL DEFAULT 0,
    reason           TEXT NOT NULL DEFAULT '',
    retry_at         BIGINT NOT NULL DEFAULT 0,
    probe_att        TEXT NOT NULL DEFAULT '',
    check_att        TEXT NOT NULL DEFAULT '',
    probe_backoff_ms BIGINT NOT NULL DEFAULT 0
);

-- 2a. 旧库升级接管：把原有 brain_state(id=1) 中的 Claude 私有故障迁入 brain_provider_states('claude')
INSERT INTO brain_provider_states (provider, state, ver, since, reason, retry_at, probe_att, check_att, probe_backoff_ms)
SELECT 'claude',
       CASE
           WHEN state IN ('limited', 'proxy_down', 'auth_failed') THEN state
           WHEN state = 'config_error' AND reason NOT IN ('CTX_NO_IDENTITY', 'CTX_OVER_BUDGET') THEN state
           ELSE 'healthy'
       END,
       ver, since,
       CASE
           WHEN state IN ('limited', 'proxy_down', 'auth_failed')
             OR (state = 'config_error' AND reason NOT IN ('CTX_NO_IDENTITY', 'CTX_OVER_BUDGET')) THEN reason
           ELSE ''
       END,
       retry_at, probe_att, check_att, probe_backoff_ms
FROM brain_state WHERE id = 1;

UPDATE brain_state
SET state = CASE
                WHEN state = 'gateway_down' THEN 'gateway_down'
                WHEN state = 'config_error' AND reason IN ('CTX_NO_IDENTITY', 'CTX_OVER_BUDGET') THEN 'config_error'
                ELSE 'healthy'
            END,
    reason = CASE
                 WHEN state = 'gateway_down' OR (state = 'config_error' AND reason IN ('CTX_NO_IDENTITY', 'CTX_OVER_BUDGET')) THEN reason
                 ELSE ''
             END,
    retry_at = 0, probe_att = '', check_att = '', probe_backoff_ms = 0
WHERE id = 1;

-- 3. 会话、尝试与运行段补充驱动归属、交付与用量完整性
ALTER TABLE sessions     ADD COLUMN provider    TEXT NOT NULL DEFAULT 'claude';
ALTER TABLE attempts     ADD COLUMN provider    TEXT NOT NULL DEFAULT 'claude';
ALTER TABLE attempt_runs ADD COLUMN provider    TEXT NOT NULL DEFAULT 'claude';
ALTER TABLE attempt_runs ADD COLUMN delivered   BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE attempt_runs ADD COLUMN usage_known BOOLEAN NOT NULL DEFAULT FALSE;

-- 3a. 正式账本内的运行段交付与用量完成记录（聊天、概要、/check、回放统一使用）
CREATE TABLE reservation_runs (
    att_id      TEXT NOT NULL,
    run_no      INTEGER NOT NULL,
    delivered   BOOLEAN NOT NULL DEFAULT TRUE,
    usage_known BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at  BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (att_id, run_no)
);

-- 3b. 旧运行段回填：仅当段明确未启动进程时记 delivered=0；旧版本未保存 result.usage 是否存在，
--     因此对仍待恢复的开放预留，已交付段一律保守设为 usage_known=0。
UPDATE attempt_runs
SET delivered = CASE
        WHEN init_ok IS NOT NULL THEN TRUE
        WHEN result_json != '{}' AND result_json != '' THEN TRUE
        WHEN error_class IN ('proxy_unavailable', 'delivery_record_failed', 'spawn_failed', 'config_error')
          OR local_stop LIKE 'proxy_unavailable%'
          OR local_stop LIKE 'before_deliver:%'
          OR local_stop LIKE 'spawn:%' THEN FALSE
        WHEN exit_status != '' OR local_stop != '' THEN TRUE
        ELSE FALSE
    END,
    usage_known = FALSE;

-- 3c. 为尚未结算的旧开放预留按逐段证据生成 reservation_runs
INSERT OR IGNORE INTO reservation_runs (att_id, run_no, delivered, usage_known, updated_at)
SELECT ar.att_id, ar.run_no, TRUE, FALSE, ar.started_at
FROM attempt_runs ar
JOIN reservations r ON r.att_id = ar.att_id
WHERE r.state = 'open' AND ar.delivered = 1;

INSERT OR IGNORE INTO reservation_runs (att_id, run_no, delivered, usage_known, updated_at)
SELECT ur.att_id, ur.run_no, TRUE, FALSE, MIN(ur.at)
FROM usage_requests ur
JOIN reservations r ON r.att_id = ur.att_id
WHERE r.state = 'open'
GROUP BY ur.att_id, ur.run_no;

INSERT OR IGNORE INTO reservation_runs (att_id, run_no, delivered, usage_known, updated_at)
SELECT a.att_id, 0, TRUE, FALSE, a.started_at
FROM attempts a
JOIN reservations r ON r.att_id = a.att_id
WHERE r.state = 'open'
  AND a.delivery != 'none'
  AND NOT EXISTS (SELECT 1 FROM attempt_runs ar WHERE ar.att_id = a.att_id);

INSERT OR IGNORE INTO reservation_runs (att_id, run_no, delivered, usage_known, updated_at)
SELECT r.att_id, 0, TRUE, FALSE, r.created_at
FROM reservations r
WHERE r.state = 'open'
  AND NOT EXISTS (SELECT 1 FROM attempt_runs ar WHERE ar.att_id = r.att_id)
  AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.att_id = r.att_id)
  AND NOT EXISTS (SELECT 1 FROM usage_requests ur WHERE ur.att_id = r.att_id);

-- 4. pro_windows 重建为按 (provider, name) 区分
CREATE TABLE pro_windows_new (
    provider    TEXT NOT NULL DEFAULT 'claude',
    name        TEXT NOT NULL,
    utilization DOUBLE PRECISION,
    status      TEXT NOT NULL,
    observed_at BIGINT NOT NULL,
    resets_at   BIGINT NOT NULL,
    att_id      TEXT NOT NULL,
    PRIMARY KEY (provider, name)
);
INSERT INTO pro_windows_new (provider, name, utilization, status, observed_at, resets_at, att_id)
SELECT 'claude', name, utilization, status, observed_at, resets_at, att_id FROM pro_windows;
DROP TABLE pro_windows;
ALTER TABLE pro_windows_new RENAME TO pro_windows;
