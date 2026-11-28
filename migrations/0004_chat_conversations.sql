-- 0004 chat conversations: each conversation can carry its own agent and model (NULL = the current defaults),
-- be pinned to the top of the list, and have side-question threads (parent_id) that use its recent messages as
-- context without being added to it. updated_at moves on every prompt, rename, pin or agent/model change.
ALTER TABLE conversations
    ADD COLUMN IF NOT EXISTS agent_id INTEGER REFERENCES agents(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS model TEXT,
    ADD COLUMN IF NOT EXISTS pinned BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS parent_id INTEGER REFERENCES conversations(id) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS conversations_agent ON conversations(agent_id);
CREATE INDEX IF NOT EXISTS conversations_parent ON conversations(parent_id) WHERE parent_id IS NOT NULL;
