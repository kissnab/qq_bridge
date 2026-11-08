-- 06 §4、§9.1：长内容的标题、实际使用的方式和文转图生成的图片
ALTER TABLE outbox ADD COLUMN long_title TEXT NOT NULL DEFAULT '';
ALTER TABLE outbox ADD COLUMN long_mode TEXT NOT NULL DEFAULT '';   -- image、forward
ALTER TABLE outbox ADD COLUMN media_ids TEXT NOT NULL DEFAULT '';   -- 图片的 sha256，逗号分隔
