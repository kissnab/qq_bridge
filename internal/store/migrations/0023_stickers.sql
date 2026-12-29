CREATE TABLE stickers (
    stk_id         TEXT PRIMARY KEY,
    sha256         TEXT NOT NULL UNIQUE,
    mime           TEXT NOT NULL,
    ext            TEXT NOT NULL,
    size           BIGINT NOT NULL,
    width          INT NOT NULL DEFAULT 0,
    height         INT NOT NULL DEFAULT 0,
    meaning        TEXT NOT NULL,
    tags           TEXT NOT NULL DEFAULT '',
    ocr_text       TEXT NOT NULL DEFAULT '',
    source         TEXT NOT NULL DEFAULT 'agent',
    source_chat    TEXT NOT NULL DEFAULT '',
    source_msg_seq BIGINT NOT NULL DEFAULT 0,
    use_count      INT NOT NULL DEFAULT 0,
    last_used_at   BIGINT NOT NULL DEFAULT 0,
    created_at     BIGINT NOT NULL,
    updated_at     BIGINT NOT NULL
);
CREATE INDEX stickers_updated ON stickers(updated_at);
CREATE INDEX stickers_last_used ON stickers(last_used_at);
