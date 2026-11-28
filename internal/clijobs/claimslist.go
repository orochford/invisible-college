package clijobs

import (
	"context"
	"fmt"
	"strings"
)

// dixie claims (listing) and dixie disputes (listing and --show): reading what claims --threads and
// disputes --rebuild stored; claims --threads builds the threads (claimsthreads.go). --claim's lineage uses
// networkx (cycles, descendants) and disputes --rebuild needs it too, so those modes stay in Python.

func init() {
	register(&Command{
		Name: "claims",
		Opts: []Opt{Bool("--threads"), Str("--claim", nil), Str("--list", nil).OneOf("sources", "disputed", "asserted", "oldest"),
			Str("--model", "small")},
		Python: func(a Args) bool { return !a.Bool("threads") && a.Str("claim") != "" },
		Run:    runClaimsList,
	})
	register(&Command{
		Name: "disputes",
		Opts: []Opt{Bool("--rebuild"), Int("--show", nil), Str("--q", nil), Bool("--no-summaries"), Int("--min-sources", 2),
			Str("--model", "small")},
		Python: func(a Args) bool { return a.Bool("rebuild") },
		Run:    runDisputes,
	})
}

func runClaimsList(ctx context.Context, env *Env, a Args) (any, error) {
	if a.Bool("threads") {
		return buildClaimThreads(ctx, env, a.Str("model"))
	}
	order := a.Str("list")
	if order == "" {
		order = "sources"
	}
	col := map[string]string{"sources": "n_sources", "disputed": "n_disputes", "asserted": "n_asserts", "oldest": "earliest_year"}[order]
	dir := "DESC"
	if order == "oldest" {
		dir = "ASC NULLS LAST"
	}
	rows, err := queryDicts(ctx, env.Pool, fmt.Sprintf("SELECT * FROM claim_threads ORDER BY %s %s LIMIT $1", col, dir), 40)
	if err != nil {
		return nil, err
	}
	for _, t := range rows {
		env.Say(fmt.Sprintf("  %s · %s sources · %s disputes · %s · %s", Rjust(pyStr(t["id"]), 5), Rjust(pyStr(t["n_sources"]), 3),
			Rjust(pyStr(t["n_disputes"]), 2), orQ(t["earliest_year"], "????"), Trunc(pyStr(t["title"]), 80)))
	}
	if len(rows) == 0 {
		env.Say("no claim threads yet: run `claims --threads`")
	}
	return rows, nil
}

func runDisputes(ctx context.Context, env *Env, a Args) (any, error) {
	if id := a.Int("show"); id != 0 {
		d, err := getDispute(ctx, env, id)
		if err != nil {
			return nil, err
		}
		if d == nil {
			env.Sayf("no dispute %d", id)
			return nil, nil
		}
		env.Say(describeDispute(d, 8))
		return d, nil
	}
	rows, err := listDisputes(ctx, env, a.Str("q"), 40)
	if err != nil {
		return nil, err
	}
	env.Say(describeDisputeList(rows))
	return rows, nil
}

func listDisputes(ctx context.Context, env *Env, q string, limit int) ([]map[string]any, error) {
	where, args := "", []any{}
	if q != "" {
		args = append(args, "%"+q+"%")
		where = "WHERE (d.title ILIKE $1 OR EXISTS (SELECT 1 FROM dispute_positions p WHERE p.dispute_id=d.id AND p.label ILIKE $1)) "
	}
	args = append(args, limit, 0)
	out, err := queryDicts(ctx, env.Pool, fmt.Sprintf("SELECT d.* FROM disputes d %sORDER BY d.activity DESC LIMIT $%d OFFSET $%d",
		where, len(args)-1, len(args)), args...)
	if err != nil || len(out) == 0 {
		return out, err
	}
	ids := make([]int64, len(out))
	for i, d := range out {
		ids[i] = d["id"].(int64)
	}
	pos, err := queryDicts(ctx, env.Pool, `SELECT dispute_id, idx, stance, label, n_sources, independent FROM dispute_positions
		WHERE dispute_id = ANY($1::int[]) ORDER BY dispute_id, idx`, ids)
	if err != nil {
		return nil, err
	}
	by := map[int64][]any{}
	for _, p := range pos {
		k := p["dispute_id"].(int64)
		by[k] = append(by[k], p)
	}
	for _, d := range out {
		ps := by[d["id"].(int64)]
		if ps == nil {
			ps = []any{}
		}
		d["positions"] = ps
	}
	return out, nil
}

