-- 04 §4.7、§9.9：积压概要。缓存按聊天和指纹；只有有效的成功输出才写入
CREATE TABLE chat_digests (
    dig_id        TEXT PRIMARY KEY,          -- 也是生成它的那次运行的编号
    chat          TEXT NOT NULL,
    fingerprint   TEXT NOT NULL,
    input_hash    TEXT NOT NULL,
    sources_json  TEXT NOT NULL,             -- [[msg_seq, content_ver], …]，有序
    omitted_total INTEGER NOT NULL,
    covered       INTEGER NOT NULL,
    from_time     BIGINT NOT NULL,
    to_time       BIGINT NOT NULL,
    rule_ver      TEXT NOT NULL,
    model         TEXT NOT NULL,
    text          TEXT NOT NULL,
    for_att_id    TEXT NOT NULL DEFAULT '',
    created_at    BIGINT NOT NULL
);
CREATE UNIQUE INDEX chat_digests_fp ON chat_digests(chat, fingerprint);

-- 05 §6.5：这条预留之下每次请求的输出上限；0 表示用账本的配置
ALTER TABLE reservations ADD COLUMN out_cap BIGINT NOT NULL DEFAULT 0;

-- 11 §13：回放中这个回答用的概要（正文哈希）；空表示没有概要
ALTER TABLE replay_items ADD COLUMN digest_hash TEXT NOT NULL DEFAULT '';
