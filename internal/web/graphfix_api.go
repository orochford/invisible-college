package web

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/llm"
)

// GraphFix gives the shell commands (internal/clijobs: graph-audit --fix and --apply-plan) the graph_audit
// steps ported here for the entity page's split, so there is one Go copy of plan_fix, split_entity and
// apply_plan. Values cross as Python-style JSON text (keys in order).
type GraphFix struct{ s *Server }

// NewGraphFix works on this database; client makes the model calls (nil: one recording llm_usage).
func NewGraphFix(pool *pgxpool.Pool, client *llm.Client) *GraphFix {
	s := &Server{Pool: pool}
	if client != nil {
		s.SetChat(ChatOptions{LLM: client})
	}
	return &GraphFix{s}
}

// ValueError is a Python ValueError raised by these steps ("no entity 5").
type ValueError struct{ Msg string }

func (e *ValueError) Error() string { return e.Msg }

// IsValueError marks it for internal/clijobs, which prints it as Python's "ValueError: ...".
func (e *ValueError) IsValueError() bool { return true }

func gfErr(err error) error {
	var ve *gsValueError
	if errors.As(err, &ve) {
		return &ValueError{ve.msg}
	}
	return err
}

// PlanFix is graph_audit.plan_fix(repo, id, model): {"id", "name", "type", "keep", "groups", "drop"} as JSON.
func (g *GraphFix) PlanFix(ctx context.Context, id int64, model string) (string, error) {
	p, err := g.s.gsPlanFixModel(ctx, id, model)
	if err != nil {
		return "", gfErr(err)
	}
	return pyDumpsC(p, false), nil
}

// FixGroup is one group of a plan.
type FixGroup struct {
	Name    string   `json:"name"`
	Type    string   `json:"type"`
	Aliases []string `json:"aliases"`
}

// FixPlan is a plan as graph-audit --fix writes it (and --apply-plan reads it, unchecked, as Python does).
type FixPlan struct {
	ID     int64      `json:"id"`
	Name   string     `json:"name"`
	Type   string     `json:"type"`
	Keep   []string   `json:"keep"`
	Groups []FixGroup `json:"groups"`
	Drop   []string   `json:"drop"`
}

// ApplyPlan is graph_audit.apply_plan(repo, p): {"split", "relations_moved", "evidence_moved", "dropped",
// "errors"} as JSON.
func (g *GraphFix) ApplyPlan(ctx context.Context, p FixPlan) (string, error) {
	gp := &gsPlan{ID: p.ID, Name: p.Name, Type: p.Type, Keep: p.Keep, Drop: p.Drop}
	for _, x := range p.Groups {
		gp.Groups = append(gp.Groups, gsGroup{Name: x.Name, Type: x.Type, Aliases: x.Aliases})
	}
	r, err := g.s.gsApply(ctx, gp)
	if err != nil {
		return "", gfErr(err)
	}
	return pyDumpsC(r, false), nil
}

// ApplyPlanJSON is ApplyPlan for a plan given as JSON (one element of a --fix plan file).
func (g *GraphFix) ApplyPlanJSON(ctx context.Context, plan string) (string, error) {
	var p FixPlan
	if err := json.Unmarshal([]byte(plan), &p); err != nil {
		return "", err
	}
	return g.ApplyPlan(ctx, p)
}

// RereadPage is pagefix.reread_page(repo, doc, idx) for `sightings --reprocess --reread`: the page re-read from
// its source file with the vision model (the old text kept in the page history, the chunks re-embedded through
// worker, "" = $DIXIE_WORKER_URL). result is the report as JSON; skipped is a PageFixError's message.
func (g *GraphFix) RereadPage(ctx context.Context, worker string, docID, idx int64) (result, skipped string, err error) {
	if worker != "" && g.s.Worker == "" {
		g.s.Worker = worker
	}
	r, err := g.s.fxRereadPage(ctx, docID, idx)
	var pe *fxPageError
	if errors.As(err, &pe) {
		return "", pe.msg, nil
	}
	if err != nil {
		return "", "", err
	}
	return pyDumpsC(r, false), "", nil
}
