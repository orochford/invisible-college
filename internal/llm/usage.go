package llm

import (
	"context"
	"log"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// UsageRecord is one llm_usage row (usage.UsageRecord).
type UsageRecord struct {
	Model            string
	Kind             string
	Agent            string // "" = NULL
	TaskID           int    // 0 = NULL
	PromptTokens     int
	CompletionTokens int
	ReasoningTokens  int
	LatencyMS        int
	OK               bool
	Estimated        bool     // token counts approximated (no usage returned)
	CostUSD          *float64 // set by the recorder from alias prices; nil when the model has none
}

// Recorder stores usage records. Record must not block for long; errors are logged, never returned to callers.
type Recorder interface {
	RecordUsage(ctx context.Context, rec *UsageRecord) error
}

// Execer is what PGRecorder needs (*pgxpool.Pool, *pgx.Conn).
type Execer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// PGRecorder writes llm_usage rows. The cost comes from the prices on the model's alias, USD per 1M tokens:
// (prompt*price_in + completion*price_out)/1e6, with a missing price counted as 0. As in usage.load_prices, the
// prices are looked up by model string, so a raw model string costs the same as an alias for it; if several
// priced aliases share a model, the last alias in name order wins. Prices are read at insert time, so edits apply
// at once (Python loaded them once at startup).
type PGRecorder struct{ DB Execer }

const insertUsageSQL = `INSERT INTO llm_usage(model,kind,agent,task_id,prompt_tokens,completion_tokens,reasoning_tokens,
latency_ms,ok,estimated,cost_usd)
VALUES($1,$2,$3,$4,$5::int,$6::int,$7,$8,$9,$10,
 (SELECT ($5::int*coalesce(price_in,0) + $6::int*coalesce(price_out,0)) / 1000000.0 FROM model_aliases
  WHERE model=$1 AND (price_in IS NOT NULL OR price_out IS NOT NULL) ORDER BY alias DESC LIMIT 1))
RETURNING cost_usd`

func (p PGRecorder) RecordUsage(ctx context.Context, r *UsageRecord) error {
	var agent *string
	var task *int
	if r.Agent != "" {
		agent = &r.Agent
	}
	if r.TaskID != 0 {
		task = &r.TaskID
	}
	return p.DB.QueryRow(ctx, insertUsageSQL, r.Model, r.Kind, agent, task, r.PromptTokens, r.CompletionTokens,
		r.ReasoningTokens, r.LatencyMS, r.OK, r.Estimated).Scan(&r.CostUSD)
}

// EstimateTokens approximates a token count from text, as usage.estimate_tokens: max(1, chars/4).
func EstimateTokens(text string) int {
	n := utf8.RuneCountInString(text) / 4
	if n < 1 {
		return 1
	}
	return n
}

var warnOnce sync.Once

func (c *Client) record(ctx context.Context, ref ModelRef, meta Meta, defaultKind string, started time.Time, u Usage, ok bool) {
	kind := meta.Kind
	if kind == "" {
		kind = defaultKind
	}
	rec := &UsageRecord{Model: ref.Model, Kind: kind, Agent: meta.Agent, TaskID: meta.TaskID,
		PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, ReasoningTokens: u.ReasoningTokens,
		LatencyMS: int(time.Since(started).Milliseconds()), OK: ok, Estimated: u.Estimated}
	if c.Recorder == nil {
		warnOnce.Do(func() {
			log.Printf("llm: model calls are not being recorded (no usage recorder): set Client.Recorder")
		})
		return
	}
	// The caller's context may already be cancelled (that may be why the call failed); record anyway.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := c.Recorder.RecordUsage(rctx, rec); err != nil {
		log.Printf("llm: recording usage failed: %v", err)
	}
}
