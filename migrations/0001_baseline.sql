-- 0001 baseline: the schema as the Python code created it on 2026-11-27 (db.SCHEMA plus every
-- module's ensure_tables). Idempotent: existing databases already have these objects.
-- @EMBEDDING_DIM@ is filled from DIXIE_EMBEDDING_DIM by the migration runner.


-- ── core (db.py) ──

CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE IF NOT EXISTS settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS agents (
    id            SERIAL PRIMARY KEY,
    name          TEXT UNIQUE NOT NULL,
    model         TEXT,
    system_prompt TEXT NOT NULL DEFAULT '',
    temperature   REAL NOT NULL DEFAULT 0.7,
    use_rag       BOOLEAN NOT NULL DEFAULT TRUE,
    state         TEXT NOT NULL DEFAULT 'idle',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS tasks (
    id          SERIAL PRIMARY KEY,
    title       TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'backlog',
    agent_id    INTEGER REFERENCES agents(id) ON DELETE SET NULL,
    result      TEXT NOT NULL DEFAULT '',
    position    INTEGER NOT NULL DEFAULT 0,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS conversations (
    id         SERIAL PRIMARY KEY,
    title      TEXT NOT NULL DEFAULT 'console',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS messages (
    id              SERIAL PRIMARY KEY,
    conversation_id INTEGER NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    role            TEXT NOT NULL,
    content         TEXT NOT NULL,
    agent_id        INTEGER REFERENCES agents(id) ON DELETE SET NULL,
    model           TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS documents (
    id         SERIAL PRIMARY KEY,
    title      TEXT NOT NULL,
    source     TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS chunks (
    id          SERIAL PRIMARY KEY,
    document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    idx         INTEGER NOT NULL,
    content     TEXT NOT NULL,
    embedding   vector(@EMBEDDING_DIM@)
);

CREATE TABLE IF NOT EXISTS model_aliases (
    alias       TEXT PRIMARY KEY,
    model       TEXT NOT NULL,
    api_base    TEXT,
    description TEXT NOT NULL DEFAULT ''
);

ALTER TABLE agents ADD COLUMN IF NOT EXISTS tools TEXT[];
ALTER TABLE model_aliases ADD COLUMN IF NOT EXISTS tool_mode TEXT NOT NULL DEFAULT 'native';
ALTER TABLE documents ADD COLUMN IF NOT EXISTS tags TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE documents ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT now();
ALTER TABLE documents ADD COLUMN IF NOT EXISTS created_by TEXT;
CREATE INDEX IF NOT EXISTS documents_tags_gin ON documents USING gin (tags);

CREATE TABLE IF NOT EXISTS integrations (
    name          TEXT PRIMARY KEY,
    description   TEXT NOT NULL DEFAULT '',
    base_url      TEXT NOT NULL,
    auth_header   TEXT NOT NULL DEFAULT 'Authorization',
    auth_template TEXT NOT NULL DEFAULT 'Bearer {secret}',
    secret_name   TEXT,
    approval      TEXT NOT NULL DEFAULT 'writes',   -- always | writes | never
    docs_document_id INTEGER REFERENCES documents(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE documents ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'text';
ALTER TABLE documents ADD COLUMN IF NOT EXISTS author TEXT;
ALTER TABLE documents ADD COLUMN IF NOT EXISTS published TEXT;
ALTER TABLE documents ADD COLUMN IF NOT EXISTS url TEXT;
ALTER TABLE documents ADD COLUMN IF NOT EXISTS meta JSONB NOT NULL DEFAULT '{}';

CREATE TABLE IF NOT EXISTS doc_pages (
    document_id INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    idx         INTEGER NOT NULL,
    label       TEXT NOT NULL,
    text        TEXT NOT NULL,
    PRIMARY KEY (document_id, idx)
);
ALTER TABLE chunks ADD COLUMN IF NOT EXISTS page_idx INTEGER;

CREATE TABLE IF NOT EXISTS annotations (
    id           SERIAL PRIMARY KEY,
    document_id  INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    page_idx     INTEGER NOT NULL DEFAULT 0,
    start_offset INTEGER,
    end_offset   INTEGER,
    quote        TEXT NOT NULL DEFAULT '',
    note         TEXT NOT NULL DEFAULT '',
    kind         TEXT NOT NULL DEFAULT 'highlight',      -- highlight | note | question
    tags         TEXT[] NOT NULL DEFAULT '{}',
    created_by   TEXT NOT NULL DEFAULT 'you',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    embedding    vector(@EMBEDDING_DIM@)
);
ALTER TABLE annotations ADD COLUMN IF NOT EXISTS embedding vector(@EMBEDDING_DIM@);
CREATE INDEX IF NOT EXISTS annotations_doc ON annotations(document_id, page_idx);
CREATE INDEX IF NOT EXISTS annotations_tags_gin ON annotations USING gin (tags);

CREATE TABLE IF NOT EXISTS entities (
    id          SERIAL PRIMARY KEY,
    name        TEXT NOT NULL,
    type        TEXT NOT NULL DEFAULT 'concept',
    aliases     TEXT[] NOT NULL DEFAULT '{}',
    description TEXT NOT NULL DEFAULT '',
    attrs       JSONB NOT NULL DEFAULT '{}',
    wikidata_id TEXT,
    created_by  TEXT NOT NULL DEFAULT 'you',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS entities_type_name ON entities (type, lower(name));
CREATE INDEX IF NOT EXISTS entities_aliases_gin ON entities USING gin (aliases);

CREATE TABLE IF NOT EXISTS relations (
    id          SERIAL PRIMARY KEY,
    src_id      INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
    rel         TEXT NOT NULL,
    dst_id      INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
    note        TEXT NOT NULL DEFAULT '',
    confidence  REAL,
    date_from   TEXT,
    date_to     TEXT,
    created_by  TEXT NOT NULL DEFAULT 'you',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS relations_triple ON relations (src_id, rel, dst_id);
CREATE INDEX IF NOT EXISTS relations_dst ON relations (dst_id);

CREATE TABLE IF NOT EXISTS evidence (
    id            SERIAL PRIMARY KEY,
    entity_id     INTEGER REFERENCES entities(id) ON DELETE CASCADE,
    relation_id   INTEGER REFERENCES relations(id) ON DELETE CASCADE,
    document_id   INTEGER REFERENCES documents(id) ON DELETE CASCADE,
    page_idx      INTEGER,
    annotation_id INTEGER REFERENCES annotations(id) ON DELETE SET NULL,
    quote         TEXT NOT NULL DEFAULT '',
    url           TEXT,
    created_by    TEXT NOT NULL DEFAULT 'you',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (entity_id IS NOT NULL OR relation_id IS NOT NULL)
);
CREATE INDEX IF NOT EXISTS evidence_entity ON evidence (entity_id);
CREATE INDEX IF NOT EXISTS evidence_relation ON evidence (relation_id);
CREATE INDEX IF NOT EXISTS evidence_document ON evidence (document_id);

CREATE TABLE IF NOT EXISTS llm_usage (
    id                SERIAL PRIMARY KEY,
    ts                TIMESTAMPTZ NOT NULL DEFAULT now(),
    model             TEXT NOT NULL,
    kind              TEXT NOT NULL,
    agent             TEXT,
    task_id           INTEGER,
    prompt_tokens     INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens  INTEGER NOT NULL DEFAULT 0,
    latency_ms        INTEGER NOT NULL DEFAULT 0,
    ok                BOOLEAN NOT NULL DEFAULT TRUE,
    estimated         BOOLEAN NOT NULL DEFAULT FALSE,
    cost_usd          DOUBLE PRECISION
);
CREATE INDEX IF NOT EXISTS llm_usage_ts ON llm_usage(ts);
ALTER TABLE model_aliases ADD COLUMN IF NOT EXISTS price_in DOUBLE PRECISION;
ALTER TABLE model_aliases ADD COLUMN IF NOT EXISTS price_out DOUBLE PRECISION;

CREATE TABLE IF NOT EXISTS tool_settings (
    name     TEXT PRIMARY KEY,
    enabled  BOOLEAN NOT NULL DEFAULT TRUE,
    approval TEXT                                    -- NULL = tool default | always | never
);

CREATE INDEX IF NOT EXISTS chunks_document_idx ON chunks(document_id);
CREATE INDEX IF NOT EXISTS chunks_embedding_hnsw ON chunks USING hnsw (embedding vector_cosine_ops);

-- Keyword half of hybrid search: a stemmed full-text vector per chunk, and document frequencies of its
-- lexemes (rebuilt by rag.ensure_lexemes when the chunk count drifts) so rare terms like names weigh most.
ALTER TABLE chunks ADD COLUMN IF NOT EXISTS tsv tsvector GENERATED ALWAYS AS (to_tsvector('english', content)) STORED;
CREATE INDEX IF NOT EXISTS chunks_tsv_gin ON chunks USING gin (tsv);
CREATE TABLE IF NOT EXISTS chunk_lexemes (word TEXT PRIMARY KEY, ndoc INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS chunk_lexeme_meta (
    id       INTEGER PRIMARY KEY DEFAULT 1,
    chunks   INTEGER NOT NULL,
    built_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- A collection is a dataset: a records release, a book shelf, research sources. One per document;
-- tags cut across collections.
CREATE TABLE IF NOT EXISTS collections (
    id          SERIAL PRIMARY KEY,
    name        TEXT NOT NULL,
    slug        TEXT NOT NULL UNIQUE,
    kind        TEXT NOT NULL DEFAULT 'records',   -- records | books | research | web | mixed
    description TEXT NOT NULL DEFAULT '',
    source_url  TEXT,
    settings    JSONB NOT NULL DEFAULT '{}',      -- import defaults: graph, ocr, vision, transcribe, copy
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE documents ADD COLUMN IF NOT EXISTS collection_id INTEGER REFERENCES collections(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS documents_collection_idx ON documents(collection_id);
CREATE INDEX IF NOT EXISTS documents_sha256_idx ON documents ((meta->>'sha256'));
ALTER TABLE integrations ADD COLUMN IF NOT EXISTS key_optional BOOLEAN NOT NULL DEFAULT false;
CREATE INDEX IF NOT EXISTS entities_key ON entities ((lower(regexp_replace(name, '[^a-zA-Z0-9]', '', 'g'))));

CREATE TABLE IF NOT EXISTS sightings (
    id            SERIAL PRIMARY KEY,
    document_id   INTEGER NOT NULL REFERENCES documents(id) ON DELETE CASCADE,
    page_idx      INTEGER,
    case_ref      TEXT,
    date          TEXT,
    year          INTEGER,
    time_of_day   TEXT,
    location      TEXT,
    region        TEXT,
    country       TEXT,
    lat           REAL,
    lon           REAL,
    duration      TEXT,
    object_count  TEXT,
    shape         TEXT,
    color         TEXT,
    witnesses     TEXT,
    witness_kind  TEXT,
    sensors       TEXT[] NOT NULL DEFAULT '{}',
    behavior      TEXT,
    outcome       TEXT,
    explanation   TEXT,
    summary       TEXT NOT NULL DEFAULT '',
    quote         TEXT NOT NULL DEFAULT '',
    quote_located BOOLEAN NOT NULL DEFAULT false,
    model         TEXT,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS sightings_document ON sightings(document_id);
CREATE INDEX IF NOT EXISTS sightings_year ON sightings(year);
-- Geocoding: where a place name was resolved to, how precisely, by what.
ALTER TABLE sightings ADD COLUMN IF NOT EXISTS geo_label TEXT;
ALTER TABLE sightings ADD COLUMN IF NOT EXISTS geo_precision TEXT;
ALTER TABLE sightings ADD COLUMN IF NOT EXISTS geo_source TEXT;
-- An outside database's own verdict for the case (GEIPAN A, B, C, D1, D2).
ALTER TABLE sightings ADD COLUMN IF NOT EXISTS source_class TEXT;
-- Hand review (web UI /review): 'ok', 'fixed' or 'dropped' (dropped rows are kept but left out of results);
-- review_prev keeps the values a fix replaced, newest last, so it can be undone.
ALTER TABLE sightings ADD COLUMN IF NOT EXISTS review TEXT;
ALTER TABLE sightings ADD COLUMN IF NOT EXISTS reviewed_at TIMESTAMPTZ;
ALTER TABLE sightings ADD COLUMN IF NOT EXISTS review_prev JSONB;
CREATE TABLE IF NOT EXISTS geocache (
    query     TEXT PRIMARY KEY,
    lat       DOUBLE PRECISION,
    lon       DOUBLE PRECISION,
    label     TEXT,
    precision TEXT,
    source    TEXT,
    at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE geocache ADD COLUMN IF NOT EXISTS category TEXT;
ALTER TABLE conversations ADD COLUMN IF NOT EXISTS document_id INTEGER;   -- the reader's Ask panel
CREATE TABLE IF NOT EXISTS sky_checks (
    sighting_id INTEGER PRIMARY KEY REFERENCES sightings(id) ON DELETE CASCADE,
    at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    utc         TIMESTAMPTZ,
    time_basis  TEXT NOT NULL,
    summary     TEXT NOT NULL,
    data        JSONB NOT NULL DEFAULT '{}'
);
CREATE TABLE IF NOT EXISTS events (
    id            SERIAL PRIMARY KEY,
    date          TEXT,
    year          INTEGER,
    place         TEXT,
    country       TEXT,
    lat           DOUBLE PRECISION,
    lon           DOUBLE PRECISION,
    n_reports     INTEGER NOT NULL,
    n_documents   INTEGER NOT NULL,
    n_collections INTEGER NOT NULL,
    has_record    BOOLEAN NOT NULL DEFAULT false,
    earliest_document_id INTEGER,
    outcome       TEXT,
    summary       TEXT NOT NULL DEFAULT '',
    match_basis   TEXT NOT NULL DEFAULT '',
    built_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS event_sightings (
    event_id    INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
    sighting_id INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    PRIMARY KEY (event_id, sighting_id)
);
CREATE INDEX IF NOT EXISTS event_sightings_sighting ON event_sightings(sighting_id);
-- Model decisions on near-miss event pairs, keyed by one sighting from each side so they survive rebuilds.
CREATE TABLE IF NOT EXISTS event_reviews (
    a     INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    b     INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    same  BOOLEAN NOT NULL,
    model TEXT,
    at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (a, b)
);
-- Yearly (or point-in-time) report totals from official and survey sources: counts, not rows. Loaded from
-- dixie/data/reference_counts.json by `dixie refcounts`, so every figure is reviewable in git.
CREATE TABLE IF NOT EXISTS reference_counts (
    source       TEXT NOT NULL,
    year         INTEGER NOT NULL,
    count        INTEGER NOT NULL,
    scope        TEXT NOT NULL DEFAULT '',
    kind         TEXT NOT NULL,
    url          TEXT,
    note         TEXT NOT NULL DEFAULT '',
    retrieved_at DATE,
    PRIMARY KEY (source, year, kind, scope)
);
-- Thumbs up/down on a chat answer from the web Chat page (+1 / -1), one per assistant message.
CREATE TABLE IF NOT EXISTS message_feedback (
    message_id INTEGER PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
    value      SMALLINT NOT NULL CHECK (value IN (-1, 1)),
    at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ── feature modules (formerly created lazily by each module's ensure_tables) ──

CREATE TABLE IF NOT EXISTS rss_feeds (
                id SERIAL PRIMARY KEY, url TEXT UNIQUE NOT NULL, title TEXT NOT NULL, site TEXT,
                folder TEXT NOT NULL DEFAULT '', every_minutes INTEGER NOT NULL DEFAULT 60,
                enabled BOOLEAN NOT NULL DEFAULT true, auto_collection TEXT,
                etag TEXT, modified TEXT, last_checked TIMESTAMPTZ, last_new INTEGER, last_error TEXT,
                created_at TIMESTAMPTZ NOT NULL DEFAULT now());
            CREATE TABLE IF NOT EXISTS rss_items (
                id SERIAL PRIMARY KEY, feed_id INTEGER NOT NULL REFERENCES rss_feeds(id) ON DELETE CASCADE,
                guid TEXT NOT NULL, title TEXT NOT NULL DEFAULT '', link TEXT, author TEXT,
                published TIMESTAMPTZ, summary TEXT NOT NULL DEFAULT '', content TEXT NOT NULL DEFAULT '',
                read BOOLEAN NOT NULL DEFAULT false, starred BOOLEAN NOT NULL DEFAULT false,
                document_id INTEGER, created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
                UNIQUE (feed_id, guid));
            CREATE INDEX IF NOT EXISTS rss_items_time ON rss_items (coalesce(published, created_at) DESC);
            CREATE INDEX IF NOT EXISTS rss_items_unread ON rss_items (feed_id) WHERE NOT read;

ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS relevance SMALLINT;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS relevance_why TEXT;
            CREATE TABLE IF NOT EXISTS rss_item_entities (
                item_id INTEGER NOT NULL REFERENCES rss_items(id) ON DELETE CASCADE,
                entity_id INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
                PRIMARY KEY (item_id, entity_id));
            CREATE INDEX IF NOT EXISTS rss_item_entities_entity ON rss_item_entities(entity_id);
            CREATE TABLE IF NOT EXISTS news_watch (
                id SERIAL PRIMARY KEY, term TEXT NOT NULL, entity_id INTEGER REFERENCES entities(id) ON DELETE SET NULL,
                created_at TIMESTAMPTZ NOT NULL DEFAULT now(), UNIQUE (term));
            CREATE TABLE IF NOT EXISTS news_watch_hits (
                watch_id INTEGER NOT NULL REFERENCES news_watch(id) ON DELETE CASCADE,
                item_id INTEGER NOT NULL REFERENCES rss_items(id) ON DELETE CASCADE,
                created_at TIMESTAMPTZ NOT NULL DEFAULT now(), PRIMARY KEY (watch_id, item_id));

ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sighting_kind TEXT;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sighting_why TEXT;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sightings_doc INTEGER;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sightings_rows INTEGER;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sightings_text TEXT;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sightings_at TIMESTAMPTZ;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS sightings_error TEXT;
            ALTER TABLE rss_items ADD COLUMN IF NOT EXISTS resolved_link TEXT;

CREATE TABLE IF NOT EXISTS feeds (
                id SERIAL PRIMARY KEY, name TEXT UNIQUE NOT NULL, url TEXT NOT NULL, collection TEXT NOT NULL,
                match TEXT, follow TEXT, every_hours REAL NOT NULL DEFAULT 24, enabled BOOLEAN NOT NULL DEFAULT true,
                last_checked TIMESTAMPTZ, last_new INTEGER, last_error TEXT, last_report TEXT,
                created_at TIMESTAMPTZ NOT NULL DEFAULT now());
            CREATE TABLE IF NOT EXISTS feed_links (
                feed_id INTEGER NOT NULL REFERENCES feeds(id) ON DELETE CASCADE, url TEXT NOT NULL,
                first_seen TIMESTAMPTZ NOT NULL DEFAULT now(), status TEXT NOT NULL,
                PRIMARY KEY (feed_id, url));

CREATE TABLE IF NOT EXISTS claim_threads (
                id SERIAL PRIMARY KEY,
                title TEXT NOT NULL,
                method TEXT NOT NULL DEFAULT '',
                n_claims INTEGER NOT NULL DEFAULT 0,
                n_sources INTEGER NOT NULL DEFAULT 0,
                n_asserts INTEGER NOT NULL DEFAULT 0,
                n_disputes INTEGER NOT NULL DEFAULT 0,
                earliest_year INTEGER,
                created_at TIMESTAMPTZ NOT NULL DEFAULT now());
            CREATE TABLE IF NOT EXISTS claim_thread_members (
                thread_id INTEGER NOT NULL REFERENCES claim_threads(id) ON DELETE CASCADE,
                entity_id INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
                PRIMARY KEY (thread_id, entity_id));
            CREATE INDEX IF NOT EXISTS claim_thread_members_entity ON claim_thread_members(entity_id);

CREATE TABLE IF NOT EXISTS disputes (
                id SERIAL PRIMARY KEY,
                kind TEXT NOT NULL,
                title TEXT NOT NULL,
                unit_key TEXT NOT NULL UNIQUE,
                thread_id INTEGER,
                event_id INTEGER,
                community_cid INTEGER,
                community TEXT,
                n_positions INTEGER NOT NULL DEFAULT 0,
                n_sources INTEGER NOT NULL DEFAULT 0,
                first_year INTEGER,
                last_year INTEGER,
                live BOOLEAN NOT NULL DEFAULT false,
                activity REAL NOT NULL DEFAULT 0,
                summarised BOOLEAN NOT NULL DEFAULT false,
                created_at TIMESTAMPTZ NOT NULL DEFAULT now());
            CREATE TABLE IF NOT EXISTS dispute_positions (
                id SERIAL PRIMARY KEY,
                dispute_id INTEGER NOT NULL REFERENCES disputes(id) ON DELETE CASCADE,
                idx INTEGER NOT NULL,
                stance TEXT NOT NULL,
                label TEXT NOT NULL,
                claim_ids INTEGER[] NOT NULL DEFAULT '{}',
                thread_id INTEGER,
                n_sources INTEGER NOT NULL DEFAULT 0,
                independent INTEGER,
                first_year INTEGER,
                last_year INTEGER,
                summary JSONB NOT NULL DEFAULT '[]'::jsonb,
                dropped JSONB NOT NULL DEFAULT '[]'::jsonb);
            CREATE TABLE IF NOT EXISTS dispute_assertions (
                id SERIAL PRIMARY KEY,
                dispute_id INTEGER NOT NULL REFERENCES disputes(id) ON DELETE CASCADE,
                position_id INTEGER NOT NULL REFERENCES dispute_positions(id) ON DELETE CASCADE,
                n INTEGER NOT NULL,
                stance TEXT NOT NULL,
                rel TEXT,
                actor_id INTEGER,
                actor TEXT,
                actor_type TEXT,
                document_id INTEGER,
                page_idx INTEGER,
                title TEXT,
                author TEXT,
                collection TEXT,
                quote TEXT NOT NULL DEFAULT '',
                year INTEGER,
                date_basis TEXT);
            CREATE INDEX IF NOT EXISTS dispute_positions_dispute ON dispute_positions(dispute_id);
            CREATE INDEX IF NOT EXISTS dispute_assertions_dispute ON dispute_assertions(dispute_id);

CREATE TABLE IF NOT EXISTS flap_runs (
    id SERIAL PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL DEFAULT now(), params JSONB NOT NULL DEFAULT '{}',
    n_points INTEGER NOT NULL, n_flaps INTEGER NOT NULL, seconds REAL, notes JSONB NOT NULL DEFAULT '{}');
CREATE TABLE IF NOT EXISTS flaps (
    id SERIAL PRIMARY KEY, run_id INTEGER NOT NULL REFERENCES flap_runs(id) ON DELETE CASCADE,
    name TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '', named_by TEXT NOT NULL DEFAULT '',
    start_date TEXT NOT NULL, end_date TEXT NOT NULL, days INTEGER NOT NULL,
    lat DOUBLE PRECISION, lon DOUBLE PRECISION, radius_km REAL, place TEXT NOT NULL DEFAULT '',
    country TEXT, n_reports INTEGER NOT NULL, n_incidents INTEGER NOT NULL, n_documents INTEGER NOT NULL,
    n_sources INTEGER NOT NULL, kind TEXT NOT NULL, expected REAL, ratio REAL, p REAL, source_wide REAL,
    stats JSONB NOT NULL DEFAULT '{}', created_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS flap_reports (
    flap_id INTEGER NOT NULL REFERENCES flaps(id) ON DELETE CASCADE,
    sighting_id INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    typicality REAL NOT NULL DEFAULT 0, PRIMARY KEY (flap_id, sighting_id));
CREATE INDEX IF NOT EXISTS flap_reports_sighting ON flap_reports(sighting_id);

CREATE TABLE IF NOT EXISTS report_family_runs (
    id SERIAL PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL DEFAULT now(), params JSONB NOT NULL DEFAULT '{}',
    k INTEGER NOT NULL, silhouette REAL, n_rows INTEGER NOT NULL, n_clustered INTEGER NOT NULL,
    seconds REAL, notes JSONB NOT NULL DEFAULT '{}');
CREATE TABLE IF NOT EXISTS report_families (
    id SERIAL PRIMARY KEY, run_id INTEGER NOT NULL REFERENCES report_family_runs(id) ON DELETE CASCADE,
    idx INTEGER NOT NULL, name TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '',
    named_by TEXT NOT NULL DEFAULT '', size INTEGER NOT NULL, top_terms JSONB NOT NULL DEFAULT '[]',
    stats JSONB NOT NULL DEFAULT '{}', x REAL, y REAL, method JSONB NOT NULL DEFAULT '{}',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS sighting_family (
    sighting_id INTEGER PRIMARY KEY REFERENCES sightings(id) ON DELETE CASCADE,
    family_id INTEGER NOT NULL REFERENCES report_families(id) ON DELETE CASCADE,
    distance REAL NOT NULL, typicality REAL NOT NULL, outlier BOOLEAN NOT NULL DEFAULT false,
    resembles_explained BOOLEAN NOT NULL DEFAULT false);
CREATE INDEX IF NOT EXISTS sighting_family_fam ON sighting_family(family_id);
CREATE TABLE IF NOT EXISTS report_family_groups (
    id SERIAL PRIMARY KEY, run_id INTEGER NOT NULL REFERENCES report_family_runs(id) ON DELETE CASCADE,
    idx INTEGER NOT NULL, name TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '',
    named_by TEXT NOT NULL DEFAULT '', size INTEGER NOT NULL DEFAULT 0);
ALTER TABLE report_families ADD COLUMN IF NOT EXISTS group_idx INTEGER;
ALTER TABLE report_families ADD COLUMN IF NOT EXISTS stability REAL;
ALTER TABLE sighting_family ADD COLUMN IF NOT EXISTS assigned_later BOOLEAN NOT NULL DEFAULT false;
CREATE TABLE IF NOT EXISTS sighting_family_neighbors (
    sighting_id INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    neighbor_id INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    rank INTEGER NOT NULL, sim REAL NOT NULL, PRIMARY KEY (sighting_id, rank));

CREATE TABLE IF NOT EXISTS graph_community_runs (
                id SERIAL PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
                method TEXT NOT NULL, params JSONB NOT NULL DEFAULT '{}'::jsonb, modularity REAL, stability REAL,
                n_nodes INTEGER, n_edges INTEGER, excluded JSONB NOT NULL DEFAULT '[]'::jsonb, runtime_s REAL);
            CREATE TABLE IF NOT EXISTS graph_communities (
                run_id INTEGER NOT NULL REFERENCES graph_community_runs(id) ON DELETE CASCADE,
                cid INTEGER NOT NULL, name TEXT, summary TEXT, size INTEGER NOT NULL,
                top_members JSONB NOT NULL DEFAULT '[]'::jsonb, key_docs JSONB NOT NULL DEFAULT '[]'::jsonb,
                links JSONB NOT NULL DEFAULT '[]'::jsonb, stability REAL, PRIMARY KEY (run_id, cid));
            CREATE TABLE IF NOT EXISTS entity_community (
                run_id INTEGER NOT NULL REFERENCES graph_community_runs(id) ON DELETE CASCADE,
                entity_id INTEGER NOT NULL REFERENCES entities(id) ON DELETE CASCADE,
                cid INTEGER NOT NULL, role TEXT NOT NULL, strength REAL, participation REAL, betweenness REAL,
                bridges JSONB NOT NULL DEFAULT '[]'::jsonb, PRIMARY KEY (run_id, entity_id));
            CREATE INDEX IF NOT EXISTS entity_community_entity ON entity_community(entity_id);

CREATE TABLE IF NOT EXISTS resemblance_runs (
    id SERIAL PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL DEFAULT now(), model_version TEXT NOT NULL,
    params JSONB NOT NULL DEFAULT '{}'::jsonb, metrics JSONB NOT NULL DEFAULT '{}'::jsonb,
    importances JSONB NOT NULL DEFAULT '{}'::jsonb, n_train INTEGER NOT NULL DEFAULT 0, seconds REAL);
CREATE TABLE IF NOT EXISTS resemblance_scores (
    sighting_id INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    kind TEXT NOT NULL,                       -- resembles | mislabel
    run_id INTEGER REFERENCES resemblance_runs(id) ON DELETE CASCADE,
    family TEXT NOT NULL, p REAL NOT NULL, p_unexplained REAL, stated TEXT, model_version TEXT NOT NULL,
    top_features JSONB NOT NULL DEFAULT '[]'::jsonb, neighbours JSONB NOT NULL DEFAULT '[]'::jsonb,
    PRIMARY KEY (sighting_id, kind));
CREATE INDEX IF NOT EXISTS resemblance_scores_rank ON resemblance_scores(kind, p DESC);

CREATE TABLE IF NOT EXISTS retell_edges (
  id SERIAL PRIMARY KEY,
  event_id INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
  from_doc INTEGER NOT NULL,
  to_doc INTEGER NOT NULL,
  kind TEXT NOT NULL,                -- 'shared wording' | 'cites'
  directed BOOLEAN NOT NULL,         -- false: same date or unknown dates, direction not known
  words INTEGER,                     -- length of the longest shared run, in words
  score REAL,                        -- share of the shorter passage's 5-word shingles found in the other
  passage_from TEXT, passage_to TEXT,
  from_page INTEGER, to_page INTEGER,
  how TEXT NOT NULL DEFAULT '',
  built_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE INDEX IF NOT EXISTS retell_edges_event ON retell_edges(event_id);
CREATE TABLE IF NOT EXISTS incident_independence (
  event_id INTEGER PRIMARY KEY REFERENCES events(id) ON DELETE CASCADE,
  n_documents INTEGER NOT NULL,
  n_independent INTEGER NOT NULL,
  echo REAL NOT NULL,
  earliest_doc INTEGER, earliest_year INTEGER,
  groups JSONB NOT NULL DEFAULT '[]',
  built_at TIMESTAMPTZ NOT NULL DEFAULT now());

CREATE TABLE IF NOT EXISTS graph_reviews (a INTEGER NOT NULL, b INTEGER NOT NULL, same BOOLEAN NOT NULL, at TIMESTAMPTZ NOT NULL DEFAULT now(), PRIMARY KEY (a, b));

CREATE TABLE IF NOT EXISTS import_claims (sha256 TEXT PRIMARY KEY, claimed_at TIMESTAMPTZ NOT NULL DEFAULT now());

ALTER TABLE import_claims ADD COLUMN IF NOT EXISTS host TEXT, ADD COLUMN IF NOT EXISTS pid INTEGER;
