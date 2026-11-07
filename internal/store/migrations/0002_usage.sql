-- 用量账本（00 §6.2–§6.6）。“已用”和“未结算预留”按需从这几张表计算，不另存计数器。

CREATE TABLE usage_requests (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    att_id      TEXT NOT NULL,
    run_no      INTEGER NOT NULL,
    msg_id      TEXT NOT NULL,          -- 同一次请求按 message.id 去重（00 §6.5）
    model       TEXT NOT NULL,
    scope       TEXT NOT NULL,
    window_key  TEXT NOT NULL,          -- 本地日期；跨天的尝试仍在原窗口（00 §6.6）
    input       BIGINT NOT NULL,
    cache_write BIGINT NOT NULL,
    cache_read  BIGINT NOT NULL,
    output      BIGINT NOT NULL,
    weighted    BIGINT NOT NULL,
    provisional INTEGER NOT NULL,       -- 1：输出按上限计入，等这一段结束时校正
    at          BIGINT NOT NULL,
    UNIQUE (att_id, msg_id)
);
CREATE INDEX usage_requests_window ON usage_requests(window_key, scope);

CREATE TABLE reservations (
    rsv_id     TEXT PRIMARY KEY,
    att_id     TEXT NOT NULL UNIQUE,
    scope      TEXT NOT NULL,
    window_key TEXT NOT NULL,
    total      BIGINT NOT NULL,          -- 预留总额 = 请求上界之和 + 收尾余量 + 超限余量（00 §6.4）
    closing    BIGINT NOT NULL,          -- 当前的收尾余量
    last_input BIGINT NOT NULL,          -- 最近一次请求的输入侧合计，用于下一次请求的上界
    state      TEXT NOT NULL,            -- open、settled
    created_at BIGINT NOT NULL
);
CREATE INDEX reservations_open ON reservations(state, window_key);

CREATE TABLE settlements (
    att_id     TEXT PRIMARY KEY,         -- 每次尝试只结算一次（00 §6.6）
    scope      TEXT NOT NULL,
    window_key TEXT NOT NULL,
    weighted   BIGINT NOT NULL,
    unknown    INTEGER NOT NULL,         -- 有用量缺失的运行段
    at         BIGINT NOT NULL
);

CREATE TABLE pro_windows (
    name        TEXT PRIMARY KEY,        -- five_hour、seven_day 等，未知的名字也照样保存（00 §6.2）
    utilization DOUBLE PRECISION,        -- 没有使用率时为空，不当作 0
    status      TEXT NOT NULL,
    observed_at BIGINT NOT NULL,
    resets_at   BIGINT NOT NULL,         -- 0：没有 resetsAt
    att_id      TEXT NOT NULL
);
