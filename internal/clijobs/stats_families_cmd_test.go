package clijobs

// `families` in Go against Python: naming and storing compared on the same fit (Python fits and marks; both sides
// then name and store that result with the same canned model replies: prompts, llm_usage and every stored row
// compared), the listing compared on the same stored run, and a Go rebuild end to end (model file written, then
// read by --assign, the import chain's placing and the reader's neighbours).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
)

// famNameReplies: a name per theme word the family's terms start with; every third word gets an empty reply (the
// top-terms fallback); the kinds are named by their first family.
func famNameReplies() []canned {
	var out []canned
	seen := map[string]bool{}
	for _, th := range famThemes {
		for i, w := range th {
			if seen[w] {
				continue
			}
			seen[w] = true
			reply := fmt.Sprintf(`{"name": "  reports  of %s things ", "description": "They\nshare %s."}`, w, w)
			if i%3 == 1 {
				reply = " "
			}
			out = append(out, canned{Needle: "Most characteristic terms: " + w, Reply: reply})
		}
	}
	out = append(out, canned{Needle: "- reports of orange", Reply: "```json\n{\"name\": \"orange kind\", \"description\": \"Orange.\"}\n```"})
	out = append(out, canned{Needle: "Name the kind", Reply: `no idea`})
	out = append(out, canned{Needle: "Name the group", Reply: `{"name": "a family", "description": ""}`})
	return out
}

// famDumpScript: Python fits and marks (k=16, so families share broad kinds), dumps the result, names and stores it.
const famDumpScript = `
import asyncio, json
from dixie.cli import _env
from dixie import families as fm
PROMPTS = []
_inner = _litellm.acompletion
async def _rec(**kw):
    PROMPTS.append(kw["messages"][-1]["content"])
    return await _inner(**kw)
_litellm.acompletion = _rec
async def main():
    db, repo, rag, ws = await _env(None)
    try:
        rows = await fm.load(repo)
        res = fm.mark(fm.fit(rows, 16, None))
        res.pop("model")
        dump = {k: v for k, v in res.items() if k != "rows"}
        dump["ids"] = [r["id"] for r in res["rows"]]
        dump["stats"] = [[k, v] for k, v in res["stats"].items()]
        dump["neighbors"] = [[k, v] for k, v in res["neighbors"].items()]
        dump["scores"] = [[k, v] for k, v in res["scores"].items()]
        names = await fm.name_families(repo, res, "small")
        groups = await fm.name_groups(repo, res, names, "small")
        await fm.store(repo, res, names, groups)
        print(json.dumps({"res": dump, "prompts": PROMPTS}, default=str))
    finally:
        await db.close()
asyncio.run(main())
`

// toPyObj turns decoded JSON objects (jdict) into pyObj, recursively, keeping the key order.
func toPyObj(v any) any {
	switch x := v.(type) {
	case jdict:
		o := pyObj{}
		for _, kv := range x {
			o.Keys = append(o.Keys, kv.K)
			o.Vals = append(o.Vals, toPyObj(kv.V))
		}
		return o
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = toPyObj(e)
		}
		return out
	case PyFloat:
		return float64(x)
	}
	return v
}

func jF(v any) float64 { f, _ := jFloat(v); return f }
func jI(v any) int     { n, _ := jInt(v); return n }

// famResultFromPython rebuilds Python's fit and marks as a FamResult (no model).
func famResultFromPython(t *testing.T, d *tdb, raw jdict) *FamResult {
	all, err := FamLoad(context.Background(), d.Pool, "")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]*ftRow{}
	for _, r := range all {
		byID[r.ID] = r
	}
	res := &FamResult{Scores: map[int]float64{}, Stats: map[int]pyObj{}, Neighbors: map[int][]famNb{}}
	for _, v := range raw.g("ids").([]any) {
		res.Rows = append(res.Rows, byID[int64(jI(v))])
	}
	for _, v := range raw.g("labels").([]any) {
		res.Labels = append(res.Labels, jI(v))
	}
	for _, v := range raw.g("dist").([]any) {
		res.Dist = append(res.Dist, jF(v))
	}
	res.K, res.KFitted, res.Merged = jI(raw.g("k")), jI(raw.g("k_fitted")), jI(raw.g("merged"))
	for _, kv := range raw.g("scores").([]any) {
		p := kv.([]any)
		res.Scores[jI(p[0])] = jF(p[1])
	}
	for _, v := range raw.g("groups").([]any) {
		res.Groups = append(res.Groups, jI(v))
	}
	for _, v := range raw.g("stability").([]any) {
		res.Stability = append(res.Stability, jF(v))
	}
	for _, v := range raw.g("top").([]any) {
		var ts []string
		for _, s := range v.([]any) {
			ts = append(ts, s.(string))
		}
		res.Top = append(res.Top, ts)
	}
	for _, v := range raw.g("xy").([]any) {
		p := v.([]any)
		res.XY = append(res.XY, [2]float64{jF(p[0]), jF(p[1])})
	}
	res.NRows, res.NClustered, res.FitRows, res.NuforcFit = jI(raw.g("n_rows")), jI(raw.g("n_clustered")), jI(raw.g("fit_rows")),
		jI(raw.g("nuforc_in_fit"))
	res.Seconds = jF(raw.g("seconds"))
	res.Params = toPyObj(raw.g("params")).(pyObj)
	for _, v := range raw.g("flags").([]any) {
		f := v.(jdict)
		res.Flags = append(res.Flags, FamFlag{Typicality: jF(f.g("typicality")), Outlier: f.g("outlier").(bool),
			Resembles: f.g("resembles_explained").(bool)})
	}
	for _, kv := range raw.g("stats").([]any) {
		p := kv.([]any)
		res.Stats[jI(p[0])] = toPyObj(p[1]).(pyObj)
	}
	for _, kv := range raw.g("neighbors").([]any) {
		p := kv.([]any)
		var nbs []famNb
		for _, n := range p[1].([]any) {
			q := n.([]any)
			nbs = append(nbs, famNb{Pos: jI(q[0]), Sim: jF(q[1])})
		}
		res.Neighbors[jI(p[0])] = nbs
	}
	return res
}

