-- 0015 Blogger feeds give 72-pixel thumbnails ("s72-c"), which were refused as too small for a card. The fetcher
-- now asks those hosts for the full-size picture (news.FullSizeURL); try those items again once.
UPDATE rss_items SET image_checked = NULL, image_note = NULL
WHERE image_thumb IS NULL AND image_note LIKE 'picture too small%';
INSERT INTO jobs(kind, args, created_by, priority)
SELECT 'news.images', '{"all": true}'::jsonb, 'upgrade', 150
WHERE EXISTS (SELECT 1 FROM rss_items WHERE image_thumb IS NULL AND image_checked IS NULL);
