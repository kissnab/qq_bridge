-- 05 §8.1：工具调用记录。不存返回正文（可以从 stream.jsonl 还原），永久保留
CREATE TABLE tool_calls (
    tc_id            TEXT PRIMARY KEY,
    att_id           TEXT NOT NULL,
    run_no           INTEGER NOT NULL DEFAULT 0,
    wak_id           TEXT NOT NULL,
    chat_key         TEXT NOT NULL,
    tool             TEXT NOT NULL,
    args_json        TEXT NOT NULL DEFAULT '{}',
    status           TEXT NOT NULL,           -- ok、error、denied、truncated、budget_closing、timeout
    reason_code      TEXT NOT NULL DEFAULT '',
    result_meta_json TEXT NOT NULL DEFAULT '{}',
    version_ids      TEXT NOT NULL DEFAULT '[]',
    writer_state     TEXT NOT NULL DEFAULT '',
    reserved_bound   BIGINT NOT NULL DEFAULT 0,
    started_at       BIGINT NOT NULL,
    ended_at         BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX tool_calls_att ON tool_calls(att_id);

-- 04 §9.7：history_search 返回过的消息，记下是哪次调用
ALTER TABLE attempt_refs ADD COLUMN tc_id TEXT NOT NULL DEFAULT '';
