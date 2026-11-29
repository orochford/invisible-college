// Package creatures is the "creatures" feature module's tools (cryptozoology): creature_search, creature_get and
// creature_link (asks for approval) over the creature register (internal/creatures). They are Go-only (the Python
// tool catalog has no creature tools) and are left out of every research area without the module.
package creatures

import (
	"context"
	_ "embed"
	"fmt"
	"strconv"
	"strings"

	"dixie/internal/agent"
	reg "dixie/internal/creatures"
)

//go:embed specs.json
var specsJSON []byte

// Module is the feature module these tools belong to (profile.Creatures).
const Module = "creatures"

func init() {
	specs := agent.SpecsFromJSON(specsJSON)
	for name, run := range map[string]func(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error){
		"creature_search": search, "creature_get": get, "creature_link": link,
	} {
		spec, run := specs[name], run
		agent.AddNative(agent.NativeTool{Spec: spec, New: func(env *agent.NativeEnv) agent.Executor {
			if env == nil || env.DB == nil || (env.Has != nil && !env.Has(Module)) {
				return nil
			}
			return agent.NativeExact(func(ctx context.Context, call agent.Call) (string, error) {
				a, err := agent.PyArgs(spec, call)
				if err != nil {
					return "", err
				}
				return run(ctx, env, call, a)
			})
		}})
	}
}

func oneOf(v string, allowed []string, what string) error {
	if v == "" {
		return nil
	}
	for _, a := range allowed {
		if a == v {
			return nil
		}
	}
	return agent.Errorf("unknown %s '%s' (one of: %s)", what, v, strings.Join(allowed, ", "))
}

func search(ctx context.Context, env *agent.NativeEnv, _ agent.Call, a agent.Args) (string, error) {
	limit, err := a.Int("limit", 25)
	if err != nil {
		return "", err
	}
	if limit <= 0 {
		limit = 25
	}
	f := reg.Filter{Q: a.Str("query", ""), Category: a.Str("category", ""), Status: a.Str("status", ""),
		Region: a.Str("region", ""), Limit: limit + 1}
	if err := oneOf(f.Category, reg.Categories, "category"); err != nil {
		return "", err
	}
	if err := oneOf(f.Status, reg.Statuses, "status"); err != nil {
		return "", err
	}
	list, err := reg.List(ctx, env.DB, f)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "No creature in the register matches.", nil
	}
	more := len(list) > limit
	if more {
		list = list[:limit]
	}
	var b strings.Builder
	for _, c := range list {
		fmt.Fprintf(&b, "#%d %s", c.ID, c.Name)
		if len(c.Aliases) > 0 {
			b.WriteString(" (" + strings.Join(c.Aliases, ", ") + ")")
		}
		fmt.Fprintf(&b, " [%s; %s]", c.Category, c.Status)
		if c.FirstRecorded != nil {
			b.WriteString(" first recorded " + *c.FirstRecorded)
			if c.FirstRecordedUncertain {
				b.WriteString(" (uncertain)")
			}
		}
		if len(c.Regions) > 0 {
			b.WriteString("; " + strings.Join(c.Regions, ", "))
		}
		fmt.Fprintf(&b, "; %d linked report(s)\n", c.Reports)
		if c.Summary != "" {
			b.WriteString("   " + c.Summary + "\n")
		}
	}
	if more {
		fmt.Fprintf(&b, "(more match: narrow the search or raise limit)\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func find(ctx context.Context, env *agent.NativeEnv, ref string) (*reg.Creature, error) {
	c, err := reg.Find(ctx, env.DB, ref)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, agent.Errorf("no creature '%s' in the register (creature_search lists them)", ref)
	}
	return c, nil
}

func line(b *strings.Builder, label string, v *string) {
	if v != nil && *v != "" {
		b.WriteString(label + ": " + *v + "\n")
	}
}

