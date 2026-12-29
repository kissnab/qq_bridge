CREATE TABLE person_familiarity_state (
    person      TEXT PRIMARY KEY,
    level       TEXT NOT NULL,
    reason      TEXT NOT NULL DEFAULT '',
    updated_day TEXT NOT NULL DEFAULT '',
    updated_bat TEXT NOT NULL DEFAULT '',
    updated_at  BIGINT NOT NULL
);

CREATE TABLE person_familiarity_events (
    ev_id       TEXT PRIMARY KEY,
    bat_id      TEXT NOT NULL,
    tc_id       TEXT NOT NULL DEFAULT '',
    day         TEXT NOT NULL,
    person      TEXT NOT NULL,
    from_level  TEXT NOT NULL,
    to_level    TEXT NOT NULL,
    active_days INTEGER NOT NULL DEFAULT 0,
    reason      TEXT NOT NULL DEFAULT '',
    state       TEXT NOT NULL,
    created_at  BIGINT NOT NULL
);
CREATE INDEX idx_fam_events_bat ON person_familiarity_events(bat_id, person);
CREATE INDEX idx_fam_events_person ON person_familiarity_events(person, created_at);
