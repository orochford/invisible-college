package web

// Exported for the Go agent tools (internal/tools/library): the timelines page's computation
// (timelines.timeline), for the entity_timeline tool.

import (
	"context"
	"errors"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TimelineFact is one dated fact of an entity's timeline.
type TimelineFact struct {
	Category, Basis, Text string
	Start, End            int
	PageIdx               *int64
	PageLabel, DocTitle   *string
}

// TimelineWarning is a warning about an impossible timeline, with the facts behind it.
type TimelineWarning struct {
	Kind, Detail string
	Facts        []TimelineFact
}

// KeyCount is one entry of a counter, in first-seen order.
type KeyCount struct {
	Key string
	N   int
}

// Timeline is timelines.timeline(repo, id) for one entity.
type Timeline struct {
	ID              int64
	Name, Type      string
	Facts           []TimelineFact
	Undated, Counts []KeyCount
	Warnings        []TimelineWarning
	Active          []int // nil = none
}

var toolServers sync.Map // *pgxpool.Pool -> *Server: one timeline cache per database, as the page has

// EntityTimeline is the timeline of entity id (cached five minutes, like the page and Python's TTL).
func EntityTimeline(ctx context.Context, pool *pgxpool.Pool, id int64) (*Timeline, error) {
	v, _ := toolServers.LoadOrStore(pool, &Server{Pool: pool})
	t, err := v.(*Server).tlTimeline(ctx, id)
	if err != nil {
		return nil, err
	}
	conv := func(fs []*tlFact) []TimelineFact {
		out := make([]TimelineFact, len(fs))
		for i, f := range fs {
			out[i] = TimelineFact{Category: f.Category, Basis: f.Basis, Text: f.Text, Start: f.Start, End: f.End,
				PageIdx: f.PageIdx, PageLabel: f.PageLabel, DocTitle: f.DocTitle}
		}
		return out
	}
	counts := func(c tlCounter) []KeyCount {
		var out []KeyCount
		for _, k := range c.keys {
			out = append(out, KeyCount{k, c.n[k]})
		}
		return out
	}
	out := &Timeline{ID: t.ID, Name: t.Name, Type: t.Type, Facts: conv(t.Facts), Undated: counts(t.Undated),
		Counts: counts(t.Counts), Active: t.Active}
	for _, w := range t.Warnings {
		out.Warnings = append(out.Warnings, TimelineWarning{Kind: w.Kind, Detail: w.Detail, Facts: conv(w.Facts)})
	}
	return out, nil
}

// SplitResult is graph_audit.split_entity's result.
type SplitResult struct {
	From, To                                     string
	FromID, ToID                                 int64
	Created                                      bool
	AliasesMoved                                 int
	RelationsMoved, RelationsKept, EvidenceMoved int
}

// SplitEntity is graph_audit.split_entity (the graph_split tool). A ValueError of Python's comes back as
// *SplitError.
func SplitEntity(ctx context.Context, pool *pgxpool.Pool, id int64, aliases []string, newName, newType string) (*SplitResult, error) {
	v, _ := toolServers.LoadOrStore(pool, &Server{Pool: pool})
	o, err := v.(*Server).gsSplitEntity(ctx, id, aliases, newName, newType)
	if err != nil {
		var ve *gsValueError
		if errors.As(err, &ve) {
			return nil, &SplitError{ve.msg}
		}
		return nil, err
	}
	r := &SplitResult{From: grStr(o.get("from")), To: grStr(o.get("to")), FromID: grInt(o.get("from_id")),
		ToID: grInt(o.get("to_id")), Created: grTruthy(o.get("created")), AliasesMoved: len(grList(o.get("aliases_moved"))),
		RelationsMoved: int(grInt(o.get("relations_moved"))), RelationsKept: int(grInt(o.get("relations_kept"))),
		EvidenceMoved: int(grInt(o.get("evidence_moved")))}
	if names, ok := o.get("aliases_moved").([]string); ok {
		r.AliasesMoved = len(names)
	}
	return r, nil
}

// SplitError is a refused split (Python's ValueError).
type SplitError struct{ Msg string }

func (e *SplitError) Error() string { return e.Msg }
