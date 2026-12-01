-- 0020 the Chronicle (/chronicle): a dated record of what happened, per scope, built from the library's own data
-- (internal/chronicle). Each row of chronicle_events is one "memento": a concrete, dated development with the
-- news items, documents and reports it came from (evidence). Daily rows come from SQL detectors (no model) and one
-- model pass per scope per day; weekly and monthly rollups absorb the dailies (superseded_by, is_stale); the
-- backfill writes monthly or yearly rows for past periods.
--
-- chronicle_scopes: what a chronicle is kept for. The whole research area (kind 'area') is always there; the
-- person adds a dossier ('dossier', ref = its slug), a graph entity such as a programme or a case ('entity', ref =
-- the entity id) or a keyword group ('keywords', terms).
CREATE TABLE IF NOT EXISTS chronicle_scopes (
    id         SERIAL PRIMARY KEY,
    kind       TEXT NOT NULL,                    -- area | dossier | entity | keywords
    ref        TEXT NOT NULL DEFAULT '',
    label      TEXT NOT NULL,
    terms      TEXT[] NOT NULL DEFAULT '{}',     -- the words an item must contain (keywords; extra for the others)
    created_by TEXT NOT NULL DEFAULT 'you',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (kind, ref)
);
INSERT INTO chronicle_scopes (kind, ref, label, created_by) VALUES ('area', '', 'Whole research area', 'setup')
    ON CONFLICT (kind, ref) DO NOTHING;

-- One row per memento. content_hash is unique per scope: a model-written development hashes without its date, so
-- the same story on a later day bumps occurrences and last_seen instead of adding a row; a detector hashes with
-- the date (a spike on another day is another fact) or with the identity of what it found (a flap, a release).
-- hidden = deleted by the person: the row stays so the same event is not written again.
CREATE TABLE IF NOT EXISTS chronicle_events (
    id            SERIAL PRIMARY KEY,
    scope_id      INTEGER NOT NULL REFERENCES chronicle_scopes(id) ON DELETE CASCADE,
    event_type    TEXT NOT NULL,                 -- development | report_spike | news_spike | flap | release | claims | library | rollup | period
    title         TEXT NOT NULL,
    description   TEXT NOT NULL DEFAULT '',
    significance  TEXT NOT NULL DEFAULT 'medium', -- low | medium | high | critical
    data          JSONB NOT NULL DEFAULT '{}'::jsonb,
    entities      TEXT[] NOT NULL DEFAULT '{}',
    evidence      JSONB NOT NULL DEFAULT '[]'::jsonb, -- [{k: news|doc|report|incident|flap|claim|dispute, id, t, ...}]
    n_items       INTEGER NOT NULL DEFAULT 0,
    content_hash  TEXT NOT NULL,
    event_date    DATE NOT NULL,
    end_date      DATE,                          -- the last day of a rollup's or a backfill row's period
    last_seen     DATE,
    occurrences   INTEGER NOT NULL DEFAULT 1,
    granularity   TEXT NOT NULL DEFAULT 'daily', -- daily | weekly | monthly | yearly
    source        TEXT NOT NULL,                 -- detector | model | rollup | backfill
    model         TEXT,                          -- the model that wrote it (NULL = none)
    pinned        BOOLEAN NOT NULL DEFAULT false,
    hidden        BOOLEAN NOT NULL DEFAULT false,
    is_stale      BOOLEAN NOT NULL DEFAULT false,
    superseded_by INTEGER REFERENCES chronicle_events(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (scope_id, content_hash)
);
CREATE INDEX IF NOT EXISTS chronicle_events_scope_date ON chronicle_events (scope_id, event_date DESC);
CREATE INDEX IF NOT EXISTS chronicle_events_scope_gran ON chronicle_events (scope_id, granularity);

-- One row per unit of work (a scope's day, week, month, backfill period, state doc), so each runs once.
CREATE TABLE IF NOT EXISTS chronicle_runs (
    id         SERIAL PRIMARY KEY,
    scope_id   INTEGER NOT NULL REFERENCES chronicle_scopes(id) ON DELETE CASCADE,
    run_type   TEXT NOT NULL,                    -- daily | weekly | monthly | backfill_year | backfill_month
    run_date   DATE NOT NULL,
    status     TEXT NOT NULL,                    -- completed | skipped | failed | no_model
    items      INTEGER NOT NULL DEFAULT 0,
    created    INTEGER NOT NULL DEFAULT 0,
    deduped    INTEGER NOT NULL DEFAULT 0,
    model      TEXT,
    note       TEXT,
    seconds    REAL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (scope_id, run_type, run_date)
);

-- The living "state of things" paragraph per scope, rewritten from the rollups.
CREATE TABLE IF NOT EXISTS chronicle_state (
    scope_id     INTEGER PRIMARY KEY REFERENCES chronicle_scopes(id) ON DELETE CASCADE,
    summary      TEXT NOT NULL,
    key_entities TEXT[] NOT NULL DEFAULT '{}',
    trend        TEXT,
    model        TEXT,
    n_events     INTEGER NOT NULL DEFAULT 0,
    generated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Claim threads and disputes already seen by a scope: the claims and disputes jobs rebuild their tables, so "new"
-- means a title not seen before. The first look records them all without writing events.
CREATE TABLE IF NOT EXISTS chronicle_seen (
    scope_id INTEGER NOT NULL REFERENCES chronicle_scopes(id) ON DELETE CASCADE,
    kind     TEXT NOT NULL,                      -- claim | dispute
    key      TEXT NOT NULL,
    seen_at  DATE NOT NULL DEFAULT CURRENT_DATE,
    PRIMARY KEY (scope_id, kind, key)
);

-- The chat agents that read the news may read the chronicle (the chronicle tool, read-only).
UPDATE agents SET tools = tools || ARRAY['chronicle']
 WHERE tools IS NOT NULL AND 'news_search' = ANY(tools) AND NOT ('chronicle' = ANY(tools));
