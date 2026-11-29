package sourcecheck

import (
	"context"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The package's tables are not in migrations/: the Python host creates them on first use
// (DixieHost.ensure_schema: metadata.create_all, the append-only trigger, the three default policies), and so does
// EnsureSchema, with the DDL SQLAlchemy emits for that metadata. Both are idempotent, so either side may go first.
const schemaDDL = `
CREATE TABLE IF NOT EXISTS page_captures (
	id BIGSERIAL NOT NULL, url TEXT NOT NULL, canonical_url TEXT NOT NULL, final_url TEXT, host TEXT,
	method VARCHAR(20) NOT NULL, status INTEGER, fetched_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
	page_title TEXT, body_text TEXT, full_text TEXT, body_hash VARCHAR(64), html_hash VARCHAR(64),
	chars INTEGER DEFAULT '0' NOT NULL, quality VARCHAR(24) NOT NULL, extractor VARCHAR(24), extractor_version VARCHAR(24),
	error TEXT, retryable BOOLEAN DEFAULT false NOT NULL, cost_ms INTEGER DEFAULT '0' NOT NULL, regions JSON, run_id BIGINT,
	PRIMARY KEY (id));
CREATE INDEX IF NOT EXISTS ix_page_captures_canonical_url ON page_captures (canonical_url);
CREATE TABLE IF NOT EXISTS source_check_calls (
	id BIGSERIAL NOT NULL, run_id BIGINT, check_id BIGINT, claim_hash VARCHAR(64), tier VARCHAR(8) NOT NULL, model_alias TEXT,
	prompt_version VARCHAR(24), prompt_hash VARCHAR(64), input_tokens INTEGER, output_tokens INTEGER, cost_usd NUMERIC(12, 6),
	latency_ms INTEGER, response_hash VARCHAR(64), response JSON, quote_in_body BOOLEAN,
	created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, PRIMARY KEY (id));
CREATE INDEX IF NOT EXISTS ix_source_check_calls_run_id ON source_check_calls (run_id);
CREATE TABLE IF NOT EXISTS source_check_events (
	id BIGSERIAL NOT NULL, run_id BIGINT NOT NULL, check_id BIGINT, kind VARCHAR(32) NOT NULL, actor TEXT, actor_kind VARCHAR(12),
	at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, note TEXT, payload JSON, PRIMARY KEY (id));
CREATE INDEX IF NOT EXISTS ix_source_check_events_run_id ON source_check_events (run_id);
CREATE TABLE IF NOT EXISTS source_check_policies (
	id BIGSERIAL NOT NULL, name TEXT NOT NULL, definition JSON NOT NULL, created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
	created_by TEXT, PRIMARY KEY (id));
CREATE INDEX IF NOT EXISTS ix_source_check_policies_name ON source_check_policies (name);
CREATE TABLE IF NOT EXISTS source_check_runs (
	id BIGSERIAL NOT NULL, site TEXT NOT NULL, caller TEXT NOT NULL, document_ref TEXT NOT NULL, document_hash VARCHAR(64),
	triggered_by TEXT, trigger_kind VARCHAR(24) NOT NULL, started_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL,
	finished_at TIMESTAMP WITH TIME ZONE, policy JSON, budget JSON, counts JSON, verdict VARCHAR(24), versions JSON,
	skipped JSON, config_hash VARCHAR(64), schema_version VARCHAR(8), PRIMARY KEY (id));
CREATE TABLE IF NOT EXISTS source_checks (
	id BIGSERIAL NOT NULL, run_id BIGINT NOT NULL, ref TEXT NOT NULL, url TEXT NOT NULL, canonical_url TEXT, article_id TEXT,
	claim_hash VARCHAR(64), claim_text TEXT, printed_title TEXT, quote TEXT, capture_id BIGINT, verdict VARCHAR(24) NOT NULL,
	findings JSON, versions_hash VARCHAR(64), created_at TIMESTAMP WITH TIME ZONE DEFAULT now() NOT NULL, PRIMARY KEY (id));
CREATE INDEX IF NOT EXISTS ix_source_checks_run_id ON source_checks (run_id);
CREATE INDEX IF NOT EXISTS ix_source_checks_canonical_url ON source_checks (canonical_url);
CREATE INDEX IF NOT EXISTS ix_source_checks_claim_hash ON source_checks (claim_hash);
CREATE OR REPLACE FUNCTION sourcecheck_refuse_change() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'source check tables are append-only (%.%)', TG_TABLE_NAME, TG_OP;
END;
$$ LANGUAGE plpgsql;
`

// AppendOnlyTables refuse UPDATE and DELETE.
var AppendOnlyTables = []string{"page_captures", "source_check_runs", "source_checks", "source_check_calls", "source_check_events"}

var defaultPolicyDefs = []struct{ Name, Def string }{
	{"customer_report_strict", `{"hold_on": ["contradicted", "unsupported", "unreachable"], "unchecked_holds": true, "allow_open_web": false}`},
	{"interactive_advisory", `{"hold_on": ["contradicted"], "unchecked_holds": false, "allow_open_web": false}`},
	{"open_web_research", `{"hold_on": ["contradicted", "unsupported"], "unchecked_holds": false, "allow_open_web": true}`},
}

var (
	schemaMu    sync.Mutex
	schemaReady = map[*pgxpool.Pool]bool{}
)

// EnsureSchema is DixieHost.ensure_schema: the tables, the append-only trigger and the default policies, once per
// pool.
func EnsureSchema(ctx context.Context, pool *pgxpool.Pool) error {
	schemaMu.Lock()
	defer schemaMu.Unlock()
	if schemaReady[pool] {
		return nil
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// one creator at a time (the Python host and other Go processes may race on a new database)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(7313500101)"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, schemaDDL); err != nil {
		return err
	}
	for _, t := range AppendOnlyTables {
		if _, err := tx.Exec(ctx, "DROP TRIGGER IF EXISTS "+t+"_append_only ON "+t); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "CREATE TRIGGER "+t+"_append_only BEFORE UPDATE OR DELETE ON "+t+
			" FOR EACH ROW EXECUTE FUNCTION sourcecheck_refuse_change()"); err != nil {
			return err
		}
	}
	for _, p := range defaultPolicyDefs {
		if _, err := tx.Exec(ctx, "INSERT INTO source_check_policies (name, definition, created_by) "+
			"SELECT CAST($1 AS text), CAST($2 AS json), 'dixie' "+
			"WHERE NOT EXISTS (SELECT 1 FROM source_check_policies WHERE name = CAST($1 AS text))", p.Name, p.Def); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	schemaReady[pool] = true
	return nil
}
