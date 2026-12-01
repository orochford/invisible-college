-- 0021 feed health: what the app knows about a news feed or watched page that stopped working, so the person sees
-- a plain state instead of a raw error, and the app stops knocking on a closed door.
--
--   status            '' (fine), 'gone' (404/410 and no new feed found: needs attention, checked at most weekly),
--                     'blocked' (401/403: the site refuses automated access; checked at most weekly)
--   last_error        the plain sentence shown to the person; last_error_detail keeps the technical line
--   notice/notice_at  a note the app wants the person to see on the feed (a new address it switched to)
ALTER TABLE rss_feeds ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT '';
ALTER TABLE rss_feeds ADD COLUMN IF NOT EXISTS last_error_detail TEXT;
ALTER TABLE rss_feeds ADD COLUMN IF NOT EXISTS notice TEXT;
ALTER TABLE rss_feeds ADD COLUMN IF NOT EXISTS notice_at TIMESTAMPTZ;
ALTER TABLE feeds ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT '';
ALTER TABLE feeds ADD COLUMN IF NOT EXISTS last_error_detail TEXT;
ALTER TABLE feed_checks ADD COLUMN IF NOT EXISTS error_detail TEXT;

-- A news feed's history: address changes (a permanent redirect, a rediscovered feed, the recommended list, a
-- merge into a feed already subscribed), and the times it was found gone or blocked. kind='moved' rows also map
-- an old address to the new one, so the recommended list never adds the old address back beside the new one.
CREATE TABLE IF NOT EXISTS rss_feed_events (
    id SERIAL PRIMARY KEY,
    feed_id INTEGER NOT NULL REFERENCES rss_feeds(id) ON DELETE CASCADE,
    at TIMESTAMPTZ NOT NULL DEFAULT now(),
    kind TEXT NOT NULL,          -- moved, gone, blocked
    old_url TEXT,
    new_url TEXT,
    note TEXT NOT NULL DEFAULT '',
    detail TEXT
);
CREATE INDEX IF NOT EXISTS rss_feed_events_feed ON rss_feed_events (feed_id, id DESC);
CREATE INDEX IF NOT EXISTS rss_feed_events_moved ON rss_feed_events (old_url) WHERE kind = 'moved';

-- Items are new by (feed, guid); a feed that changed address may give the same story another guid, so Store also
-- matches by link and by title and date within the feed.
CREATE INDEX IF NOT EXISTS rss_items_feed_link ON rss_items (feed_id, link);
CREATE INDEX IF NOT EXISTS rss_items_feed_title ON rss_items (feed_id, lower(title));
