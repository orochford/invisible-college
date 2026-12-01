-- 0022 review helper: what a model suggested for a sighting in the review queue (/review), and what the person
-- did with it. One row per sighting (the latest suggestion); nothing here changes a sighting by itself.
--
--   basis            hash of the sighting's fields and the page text the suggestion was made from: when either
--                    changes (the sighting was fixed, the page re-read) the suggestion is stale and not shown
--   model            the model that made it (as resolved: provider/model)
--   verdict          keep, fix, drop or unsure (unsure: the model proposed changes the page does not support)
--   confidence       0..1, the model's own; the queue's "helper's view" order uses it
--   suggestion       the checked suggestion as the page shows it (reason, evidence, changes with their checks)
--   used_vision      the stored page text was poor, so the page image was read with the vision model
--   decided_at       when the person acted on it (decided_action: ok, fix or drop; decided_fields: the fields
--                    taken from the suggestion, and the ones the person changed before saving)
CREATE TABLE IF NOT EXISTS review_suggestions (
    sighting_id INTEGER PRIMARY KEY REFERENCES sightings(id) ON DELETE CASCADE,
    basis TEXT NOT NULL,
    model TEXT NOT NULL,
    verdict TEXT NOT NULL,
    confidence REAL,
    suggestion JSONB NOT NULL,
    used_vision BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_at TIMESTAMPTZ,
    decided_action TEXT,
    decided_fields JSONB
);
