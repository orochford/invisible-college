-- 0011 feed checks: one row per check of a watched page (`watch check`, job feeds.check, the News page's Sources
-- tab "Check now"): what it found, downloaded and imported, with the new documents. The Sources tab shows them as
-- each source's history; a check that imported files is a "drop", the agent trigger event `drop`
-- (internal/web/triggers.go), which the drop desk agent reports on.
CREATE TABLE IF NOT EXISTS feed_checks (
    id SERIAL PRIMARY KEY,
    feed_id INTEGER NOT NULL REFERENCES feeds(id) ON DELETE CASCADE,
    feed_name TEXT NOT NULL,
    collection TEXT NOT NULL DEFAULT '',
    checked_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    links INTEGER NOT NULL DEFAULT 0,          -- file links on the page
    new_links INTEGER NOT NULL DEFAULT 0,      -- not seen before
    downloaded INTEGER NOT NULL DEFAULT 0,
    failed INTEGER NOT NULL DEFAULT 0,
    imported INTEGER NOT NULL DEFAULT 0,       -- new documents in the library
    document_ids INTEGER[] NOT NULL DEFAULT '{}',
    baseline BOOLEAN NOT NULL DEFAULT false,   -- links recorded as seen, nothing downloaded
    report TEXT,
    error TEXT
);
CREATE INDEX IF NOT EXISTS feed_checks_feed ON feed_checks (feed_id, id DESC);
CREATE INDEX IF NOT EXISTS feed_checks_drops ON feed_checks (id) WHERE imported > 0;
