-- 0009 the known-animal check and habitat context of the creatures module (cryptozoology, phase 2; see
-- docs/cryptozoology.md). Like 0007 the tables exist in every research area's database and are only filled where
-- the module is on (`dixie job knownanimals`, `dixie job habitat`). Everything here is a list of possibilities
-- with its sources, never a verdict on a report.

-- One known-animal check of a report: when it ran, on what (category, place, months, radius), the light at the
-- time (from the ephemeris, as context), the GBIF datasets behind the counts with their licences, and the
-- citation of the search. A report with a row here has been checked, even when nothing was found.
CREATE TABLE IF NOT EXISTS report_checks (
    sighting_id  INTEGER PRIMARY KEY REFERENCES sightings(id) ON DELETE CASCADE,
    status       TEXT NOT NULL DEFAULT 'done',   -- done | no place | no category | error
    categories   TEXT[] NOT NULL DEFAULT '{}',   -- the creature categories whose look-alike tables were used
    lat          DOUBLE PRECISION,
    lon          DOUBLE PRECISION,
    months       INTEGER[] NOT NULL DEFAULT '{}', -- the report's month ±1 (empty: no month, all year counted)
    radius_km    REAL,
    light        JSONB,                           -- sun and moon at the report's time and place, or why not
    datasets     JSONB NOT NULL DEFAULT '[]'::jsonb, -- [{"key", "title", "license", "records"}]
    licences     JSONB NOT NULL DEFAULT '{}'::jsonb, -- {"CC0 1.0": 12, "CC BY 4.0": 3, ...} records by licence
    citation     TEXT,                            -- GBIF.org (date) GBIF Occurrence Search <url>
    error        TEXT,
    table_version INTEGER,                        -- the look-alike table's version
    computed_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The possible misidentifications of a report: known animals (GBIF taxa with records near the place) and other
-- look-alikes from the table (people, objects, escaped animals), each with its weight and why it is listed.
CREATE TABLE IF NOT EXISTS report_candidates (
    id            SERIAL PRIMARY KEY,
    sighting_id   INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    taxon_key     BIGINT,             -- GBIF backbone key; null for a look-alike that is not a taxon
    name          TEXT NOT NULL,      -- the scientific name, or the look-alike's label
    common_name   TEXT,
    category      TEXT,               -- the creature category of the look-alike table it came from
    score         REAL NOT NULL,      -- a weight for ordering (table prior × local records), not a probability
    basis         TEXT NOT NULL,      -- 'gbif' (records near the place) or 'table' (not checked against records)
    kind          TEXT,               -- for 'table' rows: human, object, captive
    n_records     INTEGER,            -- GBIF records within radius_km in the months of the check
    n_records_year INTEGER,           -- the same in any month
    nearest_km    REAL,               -- the smallest ring with a record (an upper bound: 5, 15, radius or twice it)
    radius_km     REAL,
    in_range      BOOLEAN,            -- inside an IUCN range polygon (only when the user provided the range maps)
    why           TEXT,               -- from the look-alike table
    UNIQUE (sighting_id, name)
);
CREATE INDEX IF NOT EXISTS report_candidates_sighting ON report_candidates (sighting_id);

-- The habitat at a report's point, sampled from local or fetched rasters and shapefiles (internal/geo).
CREATE TABLE IF NOT EXISTS report_habitat (
    sighting_id    INTEGER PRIMARY KEY REFERENCES sightings(id) ON DELETE CASCADE,
    lat            DOUBLE PRECISION NOT NULL,
    lon            DOUBLE PRECISION NOT NULL,
    water_km       REAL,              -- to the nearest open water (WorldCover class 80); null: none within water_max_km
    water_max_km   REAL,
    land_cover     TEXT,
    land_cover_code INTEGER,
    tree_share     REAL,              -- share of tree cover within tree_radius_m
    tree_radius_m  REAL,
    elevation_m    REAL,
    population_km2 REAL,              -- people per km² (GHSL 2020, at the place today)
    protected      BOOLEAN,           -- null: no protected-area file to look in
    protected_name TEXT,
    sources        JSONB NOT NULL DEFAULT '{}'::jsonb, -- per field: dataset, version, licence, attribution, DOI
    notes          TEXT[] NOT NULL DEFAULT '{}',
    computed_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