// famTables are the stored families as comparable rows (ids replaced by the family's idx).
func famTables(t *testing.T, d *tdb) map[string][]map[string]any {
	return map[string][]map[string]any{
		"runs": famRowsStrict(t, d, `SELECT params, k, silhouette, n_rows, n_clustered, seconds, notes FROM report_family_runs`),
		"families": famRowsStrict(t, d, `SELECT idx, name, description, named_by, size, top_terms, stats, x, y, method, group_idx, stability
			FROM report_families`),
		"groups": famRowsStrict(t, d, `SELECT idx, name, description, named_by, size FROM report_family_groups`),
		"members": famRowsStrict(t, d, `SELECT f.sighting_id, rf.idx, f.distance, f.typicality, f.outlier, f.resembles_explained, f.assigned_later
			FROM sighting_family f JOIN report_families rf ON rf.id = f.family_id`),
		"neighbours": famRowsStrict(t, d, `SELECT sighting_id, neighbor_id, rank, sim FROM sighting_family_neighbors`),
	}
}

func TestFamiliesNameStoreParity(t *testing.T) {
	d := newDB(t)
	seedFamilies(t, d, 1, 700, 3)
	replies := famNameReplies()
	f := newFakeModel(t, d, replies)
	out := runPythonScript(t, d, replies, famDumpScript)
	var dump struct {
		Res     json.RawMessage `json:"res"`
		Prompts []string        `json:"prompts"`
	}
	if err := json.Unmarshal([]byte(out[strings.LastIndex(out, "\n{")+1:]), &dump); err != nil {
		t.Fatalf("%v: %s", err, Trunc(out, 500))
	}
	pyTables := famTables(t, d)
	pyUsage := usageRows(t, d)
	d.exec(t, "DELETE FROM llm_usage")
	v, err := pyLoads(string(dump.Res))
	if err != nil {
		t.Fatal(err)
	}
	res := famResultFromPython(t, d, v.(jdict))
	var lines []string
	env := f.env(d, &lines)
	ctx := context.Background()
	names, err := famNameFamilies(ctx, env, res, "small", 4)
	if err != nil {
		t.Fatal(err)
	}
	groups, err := famNameGroups(ctx, env, res, names, "small")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := famStore(ctx, env, res, names, groups); err != nil {
		t.Fatal(err)
	}
	goTables := famTables(t, d)
	for _, k := range []string{"runs", "groups", "families", "members", "neighbours"} {
		key := func(r map[string]any) string { return fmt.Sprint(r["idx"], r["sighting_id"], r["rank"]) }
		sameRows(t, k, pyTables[k], goTables[k], key)
	}
	sameRows(t, "llm_usage", pyUsage, usageRows(t, d), usageKey)
	var goPrompts []string
	for _, r := range f.requests() {
		goPrompts = append(goPrompts, r.Prompt)
	}
	sort.Strings(goPrompts)
	sort.Strings(dump.Prompts)
	if len(goPrompts) != len(dump.Prompts) {
		t.Fatalf("%d prompts from Go, %d from Python", len(goPrompts), len(dump.Prompts))
	}
	for i := range goPrompts {
		if goPrompts[i] != dump.Prompts[i] {
			t.Errorf("prompt differs:\n py: %q\n go: %q", dump.Prompts[i], goPrompts[i])
		}
	}
	named := map[string]int{}
	for _, r := range goTables["families"] {
		nb, _ := r["named_by"].(string)
		if nb == "" {
			t.Logf("row %v", r)
		}
		named[strings.SplitN(nb, " (", 2)[0]]++
	}
	sibs := 0
	for _, p := range goPrompts {
		if strings.Contains(p, "Related groups (same broad kind)") {
			sibs++
		}
	}
	t.Logf("%d families, %d kinds, %d prompts (%d with siblings); named by %v", len(goTables["families"]),
		len(goTables["groups"]), len(goPrompts), sibs, named)
	if len(goTables["families"]) < 15 || sibs == 0 || named["top terms"] == 0 || len(goTables["neighbours"]) == 0 {
		t.Errorf("the seed doesn't exercise siblings, the fallback or the neighbours")
	}
}

