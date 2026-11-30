package llm

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestResolve(t *testing.T) {
	ctx := context.Background()
	pool := migratedPool(t)
	for _, q := range []string{
		`INSERT INTO model_aliases(alias, model, api_base, tool_mode, price_in, price_out) VALUES
		 ('small', 'huggingface/baseten/zai-org/GLM-5.3-Flash', NULL, 'native', 0.1, 0.4),
		 ('phi', 'openai/phi-4-mini', 'env:PHI_API_BASE', 'json', NULL, NULL),
		 ('fixed', 'openai/qwen', 'http://10.0.0.5:8080/v1', 'native', NULL, NULL)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	ref, err := Resolve(ctx, pool, "Small", "")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Model != "huggingface/baseten/zai-org/GLM-5.3-Flash" || ref.Alias != "small" || ref.APIBase != "" ||
		ref.ToolMode != "native" || *ref.PriceIn != 0.1 || *ref.PriceOut != 0.4 || ref.Label() != "small→huggingface/baseten/zai-org/GLM-5.3-Flash" {
		t.Errorf("small: %+v", ref)
	}

	// env:VAR unset is ModelUnavailable, with Python's message.
	t.Setenv("PHI_API_BASE", "")
	_, err = Resolve(ctx, pool, "phi", "")
	var mu *ModelUnavailableError
	if !errors.As(err, &mu) || !errors.Is(err, ErrModelUnavailable) ||
		err.Error() != "model alias 'phi' needs PHI_API_BASE to be set (endpoint for openai/phi-4-mini)" {
		t.Errorf("unset env: %v", err)
	}
	t.Setenv("PHI_API_BASE", "http://127.0.0.1:8082/v1")
	ref, err = Resolve(ctx, pool, "phi", "")
	if err != nil || ref.APIBase != "http://127.0.0.1:8082/v1" || !ref.JSONMode() || ref.PriceIn != nil {
		t.Errorf("phi: %+v %v", ref, err)
	}
	ref, _ = Resolve(ctx, pool, "fixed", "")
	if ref.APIBase != "http://10.0.0.5:8080/v1" {
		t.Errorf("literal api_base: %+v", ref)
	}

	// Model strings with "/" are never looked up; unknown names and a nil pool pass through; "" is the default.
	ref, _ = Resolve(ctx, pool, "anthropic/claude-opus-5-5", "")
	if ref != Ref("anthropic/claude-opus-5-5") {
		t.Errorf("raw: %+v", ref)
	}
	if ref, _ = Resolve(ctx, pool, "gpt-4o", ""); ref.Model != "gpt-4o" || ref.Alias != "" {
		t.Errorf("unknown alias: %+v", ref)
	}
	if ref, _ = Resolve(ctx, nil, "small", ""); ref.Model != "small" {
		t.Errorf("nil pool: %+v", ref)
	}
	if ref, _ = Resolve(ctx, pool, "", "small"); ref.Alias != "small" {
		t.Errorf("default: %+v", ref)
	}
	if ref, _ = Resolve(ctx, pool, "", "huggingface/zai-org/GLM-5.3"); ref.Model != "huggingface/zai-org/GLM-5.3" {
		t.Errorf("default model string: %+v", ref)
	}
}

type usageRow struct {
	model, kind                   string
	agent                         *string
	task                          *int
	prompt, completion, reasoning int
	latency                       int
	ok, estimated                 bool
	cost                          *float64
}

func usageRows(t *testing.T, pool *pgxpool.Pool) []usageRow {
	rows, err := pool.Query(context.Background(), "SELECT model, kind, agent, task_id, prompt_tokens, completion_tokens, "+
		"reasoning_tokens, latency_ms, ok, estimated, cost_usd FROM llm_usage ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []usageRow
	for rows.Next() {
		var r usageRow
		if err := rows.Scan(&r.model, &r.kind, &r.agent, &r.task, &r.prompt, &r.completion, &r.reasoning, &r.latency,
			&r.ok, &r.estimated, &r.cost); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestUsageRowsAndCosts(t *testing.T) {
	noKeys(t)
	t.Setenv("HF_TOKEN", "hf_x")
	ctx := context.Background()
	pool := migratedPool(t)
	// 'big' and 'big2' share a model; as in usage.load_prices the last priced alias by name wins ('big2').
	// 'cheap' has only an input price (the output price counts as 0).
	if _, err := pool.Exec(ctx, `INSERT INTO model_aliases(alias, model, price_in, price_out) VALUES
		('big', 'huggingface/zai-org/GLM-5.3', 1.0, 3.0),
		('big2', 'huggingface/zai-org/GLM-5.3', 0.6, 2.2),
		('unpriced', 'huggingface/zai-org/GLM-5.3', NULL, NULL),
		('cheap', 'openai/local-x', 0.5, NULL)`); err != nil {
		t.Fatal(err)
	}
	f := newFake(t, sseFile(t, "openai_stream.sse")) // 812 prompt, 64 completion, 21 reasoning
	c := &Client{Recorder: PGRecorder{DB: pool}, HFBase: f.URL}

	big, _ := Resolve(ctx, pool, "big", "")
	if _, err := Collect(c.Stream(ctx, big, []Message{User("q")}, nil, Options{Meta: Meta{Kind: "task", Agent: "curator", TaskID: 12}})); err != nil {
		t.Fatal(err)
	}
	// A raw model string costs the same as its alias.
	if _, err := Collect(c.Stream(ctx, Ref("huggingface/zai-org/GLM-5.3"), []Message{User("q")}, nil, Options{})); err != nil {
		t.Fatal(err)
	}
	cheap := ModelRef{Model: "openai/local-x", APIBase: f.URL}
	if _, err := Collect(c.Stream(ctx, cheap, []Message{User("q")}, nil, Options{Meta: Meta{Kind: "news_score"}})); err != nil {
		t.Fatal(err)
	}
	// No price anywhere: NULL cost.
	if _, err := Collect(c.Stream(ctx, ModelRef{Model: "openai/other", APIBase: f.URL}, []Message{User("q")}, nil, Options{})); err != nil {
		t.Fatal(err)
	}
	// A failed call: ok=false, estimated, zero tokens, cost 0 for a priced model (Python's from_usage(None)).
	bad := newFake(t, jsonReply(503, `{"error":"down"}`))
	c.HFBase = bad.URL
	if _, err := c.Complete(ctx, big, []Message{User("q")}, Options{Meta: Meta{Kind: "dossier"}}); err == nil {
		t.Fatal("503 accepted")
	}

	rows := usageRows(t, pool)
	if len(rows) != 5 {
		t.Fatalf("%d rows", len(rows))
	}
	wantCost := (812*0.6 + 64*2.2) / 1e6
	r := rows[0]
	if r.model != "huggingface/zai-org/GLM-5.3" || r.kind != "task" || r.agent == nil || *r.agent != "curator" ||
		r.task == nil || *r.task != 12 || r.prompt != 812 || r.completion != 64 || r.reasoning != 21 || !r.ok || r.estimated ||
		r.cost == nil || math.Abs(*r.cost-wantCost) > 1e-15 {
		t.Errorf("row 0 %+v cost %v want %v", r, deref(r.cost), wantCost)
	}
	if r := rows[1]; r.kind != "chat" || r.agent != nil || r.task != nil || r.cost == nil || math.Abs(*r.cost-wantCost) > 1e-15 {
		t.Errorf("row 1 %+v", r)
	}
	if r := rows[2]; r.kind != "news_score" || r.cost == nil || math.Abs(*r.cost-812*0.5/1e6) > 1e-15 {
		t.Errorf("row 2 %+v cost %v", r, deref(r.cost))
	}
	if r := rows[3]; r.cost != nil {
		t.Errorf("unpriced model has cost %v", *r.cost)
	}
	if r := rows[4]; r.ok || !r.estimated || r.prompt != 0 || r.kind != "dossier" || r.cost == nil || *r.cost != 0 {
		t.Errorf("failed row %+v", r)
	}

	// The recorder also reports the cost back on the record.
	rec := &UsageRecord{Model: "openai/local-x", Kind: "decide", PromptTokens: 2_000_000, OK: true}
	if err := (PGRecorder{DB: pool}).RecordUsage(ctx, rec); err != nil || rec.CostUSD == nil || *rec.CostUSD != 1.0 {
		t.Errorf("RecordUsage: %v %v", err, deref(rec.CostUSD))
	}
}

func deref(f *float64) any {
	if f == nil {
		return nil
	}
	return *f
}

// role:<name> resolves to the first of the role's aliases that exists; a role alias that is missing says so;
// with none of them, role:chat is the default model.
func TestResolveRole(t *testing.T) {
	ctx := context.Background()
	pool := migratedPool(t)
	if ref, err := Resolve(ctx, pool, "role:chat", "huggingface/zai-org/GLM-5.3"); err != nil || ref.Model != "huggingface/zai-org/GLM-5.3" {
		t.Errorf("no chat alias: %+v %v", ref, err)
	}
	pool.Exec(ctx, `INSERT INTO model_aliases(alias, model, tool_mode) VALUES ('big', 'anthropic/claude-opus-5-5', 'native'),
		('chat', 'anthropic/claude-sonnet-5-5', 'native'), ('decider', 'openai/gpt-4o-mini', 'native')`)
	ref, err := Resolve(ctx, pool, "role:chat", "")
	if err != nil || ref.Model != "anthropic/claude-sonnet-5-5" || ref.Alias != "chat" {
		t.Errorf("role:chat %+v %v", ref, err)
	}
	// extraction falls back to the chat role's alias; decision to decider when jev is not there
	if ref, _ := Resolve(ctx, pool, "role:extraction", ""); ref.Alias != "chat" {
		t.Errorf("role:extraction %+v", ref)
	}
	if ref, _ := Resolve(ctx, pool, "role:decision", ""); ref.Alias != "decider" {
		t.Errorf("role:decision %+v", ref)
	}
	// a role's alias that is not there is a clear error, not a model called "vision"
	if _, err := Resolve(ctx, pool, "vision", ""); !errors.Is(err, ErrModelUnavailable) {
		t.Errorf("missing vision alias: %v", err)
	}
	if _, err := Resolve(ctx, pool, "role:vision", ""); err == nil {
		t.Errorf("role:vision with nothing")
	}
	if _, err := Resolve(ctx, pool, "role:nope", ""); err == nil {
		t.Errorf("unknown role")
	}
}
