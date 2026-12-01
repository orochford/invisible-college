-- 0018 notes outside a dossier: the Notes page's "New note" and News' "Add note" / "Add to notes" keep a
-- dossier_items row with no dossier (dossier_slug NULL): a loose note, or a news item saved to Notes. The rest of
-- the row is as in 0017 (a note about a news item has news_item_id set; a kept voice recording is meta.audio).
ALTER TABLE dossier_items ALTER COLUMN dossier_slug DROP NOT NULL;
CREATE INDEX IF NOT EXISTS dossier_items_news ON dossier_items (news_item_id) WHERE news_item_id IS NOT NULL;
