CREATE TABLE media_probe (
    med_id         TEXT PRIMARY KEY,
    format         TEXT NOT NULL DEFAULT '',
    video_codec    TEXT NOT NULL DEFAULT '',
    audio_codec    TEXT NOT NULL DEFAULT '',
    duration_ms    BIGINT NOT NULL DEFAULT 0,
    display_width  INT NOT NULL DEFAULT 0,
    display_height INT NOT NULL DEFAULT 0,
    rotation       INT NOT NULL DEFAULT 0,
    has_audio      INT NOT NULL DEFAULT 0,
    state          TEXT NOT NULL,
    reason         TEXT NOT NULL DEFAULT '',
    probed_at      BIGINT NOT NULL
);

CREATE TABLE media_summaries (
    sha256       TEXT NOT NULL,
    role_key     TEXT NOT NULL,
    prompt_ver   TEXT NOT NULL,
    summary      TEXT NOT NULL,
    duration_ms  BIGINT NOT NULL DEFAULT 0,
    has_audio    INT NOT NULL DEFAULT 0,
    created_at   BIGINT NOT NULL,
    last_used_at BIGINT NOT NULL,
    PRIMARY KEY (sha256, role_key, prompt_ver)
);
CREATE INDEX media_summaries_last_used ON media_summaries(last_used_at);