func TestFamiliesGoRebuild(t *testing.T) {
	d := newDB(t)
	seedFamilies(t, d, 1, 700, 3)
	f := newFakeModel(t, d, famNameReplies())
	out, res := mustGo(t, d, f, "families", "--rebuild", "--k", "8")
	t.Logf("go families --rebuild:\n%s", out)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 || !strings.HasSuffix(lines[0], " reports loaded; vectorising and clustering…") || !strings.HasPrefix(lines[1], "k=") ||
		!strings.HasPrefix(lines[2], "largest: ") || !strings.HasSuffix(lines[3], "See /families in the web UI.") {
		t.Errorf("lines: %q", lines)
	}
	r := goJobResult(t, d, res)["result"].(map[string]any)
	var db string
	d.Pool.QueryRow(context.Background(), "SELECT current_database()").Scan(&db)
	run := int64(r["run"].(float64))
	path := FamModelPath(d.WS, db, run)
	m, err := FamLoadModel(path)
	if err != nil {
		t.Fatal(err)
	}
	if m.RunID != run || len(m.FamilyIDs) != m.K || len(m.IDs) != int(r["n_clustered"].(float64)) {
		t.Fatalf("model: run %d, %d family ids for k=%d, %d ids", m.RunID, len(m.FamilyIDs), m.K, len(m.IDs))
	}
	var stored int
	d.Pool.QueryRow(context.Background(), "SELECT count(*) FROM report_families WHERE id = ANY($1)", m.FamilyIDs).Scan(&stored)
	if stored != m.K {
		t.Errorf("%d of the model's family ids stored", stored)
	}
	// the listing: Python reads what Go stored
	pyList := runPython(t, d, "families")
	goList, goRes := runGo(t, d, "families")
	sameLines(t, "families listing", pyList, goList)
	pyRes := pyJobResult(t, d, "families")
	if a, b := jsonCanon(pyRes["result"]), jsonCanon(goJobResult(t, d, goRes)["result"]); a != b {
		t.Errorf("listing result:\n py: %s\n go: %s", Trunc(a, 600), Trunc(b, 600))
	}
	// a second rebuild replaces the run and its file
	mustGo(t, d, f, "families", "--rebuild", "--k", "8")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the old run's model file is still there")
	}
	// new reports: placed by --assign from the Go file
	seedFamilies(t, d, 701, 60, 9)
	out, res = mustGo(t, d, nil, "families", "--assign")
	t.Logf("go families --assign: %s", strings.TrimSpace(out))
	ar := goJobResult(t, d, res)["result"].(map[string]any)
	if ar["assigned"].(float64) < 50 || !strings.Contains(out, "report(s) placed;") {
		t.Errorf("assign: %v", ar)
	}
	// and by the chain's step, without a Python job
	seedFamilies(t, d, 761, 20, 11)
	var said []string
	env := &Env{Pool: d.Pool, Workspace: d.WS, say: func(s string) { said = append(said, s) }}
	if line := env.assignFamilies(context.Background()); !strings.HasSuffix(line, " placed in report families") || line == "0 placed in report families" {
		t.Errorf("chain: %q", line)
	}
	if len(said) != 0 {
		t.Errorf("the chain's step printed %q", said)
	}
	var jobs int
	d.Pool.QueryRow(context.Background(), "SELECT count(*) FROM jobs WHERE created_by='process'").Scan(&jobs)
	if jobs != 0 {
		t.Errorf("%d job(s) queued", jobs)
	}
}

// jsonCanon is a value as canonical JSON (keys sorted), for comparing results.
func jsonCanon(v any) string {
	b, _ := json.Marshal(v)
	var x any
	json.Unmarshal(b, &x)
	b, _ = json.Marshal(x)
	return string(b)
}

func famRowsStrict(t *testing.T, d *tdb, sql string) []map[string]any {
	t.Helper()
	rs, err := d.Pool.Query(context.Background(), "SELECT to_jsonb(zz_row)::text FROM ("+sql+") zz_row")
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	defer rs.Close()
	var out []map[string]any
	for rs.Next() {
		var s string
		if err := rs.Scan(&s); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatalf("%v: %s", err, Trunc(s, 300))
		}
		out = append(out, m)
	}
	return out
}
