-- 0012 hidden agents: an installed app shows only its research area's own agents. The generic agents an older
-- version seeded (dixie, researcher, coder, grunt, osint, analyst, admin) are hidden, not deleted, so their
-- conversations and versions stay; System → Agents can show them again.
ALTER TABLE agents ADD COLUMN IF NOT EXISTS archived BOOLEAN NOT NULL DEFAULT false;
