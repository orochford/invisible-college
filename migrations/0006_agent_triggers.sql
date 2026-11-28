-- 0006 agent triggers: run an agent on a schedule or when something happens (as ARTEX's agent triggers).
-- The Go server evaluates them (internal/web/triggers.go) and queues jobs of kind agent.run; the Python job
-- runner runs the agent's turn into a conversation (dixie/jobs_runner.py).
CREATE TABLE IF NOT EXISTS agent_triggers (
    id SERIAL PRIMARY KEY,
    agent_id INTEGER NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT true,
    kind TEXT NOT NULL CHECK (kind IN ('schedule', 'event')),
    every_minutes INTEGER,                 -- schedule: every N minutes, or
    at_time TEXT,                          -- schedule: daily at HH:MM (server time, UTC)
    event TEXT,                            -- event: document | sighting | news_relevant | news_sighting | watch_hit | job_done | job_failed
    filter JSONB NOT NULL DEFAULT '{}'::jsonb,   -- {collection: name, job_kind: k, min_relevance: n}
    message TEXT NOT NULL DEFAULT '',      -- what the agent is told; {events}, {count}, {trigger} are filled in
    conversation_mode TEXT NOT NULL DEFAULT 'thread' CHECK (conversation_mode IN ('thread', 'new')),
    conversation_id INTEGER REFERENCES conversations(id) ON DELETE SET NULL,
    run_mode TEXT NOT NULL DEFAULT 'serial' CHECK (run_mode IN ('serial', 'parallel')),
    merge_seconds INTEGER NOT NULL DEFAULT 120,  -- events arriving within this window go into one run
    max_runs_per_day INTEGER NOT NULL DEFAULT 12,
    allow_approval_tools BOOLEAN NOT NULL DEFAULT false,  -- tools that normally ask first: refused unless set
    watermark BIGINT,                      -- event: highest source id already handled
    pending_since TIMESTAMPTZ,             -- event: first unhandled event seen (merge window start)
    last_run_at TIMESTAMPTZ,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS agent_triggers_agent ON agent_triggers (agent_id);
CREATE INDEX IF NOT EXISTS jobs_agent_run_trigger ON jobs (((args->>'trigger_id')::int), created_at DESC)
    WHERE kind = 'agent.run';
