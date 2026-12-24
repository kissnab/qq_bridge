ALTER TABLE media ADD COLUMN kind TEXT NOT NULL DEFAULT 'image';
ALTER TABLE media ADD COLUMN orig_name TEXT NOT NULL DEFAULT '';

CREATE TABLE file_refs (
    owner_type TEXT NOT NULL,
    owner_id   TEXT NOT NULL,
    chat       TEXT NOT NULL,
    msg_seq    BIGINT NOT NULL DEFAULT 0,
    med_id     TEXT NOT NULL DEFAULT '',
    kind       TEXT NOT NULL DEFAULT 'image',
    orig_name  TEXT NOT NULL DEFAULT '',
    state      TEXT NOT NULL,
    reason     TEXT NOT NULL DEFAULT '',
    at         BIGINT NOT NULL,
    PRIMARY KEY (owner_type, owner_id)
);
CREATE INDEX file_refs_chat_med ON file_refs(chat, med_id);
CREATE INDEX file_refs_msg ON file_refs(msg_seq);
CREATE INDEX file_refs_med ON file_refs(med_id);
