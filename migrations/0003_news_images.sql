-- News item pictures: the image a feed gives for an item (media:thumbnail, media:content, an image enclosure,
-- the item image, or the first <img> in its HTML). NULL when the feed has none (e.g. Google News).
ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS image TEXT;
