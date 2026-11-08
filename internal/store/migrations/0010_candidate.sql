-- 06 §5.6 第 6 条、§9.1：确认等待结束时找到的候选回声（正文相同只是线索，不改为 sent）
ALTER TABLE outbox ADD COLUMN candidate_msg_seq BIGINT NOT NULL DEFAULT 0;
