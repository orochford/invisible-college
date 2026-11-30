-- 0017 research notes: what a researcher (or an agent) adds to a case dossier by hand, and sightings entered by hand.
--
-- dossier_items: one row per thing added to a dossier other than a chat answer (those stay in dossier_attachments):
-- a free note, a news item, a reader passage or highlight, a sighting row, a link or a file. Like the chat answers
-- each row is a frozen copy (the news item's title and summary, the passage's quote, the sighting's summary as they
-- were when added) with references back to where it came from; the dossier's files get a "Notes and additions"
-- section made from these rows (internal/dossierchat). added_by is 'you' (the web pages) or the agent's name.
CREATE TABLE IF NOT EXISTS dossier_items (
    id            SERIAL PRIMARY KEY,
    dossier_slug  TEXT NOT NULL,
    kind          TEXT NOT NULL,                     -- note | news | passage | sighting | link | file
    title         TEXT NOT NULL DEFAULT '',
    body          TEXT NOT NULL DEFAULT '',          -- the note, the news summary, the quoted passage, the sighting
    url           TEXT,                              -- a link, or the news item's article
    source        TEXT,                              -- the news item's feed, a link's site
    item_date     TEXT,                              -- the news item's date
    document_id   INTEGER REFERENCES documents(id) ON DELETE SET NULL,
    page_idx      INTEGER,
    page_label    TEXT,
    annotation_id INTEGER REFERENCES annotations(id) ON DELETE SET NULL,
    news_item_id  INTEGER REFERENCES rss_items(id) ON DELETE SET NULL,
    sighting_id   INTEGER REFERENCES sightings(id) ON DELETE SET NULL,
    tags          TEXT[] NOT NULL DEFAULT '{}',
    note          TEXT NOT NULL DEFAULT '',
    meta          JSONB NOT NULL DEFAULT '{}'::jsonb, -- {job: <import job id>, manual: true, quote_found: false, ...}
    added_by      TEXT NOT NULL DEFAULT 'you',
    added_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by    TEXT,
    updated_at    TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS dossier_items_slug ON dossier_items (dossier_slug, id);
CREATE INDEX IF NOT EXISTS dossier_items_added ON dossier_items (added_at DESC);
CREATE INDEX IF NOT EXISTS dossier_items_tags ON dossier_items USING gin (tags);
CREATE INDEX IF NOT EXISTS dossier_items_sighting ON dossier_items (sighting_id) WHERE sighting_id IS NOT NULL;

-- Sightings entered by hand live in sightings like extracted ones, so the Atlas, sighting search, the stats and the
-- analysis jobs see them, flagged origin = 'manual' (NULL = extracted from a document). Every manual row belongs to
-- one library document, "Researcher's own records" (source manual://sightings, collection "Researcher"), whose one
-- page lists them: the jobs that need a document and a collection find one, and count all manual rows as one source.
-- manual_sightings keeps what an extracted row has no place for: who entered it and when, the citation, the date's
-- precision, the confidence and the dossier it was entered from.
ALTER TABLE sightings ADD COLUMN IF NOT EXISTS origin TEXT;
CREATE INDEX IF NOT EXISTS sightings_manual ON sightings (id) WHERE origin = 'manual';
CREATE TABLE IF NOT EXISTS manual_sightings (
    sighting_id    INTEGER PRIMARY KEY REFERENCES sightings(id) ON DELETE CASCADE,
    dossier_slug   TEXT,
    date_precision TEXT,                             -- day | month | year | decade | approximate
    citation       TEXT NOT NULL DEFAULT '',         -- where the researcher has it from: text or a URL
    confidence     TEXT,                             -- low | medium | high
    added_by       TEXT NOT NULL DEFAULT 'you',
    added_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by     TEXT,
    updated_at     TIMESTAMPTZ
);

-- The edit history of dossier items and manual sightings: one row per create, update and removal, with the values
-- before and after (removed rows keep their last values here).
CREATE TABLE IF NOT EXISTS manual_edits (
    id         SERIAL PRIMARY KEY,
    target     TEXT NOT NULL,                        -- item | sighting
    target_id  INTEGER NOT NULL,
    dossier_slug TEXT,
    action     TEXT NOT NULL,                        -- created | updated | removed
    by_name    TEXT NOT NULL DEFAULT 'you',
    at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    before     JSONB,
    after      JSONB
);
CREATE INDEX IF NOT EXISTS manual_edits_target ON manual_edits (target, target_id, id);
