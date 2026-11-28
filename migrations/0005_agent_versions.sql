-- Agent version history: every save from System > Agents keeps the agent as it was before, so a change can be
-- viewed, compared with the current agent and loaded back into the editor. Deleting an agent drops its history.
CREATE TABLE IF NOT EXISTS agent_versions (
    id            BIGSERIAL PRIMARY KEY,
    agent_id      INTEGER REFERENCES agents(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,
    model         TEXT,
    system_prompt TEXT NOT NULL DEFAULT '',
    temperature   REAL NOT NULL DEFAULT 0.7,
    use_rag       BOOLEAN NOT NULL DEFAULT TRUE,
    tools         TEXT[],
    note          TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS agent_versions_agent ON agent_versions(agent_id, id DESC);
