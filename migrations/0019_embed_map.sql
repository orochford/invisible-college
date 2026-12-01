-- 0019 the embedding map (/map): a 3-D layout of the chunks' embeddings, made by the embed-map analysis
-- (internal/embedmap). One row per run in embed_map_runs, with the embedding model the vectors were made with (a
-- run never mixes models, and the page refuses to place a query made with another one); one row per chunk in
-- embed_map_points. No foreign key to chunks, so deleting documents stays fast: the page joins chunks and skips
-- points whose chunk is gone. The job keeps only the newest run.
CREATE TABLE IF NOT EXISTS embed_map_runs (
    id         SERIAL PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    model      TEXT NOT NULL,
    dims       INTEGER NOT NULL,
    method     JSONB NOT NULL DEFAULT '{}'::jsonb,
    n_points   INTEGER NOT NULL DEFAULT 0,
    n_total    INTEGER NOT NULL DEFAULT 0,
    seconds    REAL
);
CREATE TABLE IF NOT EXISTS embed_map_points (
    run_id      INTEGER NOT NULL REFERENCES embed_map_runs(id) ON DELETE CASCADE,
    chunk_id    INTEGER NOT NULL,
    document_id INTEGER NOT NULL,
    x           REAL NOT NULL,
    y           REAL NOT NULL,
    z           REAL NOT NULL,
    PRIMARY KEY (run_id, chunk_id)
);
