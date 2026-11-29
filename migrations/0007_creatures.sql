-- 0007 creatures: the creature register of the creatures feature module (cryptozoology), its links to sighting
-- reports and the creature-report fields of a sighting. The tables exist in every research area's database but
-- are only filled and shown where the module is on (internal/creatures, internal/profile/modules.go).
CREATE TABLE IF NOT EXISTS creatures (
    id            SERIAL PRIMARY KEY,
    slug          TEXT NOT NULL UNIQUE,
    name          TEXT NOT NULL,
    aliases       TEXT[] NOT NULL DEFAULT '{}',
    -- [{"name": "Sásq'ets", "region": "British Columbia", "language": "Halq'eméylem"}, ...]
    regional_names JSONB NOT NULL DEFAULT '[]'::jsonb,
    category      TEXT NOT NULL DEFAULT 'other'
                  CHECK (category IN ('hominid', 'lake/sea monster', 'flying', 'feline', 'canid', 'reptile', 'other')),
    summary       TEXT NOT NULL DEFAULT '',
    -- described appearance, as the reports and traditions give it (not a finding)
    size_range    TEXT,
    gait          TEXT,
    colour        TEXT,
    behaviour     TEXT,
    sounds        TEXT,
    first_recorded           TEXT,      -- as precise as is known: "1958-08", "c. 700", "1929"
    first_recorded_year      INTEGER,   -- for sorting and the timeline (negative = BCE)
    first_recorded_uncertain BOOLEAN NOT NULL DEFAULT false,
    first_source  TEXT,                 -- where the first record is, as reference works give it
    regions       TEXT[] NOT NULL DEFAULT '{}',
    folklore_origin TEXT,
    tradition     TEXT,
    status        TEXT NOT NULL DEFAULT 'unconfirmed'
                  CHECK (status IN ('unconfirmed', 'folklore', 'extinct, survival claimed', 'identified', 'hoax', 'confirmed')),
    status_notes  TEXT,
    entity_id     INTEGER REFERENCES entities(id) ON DELETE SET NULL,   -- its node in the graph (type 'creature')
    created_by    TEXT NOT NULL DEFAULT 'you',                          -- 'seed', 'you' or an agent's name
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS creatures_aliases_gin ON creatures USING gin (aliases);
CREATE INDEX IF NOT EXISTS creatures_category ON creatures (category);

-- Which sighting reports are of which creature, as event_sightings ties reports to incidents. basis: 'extracted'
-- (the creature-report extraction matched the name to the register), 'agent' (creature_link) or 'you'.
CREATE TABLE IF NOT EXISTS creature_sightings (
    creature_id INTEGER NOT NULL REFERENCES creatures(id) ON DELETE CASCADE,
    sighting_id INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    basis       TEXT NOT NULL DEFAULT 'you',
    note        TEXT NOT NULL DEFAULT '',
    created_by  TEXT NOT NULL DEFAULT 'you',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (creature_id, sighting_id)
);
CREATE INDEX IF NOT EXISTS creature_sightings_sighting ON creature_sightings (sighting_id);

-- The fields of a creature report that a UAP sighting row has no column for (the shared ones, such as date,
-- place, colour, duration, witnesses, behaviour and outcome, stay in sightings).
CREATE TABLE IF NOT EXISTS creature_reports (
    sighting_id   INTEGER PRIMARY KEY REFERENCES sightings(id) ON DELETE CASCADE,
    creature      TEXT,     -- the creature as the text names it
    size          TEXT,
    gait          TEXT,
    distance      TEXT,
    light         TEXT,     -- light conditions: daylight, dusk, moonlight, headlights
    habitat       TEXT,
    witness_count TEXT,
    evidence      TEXT      -- what was left: tracks, hair, scat, casts, photographs
);