func get(ctx context.Context, env *agent.NativeEnv, _ agent.Call, a agent.Args) (string, error) {
	c, err := find(ctx, env, a.Str("creature", ""))
	if err != nil {
		return "", err
	}
	n, err := a.Int("reports", 20)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %s [%s; status: %s]\n", c.ID, c.Name, c.Category, c.Status)
	if c.Summary != "" {
		b.WriteString(c.Summary + "\n")
	}
	if len(c.Aliases) > 0 {
		b.WriteString("Aliases: " + strings.Join(c.Aliases, ", ") + "\n")
	}
	for _, r := range c.RegionalNames {
		s := "Regional name: " + r.Name
		var where []string
		if r.Region != "" {
			where = append(where, r.Region)
		}
		if r.Language != "" {
			where = append(where, r.Language)
		}
		if len(where) > 0 {
			s += " (" + strings.Join(where, "; ") + ")"
		}
		b.WriteString(s + "\n")
	}
	line(&b, "Size", c.SizeRange)
	line(&b, "Gait", c.Gait)
	line(&b, "Colour", c.Colour)
	line(&b, "Behaviour", c.Behaviour)
	line(&b, "Sounds", c.Sounds)
	if c.FirstRecorded != nil {
		s := *c.FirstRecorded
		if c.FirstRecordedUncertain {
			s += " (date uncertain: sources differ or rest on later retellings)"
		}
		line(&b, "First recorded", &s)
	}
	line(&b, "First source", c.FirstSource)
	if len(c.Regions) > 0 {
		b.WriteString("Regions: " + strings.Join(c.Regions, ", ") + "\n")
	}
	line(&b, "Folklore origin", c.FolkloreOrigin)
	line(&b, "Tradition", c.Tradition)
	line(&b, "Status notes", c.StatusNotes)
	if c.EntityID != nil {
		fmt.Fprintf(&b, "Graph entity: %d (graph_entity for its links and evidence)\n", *c.EntityID)
	}
	fmt.Fprintf(&b, "Register entry by: %s\n", c.CreatedBy)
	fmt.Fprintf(&b, "Linked sighting reports: %d\n", c.Reports)
	if n > 0 && c.Reports > 0 {
		reps, err := reg.Reports(ctx, env.DB, c.ID, n)
		if err != nil {
			return "", err
		}
		for _, r := range reps {
			fmt.Fprintf(&b, "- sighting %d", r.SightingID)
			if r.Date != nil {
				b.WriteString(" " + *r.Date)
			}
			var place []string
			for _, p := range []*string{r.Location, r.Region, r.Country} {
				if p != nil && *p != "" {
					place = append(place, *p)
				}
			}
			if len(place) > 0 {
				b.WriteString(" · " + strings.Join(place, ", "))
			}
			b.WriteString(": " + r.Summary)
			var facts []string
			for _, kv := range []struct {
				k string
				v *string
			}{{"size", r.Size}, {"gait", r.Gait}, {"distance", r.Distance}, {"light", r.Light}, {"habitat", r.Habitat},
				{"witnesses", r.WitnessCount}, {"evidence", r.Evidence}, {"outcome", r.Outcome}, {"explanation", r.Explanation}} {
				if kv.v != nil && *kv.v != "" {
					facts = append(facts, kv.k+" "+*kv.v)
				}
			}
			if len(facts) > 0 {
				b.WriteString(" [" + strings.Join(facts, "; ") + "]")
			}
			page := ""
			if r.PageIdx != nil {
				page = ", page " + strconv.FormatInt(*r.PageIdx+1, 10)
			}
			fmt.Fprintf(&b, " (doc %d %q%s; linked: %s)\n", r.DocumentID, r.DocTitle, page, deref(r.Basis))
		}
		if int64(len(reps)) < c.Reports {
			fmt.Fprintf(&b, "(%d more: raise reports)\n", c.Reports-int64(len(reps)))
		}
	}
	return agent.Truncate(strings.TrimRight(b.String(), "\n"), 12000), nil
}

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func link(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	c, err := find(ctx, env, a.Str("creature", ""))
	if err != nil {
		return "", err
	}
	sid, err := a.Int("sighting_id", 0)
	if err != nil {
		return "", err
	}
	var summary string
	if err := env.DB.QueryRow(ctx, "SELECT summary FROM sightings WHERE id=$1", sid).Scan(&summary); err != nil {
		return "", agent.Errorf("no sighting %d", sid)
	}
	if a.Bool("unlink", false) {
		ok, err := reg.Unlink(ctx, env.DB, c.ID, int64(sid))
		if err != nil {
			return "", err
		}
		if !ok {
			return fmt.Sprintf("Sighting %d was not linked to %s.", sid, c.Name), nil
		}
		return fmt.Sprintf("Unlinked sighting %d from %s (#%d).", sid, c.Name, c.ID), nil
	}
	by := call.Agent.Name
	if by == "" {
		by = "agent"
	}
	isNew, err := reg.Link(ctx, env.DB, c.ID, int64(sid), "agent", a.Str("note", ""), by)
	if err != nil {
		return "", err
	}
	if !isNew {
		return fmt.Sprintf("Sighting %d was already linked to %s (#%d).", sid, c.Name, c.ID), nil
	}
	return fmt.Sprintf("Linked sighting %d (%s) to %s (#%d).", sid, cut(summary, 120), c.Name, c.ID), nil
}