func getDispute(ctx context.Context, env *Env, id int) (map[string]any, error) {
	ds, err := queryDicts(ctx, env.Pool, "SELECT * FROM disputes WHERE id=$1", id)
	if err != nil || len(ds) == 0 {
		return nil, err
	}
	d := ds[0]
	pos, err := queryDicts(ctx, env.Pool, "SELECT * FROM dispute_positions WHERE dispute_id=$1 ORDER BY idx", id)
	if err != nil {
		return nil, err
	}
	ass, err := queryDicts(ctx, env.Pool, "SELECT * FROM dispute_assertions WHERE dispute_id=$1 ORDER BY year NULLS LAST, n", id)
	if err != nil {
		return nil, err
	}
	byP := map[int64][]any{}
	for _, a := range ass {
		k := a["position_id"].(int64)
		byP[k] = append(byP[k], a)
	}
	ps := make([]any, len(pos))
	for i, p := range pos {
		p["summary"] = jsonText(p["summary"])
		p["dropped"] = jsonText(p["dropped"])
		as := byP[p["id"].(int64)]
		if as == nil {
			as = []any{}
		}
		p["assertions"] = as
		ps[i] = p
	}
	d["positions"] = ps
	return d, nil
}

// jsonText is json.loads on a jsonb column's text.
func jsonText(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	return jsonDecodePy(s)
}

var reWS = pyre(`\s+`)

func describeDispute(d map[string]any, quotes int) string {
	live := "quiet since " + orQ(d["last_year"], "?")
	if pyTruthy(d["live"]) {
		live = "still live"
	}
	head := fmt.Sprintf("Dispute %s (%s): %s\n%s source(s) · %s–%s · %s", pyStr(d["id"]), pyStr(d["kind"]), pyStr(d["title"]),
		pyStr(d["n_sources"]), orQ(d["first_year"], "?"), orQ(d["last_year"], "?"), live)
	if pyTruthy(d["community"]) {
		head += " · topic: " + pyStr(d["community"])
	}
	lines := []string{head}
	ps, _ := d["positions"].([]any)
	for i, pv := range ps {
		p := pv.(map[string]any)
		lines = append(lines, fmt.Sprintf("\nPosition %d [%s]: %s", i+1, pyStr(p["stance"]), pyStr(p["label"])))
		ind := "?"
		if p["independent"] != nil {
			ind = pyStr(p["independent"])
		}
		what := "independent"
		if pyStr(p["stance"]) == "outcome" {
			what = "collection(s)"
		}
		lines = append(lines, fmt.Sprintf("  %s source(s), %s %s, %s–%s", pyStr(p["n_sources"]), ind, what,
			orQ(p["first_year"], "?"), orQ(p["last_year"], "?")))
		if sums, ok := p["summary"].([]any); ok {
			for _, sv := range sums {
				s, _ := sv.(map[string]any)
				line := "  · " + pyStr(s["text"])
				if v, _ := s["verdict"].(string); v == "partial" {
					line += " (partly verified)"
				}
				lines = append(lines, line)
			}
		}
		as, _ := p["assertions"].([]any)
		for j, av := range as {
			if j >= quotes {
				break
			}
			a := av.(map[string]any)
			who := "?"
			if pyTruthy(a["actor"]) {
				who = pyStr(a["actor"])
			} else if pyTruthy(a["author"]) {
				who = pyStr(a["author"])
			}
			q := ""
			if pyTruthy(a["quote"]) {
				q = pyStr(a["quote"])
			}
			q = Trunc(reWS.ReplaceAllLiteralString(q, " "), 180)
			page := 0
			if pyTruthy(a["page_idx"]) {
				page = asInt(a["page_idx"])
			}
			lines = append(lines, fmt.Sprintf(`  - %s %s in "%s" [doc %s, page %d]: "%s"`, orQ(a["year"], "?"), who,
				orQ(a["title"], "?"), pyStr(a["document_id"]), page+1, q))
		}
	}
	return strings.Join(lines, "\n")
}

func describeDisputeList(rows []map[string]any) string {
	if len(rows) == 0 {
		return "No disputes match. (Run `invisible-college disputes --rebuild` if none were built yet.)"
	}
	var out []string
	for _, d := range rows {
		var sides []string
		ps, _ := d["positions"].([]any)
		for _, pv := range ps {
			sides = append(sides, pyStr(pv.(map[string]any)["n_sources"]))
		}
		live := ""
		if pyTruthy(d["live"]) {
			live = ", live"
		}
		out = append(out, fmt.Sprintf("[%s] %s — %s, sources %s, %s–%s%s", pyStr(d["id"]), Trunc(pyStr(d["title"]), 110),
			pyStr(d["kind"]), strings.Join(sides, " vs "), orQ(d["first_year"], "?"), orQ(d["last_year"], "?"), live))
	}
	return strings.Join(out, "\n")
}

