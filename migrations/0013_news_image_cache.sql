-- 0013 news card pictures from article pages, cached on this machine. Most feeds (Google News, many blogs) give
-- no picture, so the Go job news.images reads the article page's head for its og:image / twitter:image / first
-- large <img> (Google News links resolved to the publisher first), downloads the picture once and keeps a card
-- thumbnail in the app's cache (cache/news-images/<name>.jpg), served by /news/img/<id>.
--   image          stays the picture's address (the feed's, or the one found on the page): the source of record
--   image_thumb    the cached thumbnail's file name
--   image_checked  when the page or picture was last tried
--   image_note     'none' (the page has no picture: asked again after a week) or the last error (after a day)
ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS image_thumb TEXT;
ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS image_checked TIMESTAMPTZ;
ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS image_note TEXT;
-- once, on the first start after the upgrade: pictures for the newest 100 items (a database with no news yet
-- needs none; new items get theirs after each fetch)
INSERT INTO jobs(kind, args, created_by)
SELECT 'news.images', '{"limit": 100, "backfill": true}'::jsonb, 'upgrade'
WHERE EXISTS (SELECT 1 FROM rss_items);
