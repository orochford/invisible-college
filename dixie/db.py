from __future__ import annotations

import asyncpg
from pgvector.asyncpg import register_vector

from .config import settings

SCHEMA = """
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
    embedding   vector({dim})
);

CREATE TABLE IF NOT EXISTS model_aliases (
    alias       TEXT PRIMARY KEY,
    model       TEXT NOT NULL,
    api_base    TEXT,
    description TEXT NOT NULL DEFAULT ''
);

ALTER TABLE agents ADD COLUMN IF NOT EXISTS tools TEXT[];
ALTER TABLE model_aliases ADD COLUMN IF NOT EXISTS tool_mode TEXT NOT NULL DEFAULT 'native';
ALTER TABLE documents ADD COLUMN IF NOT EXISTS tags TEXT[] NOT NULL DEFAULT '{{}}';
ALTER TABLE documents ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT now();
ALTER TABLE documents ADD COLUMN IF NOT EXISTS created_by TEXT;
CREATE INDEX IF NOT EXISTS documents_tags_gin ON documents USING gin (tags);

CREATE TABLE IF NOT EXISTS integrations (
    name          TEXT PRIMARY KEY,
    description   TEXT NOT NULL DEFAULT '',
    base_url      TEXT NOT NULL,
    auth_header   TEXT NOT NULL DEFAULT 'Authorization',
    auth_template TEXT NOT NULL DEFAULT 'Bearer {{secret}}',
    secret_name   TEXT,
    approval      TEXT NOT NULL DEFAULT 'writes',   -- always | writes | never
    docs_document_id INTEGER REFERENCES documents(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE documents ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'text';
ALTER TABLE documents ADD COLUMN IF NOT EXISTS author TEXT;
ALTER TABLE documents ADD COLUMN IF NOT EXISTS published TEXT;
ALTER TABLE documents ADD COLUMN IF NOT EXISTS url TEXT;
ALTER TABLE documents ADD COLUMN IF NOT EXISTS meta JSONB NOT NULL DEFAULT '{{}}';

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
    tags         TEXT[] NOT NULL DEFAULT '{{}}',
    created_by   TEXT NOT NULL DEFAULT 'you',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    embedding    vector({dim})
);
ALTER TABLE annotations ADD COLUMN IF NOT EXISTS embedding vector({dim});
CREATE INDEX IF NOT EXISTS annotations_doc ON annotations(document_id, page_idx);
CREATE INDEX IF NOT EXISTS annotations_tags_gin ON annotations USING gin (tags);

CREATE TABLE IF NOT EXISTS entities (
    id          SERIAL PRIMARY KEY,
    name        TEXT NOT NULL,
    type        TEXT NOT NULL DEFAULT 'concept',
    aliases     TEXT[] NOT NULL DEFAULT '{{}}',
    description TEXT NOT NULL DEFAULT '',
    attrs       JSONB NOT NULL DEFAULT '{{}}',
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
    settings    JSONB NOT NULL DEFAULT '{{}}',      -- import defaults: graph, ocr, vision, transcribe, copy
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
    sensors       TEXT[] NOT NULL DEFAULT '{{}}',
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
    data        JSONB NOT NULL DEFAULT '{{}}'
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
"""


class Database:
    def __init__(self, dsn: str | None = None) -> None:
        self.dsn = dsn or settings.database_url
        self.pool: asyncpg.Pool | None = None

    async def connect(self) -> None:
        # Create the schema on a plain connection first so that every pooled
        # connection can register the vector codec in its init hook.
        conn = await asyncpg.connect(self.dsn)
        try:
            await self._reconcile_embedding_dim(conn)
            await self._ensure_schema(conn)
        finally:
            await conn.close()
        self.pool = await asyncpg.create_pool(self.dsn, min_size=1, max_size=10, init=register_vector)

    @staticmethod
    async def _ensure_schema(conn: asyncpg.Connection) -> None:
        """Run the schema script only when it changed since the last run on this database.

        The script's ALTER TABLE ... IF NOT EXISTS statements take an exclusive lock even when they change
        nothing, so running it on every start deadlocked with long imports writing to the same tables. A hash of
        the script is kept in dixie_schema; an advisory lock keeps two starting processes from running it at once.
        """
        import hashlib
        script = SCHEMA.format(dim=settings.dixie_embedding_dim)
        digest = hashlib.sha256(script.encode()).hexdigest()
        await conn.execute("CREATE TABLE IF NOT EXISTS dixie_schema (id INT PRIMARY KEY DEFAULT 1, hash TEXT NOT NULL, "
                           "applied_at TIMESTAMPTZ NOT NULL DEFAULT now())")
        if await conn.fetchval("SELECT hash FROM dixie_schema WHERE id=1") == digest:
            return
        await conn.execute("SELECT pg_advisory_lock(865201)")
        try:
            if await conn.fetchval("SELECT hash FROM dixie_schema WHERE id=1") != digest:
                await conn.execute(script)
                await conn.execute("INSERT INTO dixie_schema(id, hash) VALUES(1, $1) ON CONFLICT (id) DO UPDATE "
                                   "SET hash=EXCLUDED.hash, applied_at=now()", digest)
        finally:
            await conn.execute("SELECT pg_advisory_unlock(865201)")

    @staticmethod
    async def _reconcile_embedding_dim(conn: asyncpg.Connection) -> None:
        """If DIXIE_EMBEDDING_DIM changed, recreate chunks when empty; refuse when it holds data."""
        want = settings.dixie_embedding_dim
        for table in ("chunks", "annotations"):
            current = await conn.fetchval(
                f"SELECT atttypmod FROM pg_attribute WHERE attrelid = to_regclass('{table}') AND attname = 'embedding'"
            )
            if current is None or current == want:
                continue
            if await conn.fetchval(f"SELECT count(*) FROM {table} WHERE embedding IS NOT NULL"):
                raise RuntimeError(
                    f"{table}.embedding is vector({current}) but DIXIE_EMBEDDING_DIM={want}. "
                    f"Clear the {table} (delete documents in the Knowledge tab) and re-ingest."
                )
            if table == "chunks":
                await conn.execute("DROP TABLE chunks")
            else:
                await conn.execute(f"ALTER TABLE annotations DROP COLUMN embedding")

    async def close(self) -> None:
        if self.pool:
            await self.pool.close()
            self.pool = None

    def acquire(self):
        assert self.pool is not None, "Database.connect() has not been called"
        return self.pool.acquire()
