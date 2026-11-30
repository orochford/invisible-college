-- 0014 news pictures for every item: once, on the first start after the upgrade, a catch-up of all items still
-- without a picture (0013's covered only the newest 100). Job news.images does a page of 100, newest first, at a
-- polite pace per site, then queues the next page behind any new items' pictures. Cards show their source's
-- tile (internal/news/tile.go) until their picture comes. Items refused earlier ('HTTP 403/401/451') get
-- the long retry interval from now on: their note is rewritten to start with 'blocked: '. Pictures that came
-- as AVIF ("unknown format") are asked again now, with the Accept header that gets JPEG, PNG or WebP instead.
UPDATE rss_items SET image_note = 'blocked: ' || image_note
WHERE image_thumb IS NULL AND image_note ~ '^HTTP (401|403|451) from ';
UPDATE rss_items SET image_checked = NULL, image_note = NULL
WHERE image_thumb IS NULL AND image_note LIKE 'not a picture we can read%';
INSERT INTO jobs(kind, args, created_by, priority)
SELECT 'news.images', '{"all": true}'::jsonb, 'upgrade', 150
WHERE EXISTS (SELECT 1 FROM rss_items WHERE image_thumb IS NULL);
