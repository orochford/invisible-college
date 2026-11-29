-- 0010 creatures phase 3: the physical evidence register, the extinct-and-rediscovered species reference and the
-- folklore layer of the creatures feature module (internal/creatures, docs/cryptozoology.md). Like 0007 the tables
-- exist in every research area's database but are only filled and shown where the module is on.

-- One piece of physical evidence: a footprint or its cast, hair, a DNA sample, scat, a photograph, a film or video,
-- a recording, a specimen or remains. Measurements and dermal ridges are for footprints and casts.
CREATE TABLE IF NOT EXISTS evidence_items (
    id            SERIAL PRIMARY KEY,
    kind          TEXT NOT NULL DEFAULT 'other'
                  CHECK (kind IN ('footprint', 'cast', 'hair', 'dna', 'scat', 'photo', 'video', 'audio', 'specimen', 'other')),
    title         TEXT NOT NULL,
    description   TEXT NOT NULL DEFAULT '',
    creature_id   INTEGER REFERENCES creatures(id) ON DELETE SET NULL,
    collected_on  TEXT,      -- as precise as is known: "1967-10-20", "1951-11", "c. 1890"
    collected_year INTEGER,  -- for sorting
    collected_uncertain BOOLEAN NOT NULL DEFAULT false,
    place         TEXT,
    lat           DOUBLE PRECISION,
    lon           DOUBLE PRECISION,
    collected_by  TEXT,
    held_by       TEXT,      -- where it is now: a person, museum or lab ("lost" when nobody knows)
    catalogue_no  TEXT,
    length_cm     NUMERIC,   -- footprints and casts
    width_cm      NUMERIC,
    measurements  TEXT,      -- anything else measured: stride, depth, digits, hair length
    dermal_ridges TEXT,      -- footprints and casts: whether ridges are reported, by whom, and the dispute
    status        TEXT NOT NULL DEFAULT 'unexamined'
                  CHECK (status IN ('unexamined', 'inconclusive', 'misidentified', 'hoax', 'unknown after examination')),
    identified_as TEXT,      -- misidentified: as what (a known animal, a person, an object)
    hoax_source   TEXT,      -- hoax: who showed it to be one, where
    status_notes  TEXT,
    created_by    TEXT NOT NULL DEFAULT 'you',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS evidence_items_creature ON evidence_items (creature_id);

-- The sighting reports an item belongs to.
CREATE TABLE IF NOT EXISTS evidence_reports (
    item_id     INTEGER NOT NULL REFERENCES evidence_items(id) ON DELETE CASCADE,
    sighting_id INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    PRIMARY KEY (item_id, sighting_id)
);
CREATE INDEX IF NOT EXISTS evidence_reports_sighting ON evidence_reports (sighting_id);

-- The chain of custody: each hand-over, from whom to whom, when, with a library page that records it.
CREATE TABLE IF NOT EXISTS evidence_custody (
    id          SERIAL PRIMARY KEY,
    item_id     INTEGER NOT NULL REFERENCES evidence_items(id) ON DELETE CASCADE,
    on_date     TEXT,
    year        INTEGER,
    action      TEXT NOT NULL DEFAULT 'transferred'
                CHECK (action IN ('collected', 'transferred', 'sampled', 'returned', 'lost', 'other')),
    from_holder TEXT,
    to_holder   TEXT,
    note        TEXT NOT NULL DEFAULT '',
    document_id INTEGER REFERENCES documents(id) ON DELETE SET NULL,
    page_idx    INTEGER,
    created_by  TEXT NOT NULL DEFAULT 'you',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS evidence_custody_item ON evidence_custody (item_id);

-- Laboratory and expert examinations: who, how, when, what they found, and the report.
CREATE TABLE IF NOT EXISTS evidence_tests (
    id            SERIAL PRIMARY KEY,
    item_id       INTEGER NOT NULL REFERENCES evidence_items(id) ON DELETE CASCADE,
    lab           TEXT NOT NULL DEFAULT '',
    method        TEXT NOT NULL DEFAULT '',   -- mtDNA, nuclear DNA, hair microscopy, morphology, photogrammetry
    tested_on     TEXT,
    year          INTEGER,
    result        TEXT NOT NULL DEFAULT '',
    identified_as TEXT,
    published_ref TEXT,                       -- the published report, as cited
    document_id   INTEGER REFERENCES documents(id) ON DELETE SET NULL,
    page_idx      INTEGER,
    created_by    TEXT NOT NULL DEFAULT 'you',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS evidence_tests_item ON evidence_tests (item_id);

-- Library documents and pages attached to an item as a whole (custody steps and tests carry their own).
CREATE TABLE IF NOT EXISTS evidence_sources (
    id          SERIAL PRIMARY KEY,
    item_id     INTEGER NOT NULL REFERENCES evidence_items(id) ON DELETE CASCADE,
    document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    page_idx    INTEGER,
    note        TEXT NOT NULL DEFAULT '',
    created_by  TEXT NOT NULL DEFAULT 'you',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS evidence_sources_item ON evidence_sources (item_id);

-- Species once declared extinct and found again, species known to local people long before Western science
-- described them, and the contrast cases (declared extinct, survival claimed, not found). A reference the curator
-- compares survival claims with; the seed is internal/creatures/seed_rediscoveries.json.
CREATE TABLE IF NOT EXISTS rediscoveries (
    id              SERIAL PRIMARY KEY,
    slug            TEXT NOT NULL UNIQUE,
    common_name     TEXT NOT NULL,
    taxon           TEXT NOT NULL DEFAULT '',
    kind            TEXT NOT NULL DEFAULT 'rediscovered'
                    CHECK (kind IN ('rediscovered', 'rediscovered, since lost', 'rediscovery claimed',
                                    'new to Western science', 'not rediscovered')),
    animal_group    TEXT NOT NULL DEFAULT '',          -- fish, bird, mammal, reptile, insect
    categories      TEXT[] NOT NULL DEFAULT '{}',       -- register categories it is a comparable case for
    regions         TEXT[] NOT NULL DEFAULT '{}',
    lost_text       TEXT,      -- when it was declared extinct or was unknown, as precise as is known
    lost_year       INTEGER,
    lost_by         TEXT,      -- who declared it (or "known only from fossils")
    found_text      TEXT,      -- when it was rediscovered or described
    found_year      INTEGER,
    found_by        TEXT,
    dates_uncertain BOOLEAN NOT NULL DEFAULT false,
    summary         TEXT NOT NULL DEFAULT '',
    source          TEXT NOT NULL DEFAULT '',          -- the published source(s), as cited
    created_by      TEXT NOT NULL DEFAULT 'you',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The folklore layer: a tradition about a creature as one people tells it, with the names in its language and the
-- texts that record it. tier: the evidence tier the tradition's record sits in (tradition, historical account).
CREATE TABLE IF NOT EXISTS creature_traditions (
    id           SERIAL PRIMARY KEY,
    creature_id  INTEGER REFERENCES creatures(id) ON DELETE CASCADE,
    people       TEXT NOT NULL,                 -- the culture or people whose tradition it is
    region       TEXT NOT NULL DEFAULT '',
    language     TEXT NOT NULL DEFAULT '',
    names        TEXT[] NOT NULL DEFAULT '{}',  -- the names used, in that language
    summary      TEXT NOT NULL DEFAULT '',      -- the tradition on its own terms
    -- whether identifying the being with the modern cryptid is contested, and by whom
    identification_note TEXT,
    source_texts TEXT NOT NULL DEFAULT '',      -- the texts that record it, as cited
    document_id  INTEGER REFERENCES documents(id) ON DELETE SET NULL,
    page_idx     INTEGER,
    recorded     TEXT,                          -- when first written down, as precise as is known
    recorded_year INTEGER,
    recorded_uncertain BOOLEAN NOT NULL DEFAULT false,
    tier         TEXT NOT NULL DEFAULT 'tradition' CHECK (tier IN ('tradition', 'historical account')),
    created_by   TEXT NOT NULL DEFAULT 'you',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS creature_traditions_creature ON creature_traditions (creature_id);

-- The report tier of a creature-report link: told as lore, a dated historical account, or a modern witness report.
-- NULL: not graded yet.
ALTER TABLE creature_sightings ADD COLUMN IF NOT EXISTS tier TEXT
    CHECK (tier IN ('tradition', 'historical account', 'modern sighting'));
