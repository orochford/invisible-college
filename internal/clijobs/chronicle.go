package clijobs

// The `chronicle` command (Go only) and the scheduled job chronicle.cycle: the Chronicle's daily entries, rollups
// and backfill (internal/chronicle).
//
//	chronicle generate [--scope N] [--days N]     build the scope's last N days now (the page's "Generate now")
//	chronicle backfill [--scope N] [--by year|month] [--from Y] [--to Y] [--max N] [--no-model] [--estimate]
//	chronicle cycle                               the scheduled pass, once
//
// The model is the extraction role (System → Models); without one the detectors still run and the output says
// that summaries need a model.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"dixie/internal/chronicle"
	"dixie/internal/jobs"
	"dixie/internal/llm"
	"dixie/internal/modelcheck"
)

func init() {
	register(&Command{
		Name: "chronicle",
		Opts: []Opt{Int("--scope", 0), Int("--days", 1), Str("--by", "year").OneOf("year", "month"), Int("--from", 0),
			Int("--to", 0), Int("--max", 0), Bool("--no-model"), Bool("--estimate")},
		Pos: []Pos{{Dest: "action", Choices: []string{"generate", "backfill", "cycle"}}},
		Run: runChronicle,
	})
}

// chronModel is the chronicle's model: one user message, low temperature, retried on transient errors.
type chronModel struct {
	e   *Env
	ref llm.ModelRef
}

func (m chronModel) Ask(ctx context.Context, prompt string) (string, error) {
	// Reasoning models such as GLM-5.3-Flash think before they answer, and the thinking counts against the token
	// limit: about 4 calls in 10 thought until the limit (even at 12,000 tokens) and returned no answer. A low
	// reasoning effort cuts the thinking to a few tokens. Only Hugging Face's router is sent the field: some other
	// OpenAI-compatible servers reject fields they don't know. Rate limits (429) say "try again in a minute":
	// back off up to ~75 s.
	c := call{Temp: 0.2, MaxTokens: 8000, Kind: "chronicle"}
	if strings.HasPrefix(m.ref.Model, "huggingface/") {
		c.Extra = map[string]any{"reasoning_effort": "low"}
	}
	return retry(ctx, 5, 5, func() (string, error) {
		return m.e.complete(ctx, m.ref, prompt, c)
	})
}

func (m chronModel) Label() string { return m.ref.Label() }

// chronicleModel is the extraction role's model, or nil when none can run here.
func (e *Env) chronicleModel(ctx context.Context) chronicle.Model {
	if e.LLM == nil { // a stub model (tests) is used as it is
		if _, problem := modelcheck.State(ctx, e.Pool, chronicle.Role, ""); problem != "" {
			return nil
		}
	}
	ref, err := llm.Resolve(ctx, e.Pool, chronicle.Role, "")
	if err != nil {
		return nil
	}
	return chronModel{e: e, ref: ref}
}

func (e *Env) chronicleOptions() chronicle.Options {
	return chronicle.Options{Sightings: !e.NoSightings, Flaps: !e.NoSightings && !e.NoUAPStats, Workspace: e.Workspace}
}

func runChronicle(ctx context.Context, env *Env, a Args) (any, error) {
	if !chronicle.Available(ctx, env.Pool) {
		return nil, valueError("the chronicle's tables are missing: the database needs migration 0020 (restart the app)")
	}
	area, err := chronicle.AreaScope(ctx, env.Pool)
	if err != nil {
		return nil, err
	}
	s := area
	if id := a.Int("scope"); id > 0 {
		if s, err = chronicle.GetScope(ctx, env.Pool, int64(id)); err != nil {
			return nil, err
		}
		if s == nil {
			return nil, valueError("no chronicle scope %d", id)
		}
	}
	o := env.chronicleOptions()
	var m chronicle.Model
	if !a.Bool("no_model") {
		m = env.chronicleModel(ctx)
	}
	now := time.Now()
	switch a.Str("action") {
	case "generate":
		if m == nil {
			env.Say(chronicle.NoModelNote + "; the detectors run without it")
		}
		r, err := chronicle.Generate(ctx, env.Pool, s, o, m, a.Int("days"), now, env.Say)
		if err != nil {
			return nil, err
		}
		env.Say(fmt.Sprintf("%s: %d day(s) built, %d model call(s)%s", s.Label, r.Days, r.ModelCalls, notes(r.Notes)))
		return map[string]any{"scope": s.ID, "days": r.Days, "model_calls": r.ModelCalls}, nil
	case "cycle":
		r, err := chronicle.Cycle(ctx, env.Pool, o, m, now)
		if err != nil {
			return nil, err
		}
		env.Say(r.Summary())
		return r, nil
	}
	bo := chronicle.BackfillOptions{By: a.Str("by"), From: a.Int("from"), To: a.Int("to"), Max: a.Int("max"),
		NoModel: a.Bool("no_model")}
	plan, err := chronicle.Estimate(ctx, env.Pool, s, o, bo, now) // what it needs with a model, when one is there
	if err != nil {
		return nil, err
	}
	bo.NoModel = bo.NoModel || m == nil
	env.Say(fmt.Sprintf("%s: %d period(s) to build (%s to %s), %d with enough for a model call; this run makes up to %d model call(s); %d done before",
		s.Label, plan.Periods, plan.From, plan.To, plan.ModelCalls, plan.ThisRun, plan.Done))
	if a.Bool("estimate") {
		return plan, nil
	}
	if m == nil && !a.Bool("no_model") {
		env.Say(chronicle.NoModelNote + "; writing counts, spikes and flaps only")
	}
	r, err := chronicle.Backfill(ctx, env.Pool, s, o, bo, m, now, env.Say)
	if err != nil {
		return nil, err
	}
	left := ""
	if r.Stopped != "" {
		left = "; " + r.Stopped + ", run again to go on"
	}
	failed := ""
	if r.ModelFailed > 0 {
		failed = fmt.Sprintf(" (%d failed, so those periods have counts only and will be retried on the next run)", r.ModelFailed)
	}
	env.Say(fmt.Sprintf("backfill of %s: %d period(s), %d row(s), %d model call(s)%s%s", s.Label, r.Periods, r.Rows, r.ModelCalls, failed, left))
	return map[string]any{"scope": s.ID, "periods": r.Periods, "rows": r.Rows, "model_calls": r.ModelCalls,
		"model_failed": r.ModelFailed, "stopped": r.Stopped}, nil
}

func notes(ns []string) string {
	out := ""
	for _, n := range ns {
		out += "; " + n
	}
	return out
}

// ChronicleCycleJob runs the scheduled pass (job kind chronicle.cycle, queued hourly by the schedule).
func ChronicleCycleJob(s Setup) jobs.Handler {
	return func(ctx context.Context, _ json.RawMessage) (any, error) {
		e := s.env()
		if !chronicle.Available(ctx, e.Pool) {
			return map[string]any{"summary": "chronicle: not set up (the database needs migration 0020)"}, nil
		}
		r, err := chronicle.Cycle(ctx, e.Pool, e.chronicleOptions(), e.chronicleModel(ctx), time.Now())
		if err != nil {
			return nil, err
		}
		return map[string]any{"summary": r.Summary(), "days": r.Days, "weeks": r.Weeks, "months": r.Months,
			"states": r.States, "model_calls": r.ModelCalls}, nil
	}
}
