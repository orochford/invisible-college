-- 0002 jobs: a durable queue shared by the Go server and the Python worker.
-- An executor claims work with
--   UPDATE jobs SET status='running', locked_by=$me, locked_until=now()+interval '2 minutes', started_at=now(),
--          attempts=attempts+1
--    WHERE id = (SELECT id FROM jobs WHERE status='queued' AND kind = ANY($kinds) AND run_after <= now()
--                ORDER BY priority, id FOR UPDATE SKIP LOCKED LIMIT 1) RETURNING *;
-- keeps locked_until moving while it works (heartbeat), and finishes with status done|failed.
-- NOTIFY dixie_jobs wakes idle executors; a reaper requeues running jobs whose lock expired.
CREATE TABLE IF NOT EXISTS jobs (
    id BIGSERIAL PRIMARY KEY,
    kind TEXT NOT NULL,
    args JSONB NOT NULL DEFAULT '{}'::jsonb,
    status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'done', 'failed', 'cancelled')),
    priority INTEGER NOT NULL DEFAULT 100,
    run_after TIMESTAMPTZ NOT NULL DEFAULT now(),
    attempts INTEGER NOT NULL DEFAULT 0,
    max_attempts INTEGER NOT NULL DEFAULT 3,
    locked_by TEXT,
    locked_until TIMESTAMPTZ,
    cancel_requested BOOLEAN NOT NULL DEFAULT false,
    progress JSONB NOT NULL DEFAULT '{}'::jsonb,
    result JSONB,
    error TEXT,
    created_by TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at TIMESTAMPTZ,
    finished_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS jobs_ready ON jobs (priority, id) WHERE status = 'queued';
CREATE INDEX IF NOT EXISTS jobs_running ON jobs (locked_until) WHERE status = 'running';
CREATE INDEX IF NOT EXISTS jobs_kind_created ON jobs (kind, created_at DESC);
