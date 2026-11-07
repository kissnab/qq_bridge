-- 02 §8.1：接话跟进的窗口，即时写入（不进入批次）。链长、每日次数从 wakes 计算，不另存
CREATE TABLE followup_state (
    chat             TEXT PRIMARY KEY,
    window_until     BIGINT NOT NULL DEFAULT 0,
    chain_started_at BIGINT NOT NULL DEFAULT 0,
    closed_reason    TEXT NOT NULL DEFAULT ''
);
