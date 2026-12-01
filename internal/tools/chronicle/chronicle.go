// Package chronicle is the chronicle tool: the chat agent reads the Chronicle (internal/chronicle), the dated
// record of what happened per scope, to answer "what happened on X this month". Read-only, no approval, no model
// call; a Go-only tool of the core module (blank-imported from cmd/dixie/tools_native.go).
package chronicle

import (
	"context"
	_ "embed"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	chron "dixie/internal/chronicle"
)

//go:embed specs.json
var specsJSON []byte

func init() {
	spec := agent.SpecsFromJSON(specsJSON)["chronicle"]
	agent.AddNative(agent.NativeTool{Spec: spec, New: func(env *agent.NativeEnv) agent.Executor {
		if env.DB == nil {
			return nil
		}
		return agent.NativeExact(func(ctx context.Context, call agent.Call) (string, error) {
			a, err := agent.PyArgs(spec, call)
			if err != nil {
				return "", err
			}
			days, err := a.Int("days", 0)
			if err != nil {
				return "", err
			}
			limit, err := a.Int("limit", 0)
			if err != nil {
				return "", err
			}
			ws := env.Workspace
			if ws == "" {
				ws = agent.DefaultWorkspace()
			}
			return Read(ctx, env.DB, ws, Query{Scope: a.Str("scope", ""), Days: days, Since: a.Str("since", ""),
				Until: a.Str("until", ""), Words: a.Str("query", ""), Limit: limit}, time.Now())
		})
	}})
}

// Query is what the tool was asked.
type Query struct {
	Scope, Since, Until, Words string
	Days, Limit                int
}

func normDate(v string, end bool) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	layouts := []struct{ layout, kind string }{{time.DateOnly, "d"}, {"2006-01", "m"}, {"2006", "y"}}
	for _, l := range layouts {
		t, err := time.Parse(l.layout, v)
		if err != nil {
			continue
		}
		if end {
			switch l.kind {
			case "m":
				t = t.AddDate(0, 1, -1)
			case "y":
				t = t.AddDate(1, 0, -1)
			}
		}
		return t.Format(time.DateOnly), nil
	}
	return "", agent.Errorf("dates are YYYY-MM-DD, YYYY-MM or YYYY, not %q", v)
}

// pickScope finds the scope named (exact label, then a label containing the words); nil = none matches.
func pickScope(ctx context.Context, pool *pgxpool.Pool, name string) (*chron.Scope, error) {
	scopes, err := chron.Scopes(ctx, pool)
	if err != nil {
		return nil, err
	}
	low := strings.ToLower(strings.TrimSpace(name))
	for _, s := range scopes {
		if strings.ToLower(s.Label) == low || strings.ToLower(strings.TrimPrefix(s.Label, "Dossier: ")) == low || s.Ref == low {
			return s, nil
		}
	}
	for _, s := range scopes {
		if !s.All() && strings.Contains(strings.ToLower(s.Label), low) {
			return s, nil
		}
	}
	return nil, nil
}

// Read is the tool's answer.
func Read(ctx context.Context, pool *pgxpool.Pool, workspace string, q Query, now time.Time) (string, error) {
	if !chron.Available(ctx, pool) {
		return "", agent.Errorf("the Chronicle is not set up in this research area yet (the database needs its update; restart the app)")
	}
	since, err := normDate(q.Since, false)
	if err != nil {
		return "", err
	}
	until, err := normDate(q.Until, true)
	if err != nil {
		return "", err
	}
	if since == "" {
		days := q.Days
		if days <= 0 {
			days = 30
		}
		since = now.AddDate(0, 0, -min(days, 36500)).Format(time.DateOnly)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 40
	}
	limit = min(limit, 120)
	area, err := chron.AreaScope(ctx, pool)
	if err != nil {
		return "", err
	}
	s, words, note := area, strings.TrimSpace(q.Words), ""
	if name := strings.TrimSpace(q.Scope); name != "" {
		found, err := pickScope(ctx, pool, name)
		if err != nil {
			return "", err
		}
		if found != nil {
			s = found
		} else {
			note = fmt.Sprintf("No chronicle is kept for %q; these are the whole area's entries that mention it. "+
				"The person can add it as a scope on the Chronicle page.\n", name)
			words = strings.TrimSpace(name + " " + words)
		}
	}
	var b strings.Builder
	b.WriteString(note)
	if words == "" {
		ctxt, err := chron.Context(ctx, pool, s, since, 12000)
		if err != nil {
			return "", err
		}
		b.WriteString(ctxt)
		if until != "" {
			b.WriteString("\n(until " + until + " applies only with query; the block above lists everything since " + since + ")")
		}
		return b.String(), nil
	}
	f := chron.Filter{From: since, To: until, Limit: limit}
	var es []*chron.Event
	var total int
	// every word must appear (a phrase first, then the words one by one)
	es, total, err = chron.Events(ctx, pool, s.ID, chron.Filter{From: f.From, To: f.To, Limit: f.Limit, Query: words, IncludeStale: true})
	if err != nil {
		return "", err
	}
	if total == 0 && strings.Contains(words, " ") {
		for _, w := range strings.Fields(words) {
			if len([]rune(w)) < 3 {
				continue
			}
			more, _, err := chron.Events(ctx, pool, s.ID, chron.Filter{From: f.From, To: f.To, Limit: f.Limit, Query: w, IncludeStale: true})
			if err != nil {
				return "", err
			}
			es = mergeEvents(es, more)
		}
		total = len(es)
	}
	fmt.Fprintf(&b, "[CHRONICLE: %s] entries mentioning %q from %s%s: %d\n", s.Label, words, since,
		map[bool]string{true: " to " + until, false: ""}[until != ""], total)
	if st, err := chron.GetState(ctx, pool, s.ID); err == nil && st != nil {
		fmt.Fprintf(&b, "State as of %s: %s\n", st.Generated.Format(time.DateOnly), st.Summary)
	}
	for i, e := range es {
		if i == limit {
			fmt.Fprintf(&b, "… %d more (narrow the dates or the words)\n", total-limit)
			break
		}
		b.WriteString(chron.FormatEvent(e, 300) + "\n")
	}
	if len(es) == 0 {
		b.WriteString("Nothing recorded. The Chronicle starts from the day it was set up; older years appear once the backfill has run (System → Analyses).\n")
	}
	b.WriteString("[END CHRONICLE]")
	return b.String(), nil
}

func mergeEvents(a, b []*chron.Event) []*chron.Event {
	seen := map[int64]bool{}
	for _, e := range a {
		seen[e.ID] = true
	}
	for _, e := range b {
		if !seen[e.ID] {
			seen[e.ID] = true
			a = append(a, e)
		}
	}
	return a
}
