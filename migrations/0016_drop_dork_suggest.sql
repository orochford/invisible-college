-- 0016 the dork_suggest tool (Exploit-DB GHDB queries) is gone: its data's redistribution terms were not
-- confirmed before the repository went public. Drop it from every agent's tool list.
UPDATE agents SET tools = array_remove(tools, 'dork_suggest') WHERE 'dork_suggest' = ANY(tools);
