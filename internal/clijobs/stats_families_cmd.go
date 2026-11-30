package clijobs

// The `families` command (cli.job_families): --rebuild (families.build: load, fit, mark, name the families and
// their broad kinds with the model, store, save the model file), --assign (families.assign_new, also called
// directly by the import chain and news.sightings) and the listing. The fit, marks and placing are in
// stats_families.go. The model file is the Go one (<workspace>/models/families-<db>-run<N>.json.gz), which the
// reader's "Report family" panel reads.

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

func init() {
	register(&Command{
		Name: "families",
		Opts: []Opt{Int("--k", nil), Int("--sample", nil), Bool("--rebuild"), Str("--model", "small"), Bool("--assign")},
		Run:  runFamilies,
	})
}

func runFamilies(ctx context.Context, env *Env, a Args) (any, error) {
	if a.Bool("assign") {
		r, err := famAssignNew(ctx, env)
		if err != nil {
			return nil, err
		}
		if note, _ := r["note"].(string); note != "" {
			env.Say(note)
		} else {
			env.Sayf("%s report(s) placed; %s fit no family; %s resemble explained ones", Commas(asInt(r["assigned"])),
				Commas(asInt(r["outliers"])), Commas(asInt(r["resembles_explained"])))
		}
		return r, nil
	}
	var have bool
	if err := env.Pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM report_family_runs)").Scan(&have); err != nil {
		return nil, err
	}
	if a.Bool("rebuild") || !have {
		k, sample := 0, 0
		if a.Has("k") { // fit(k=0) is k=2, as any k below 2
			k = max(1, a.Int("k"))
		}
		if a.Has("sample") {
			sample = a.Int("sample")
		}
		r, err := famBuild(ctx, env, k, sample, a.Str("model"))
		if err != nil {
			return nil, err
		}
		env.Sayf("%d families (%d near-duplicates merged) grouped under %d broad kinds of report, from %s of %s reports in %s s; "+
			"%s fit no family; %s unexplained reports resemble explained ones. See /families in the web UI.",
			r.g("k"), r.g("merged"), r.g("groups"), Commas(asInt(r.g("n_clustered"))), Commas(asInt(r.g("n_rows"))),
			PyFloatRepr(float64(r.g("seconds").(PyFloat))), Commas(asInt(r.g("outliers"))), Commas(asInt(r.g("resembles_explained"))))
		return r, nil
	}
	return famListing(ctx, env)
}

// famListing is the listing: the latest run and its families, largest first (families.families).
func famListing(ctx context.Context, env *Env) (any, error) {
	var id, k, nRows, nClustered int
	var created time.Time
	if err := env.Pool.QueryRow(ctx, "SELECT id, created_at, k, n_rows, n_clustered FROM report_family_runs ORDER BY id DESC LIMIT 1").
		Scan(&id, &created, &k, &nRows, &nClustered); err != nil {
		return nil, err
	}
	fams, err := queryDicts(ctx, env.Pool, "SELECT id, idx, name, description, named_by, size, top_terms, stats, x, y, group_idx, "+
		"stability, (SELECT count(*) FROM sighting_family sf WHERE sf.family_id = rf.id) AS now_size "+
		"FROM report_families rf WHERE run_id=$1 ORDER BY size DESC", id)
	if err != nil {
		return nil, err
	}
	groups := map[int64]string{}
	rs, err := env.Pool.Query(ctx, "SELECT idx, name FROM report_family_groups WHERE run_id=$1", id)
	if err != nil {
		return nil, err
	}
	for rs.Next() {
		var idx int64
		var name string
		if err := rs.Scan(&idx, &name); err != nil {
			rs.Close()
			return nil, err
		}
		groups[idx] = name
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}
	env.Sayf("run %d (%s): %d families, %s of %s reports. --rebuild to redo.", id, created.UTC().Format("2006-01-02 15:04"),
		k, Commas(nClustered), Commas(nRows))
	out := make([]any, len(fams))
	for i, f := range fams {
		env.Sayf("  %s  %s", Rjust(Commas(asInt(f["size"])), 6), pyStr(f["name"]))
		for _, c := range []string{"top_terms", "stats"} { // load_j: the jsonb columns decoded
			if s, ok := f[c].(string); ok {
				f[c] = jsonDecodePy(s)
			}
		}
		var kind any
		if g, ok := f["group_idx"].(int64); ok {
			if name, ok := groups[g]; ok {
				kind = name
			}
		}
		f["kind"] = kind
		out[i] = f
	}
	return out, nil
}

// famBuild is families.build: load, fit, mark, name, store; the model file is written for the new run.
func famBuild(ctx context.Context, env *Env, k, sample int, model string) (jdict, error) {
	rows, err := FamLoad(ctx, env.Pool, "")
	if err != nil {
		return nil, err
	}
	env.Sayf("%s reports loaded; vectorising and clustering…", Commas(len(rows)))
	res, err := FamFit(rows, k, sample, famSeed, nil)
	if err != nil {
		return nil, &PyError{"ValueError", err.Error()}
	}
	FamMark(res)
	sil := ""
	if len(res.Scores) > 0 {
		ks := make([]int, 0, len(res.Scores))
		for c := range res.Scores {
			ks = append(ks, c)
		}
		sort.Ints(ks)
		parts := make([]string, len(ks))
		for i, c := range ks {
			parts[i] = fmt.Sprintf("%d: %.3f", c, res.Scores[c])
		}
		sil = " (silhouettes " + strings.Join(parts, ", ") + ")"
	}
	env.Sayf("k=%d families from %s describable reports in %s s%s; naming them…", res.K, Commas(res.NClustered),
		PyFloatRepr(res.Seconds), sil)
	names, err := famNameFamilies(ctx, env, res, model, 4)
	if err != nil {
		return nil, err
	}
	var groupNames map[int]famName
	if len(res.Groups) > 0 {
		if groupNames, err = famNameGroups(ctx, env, res, names, model); err != nil {
			return nil, err
		}
	}
	run, err := famStore(ctx, env, res, names, groupNames)
	if err != nil {
		return nil, err
	}
	type sized struct {
		n    int
		name string
	}
	var sizes []sized
	for _, lab := range famStatsOrder(res) {
		sizes = append(sizes, sized{famSize(res.Stats[lab]), names[lab].Name})
	}
	sort.SliceStable(sizes, func(i, j int) bool { // sorted(..., reverse=True) on (size, name)
		if sizes[i].n != sizes[j].n {
			return sizes[i].n > sizes[j].n
		}
		return sizes[i].name > sizes[j].name
	})
	var top []string
	for _, s := range sizes[:min(5, len(sizes))] {
		top = append(top, fmt.Sprintf("%s (%s)", s.name, Commas(s.n)))
	}
	env.Say("largest: " + strings.Join(top, "; "))
	nOut, nRes := 0, 0
	for _, f := range res.Flags {
		if f.Outlier {
			nOut++
		}
		if f.Resembles {
			nRes++
		}
	}
	gset := map[int]bool{}
	for _, g := range res.Groups {
		gset[g] = true
	}
	scores := jdict{}
	for _, c := range sortedKeysInt(res.Scores) {
		scores = append(scores, jkv{fmt.Sprint(c), PyFloat(res.Scores[c])})
	}
	return jdict{{"run", run}, {"k", res.K}, {"k_fitted", res.KFitted}, {"merged", res.Merged}, {"groups", len(gset)},
		{"n_rows", res.NRows}, {"n_clustered", res.NClustered}, {"seconds", PyFloat(res.Seconds)}, {"scores", scores},
		{"outliers", nOut}, {"resembles_explained", nRes}}, nil
}

func sortedKeysInt(m map[int]float64) []int {
	ks := make([]int, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Ints(ks)
	return ks
}

// famStatsOrder is the order of res["stats"]: the labels in order of first appearance.
func famStatsOrder(res *FamResult) []int {
	seen := map[int]bool{}
	var out []int
	for _, l := range res.Labels {
		if !seen[l] {
			seen[l] = true
			if _, ok := res.Stats[l]; ok {
				out = append(out, l)
			}
		}
	}
	return out
}

func pyObjGet(o pyObj, k string) any {
	for i, kk := range o.Keys {
		if kk == k {
			return o.Vals[i]
		}
	}
	return nil
}

// famSize is sum(st["sources"].values()).
func famSize(st pyObj) int {
	n := 0
	if src, ok := pyObjGet(st, "sources").(pyObj); ok {
		for _, v := range src.Vals {
			n += asInt(v)
		}
	}
	return n
}

// famName is one family's or kind's name as families.name_families/name_groups give it.
type famName struct{ Name, Description, NamedBy string }

const famNamePrompt = `These {n} UFO/UAP reports were grouped together because they describe similar things. Name the ` +
	`group by what the reports describe — appearance, behaviour, setting — in at most 8 plain words (e.g. "groups of ` +
	`orange lights drifting slowly at night", "daytime metallic disc seen from a car"). Don't speculate about causes ` +
	`or say whether they were explained. Then one sentence describing what these reports have in common.

Most characteristic terms: {terms}

Most typical reports:
{examples}
{siblings}
Reply with JSON only: {"name": "...", "description": "..."}`

const famSiblings = `
Related groups (same broad kind), by their terms. Make the name say what sets THIS group apart from them, and
don't reuse another group's wording:
{lines}
`

const famGroupPrompt = `These report families form one broad kind of UFO/UAP report. Name the kind in at most 5 plain words by what is seen (e.g. "orange lights and orbs", "landings and occupants", "aircrew encounters"), and one sentence on what the families share. Don't speculate about causes.

Families:
{lines}

Reply with JSON only: {"name": "...", "description": "..."}`

// famReadableTerm is name_families.readable: the field prefixes spelt out, underscores as spaces.
func famReadableTerm(t string) string {
	for _, p := range [][2]string{{"shape_", "shape: "}, {"part_", "part of day: "}, {"dur_", "duration: "},
		{"obj_", "objects: "}, {"sensor_", "sensor: "}, {"_", " "}} {
		t = strings.ReplaceAll(t, p[0], p[1])
	}
	return t
}

func famReadableList(ts []string, n int) string {
	ts = ts[:min(n, len(ts))]
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = famReadableTerm(t)
	}
	return strings.Join(out, ", ")
}

// famNameFamilies is families.name_families: one call per family (4 at a time), temperature 0, 4000 tokens,
// usage kind "families", llm._retry(attempts=3, base=10); no usable name falls back to the top terms, labelled.
func famNameFamilies(ctx context.Context, env *Env, res *FamResult, model string, concurrency int) (map[int]famName, error) {
	if env.modelProblem(ctx, model) != "" { // no calls that cannot succeed: every family by its top terms
		env.Say("named from top terms; choose a chat model to get proper names (System → Models)")
		out := map[int]famName{}
		for _, lab := range famStatsOrder(res) {
			terms := res.Top[lab][:min(4, len(res.Top[lab]))]
			rd := make([]string, len(terms))
			for i, t := range terms {
				rd[i] = famReadableTerm(t)
			}
			out[lab] = famName{strings.Join(rd, " · "), "", "top terms (no chat model is ready)"}
		}
		return out, nil
	}
	ref, err := env.resolve(ctx, model)
	if err != nil {
		return nil, err
	}
	env.model()
	byID := map[int64]*ftRow{}
	for _, r := range res.Rows {
		byID[r.ID] = r
	}
	order := famStatsOrder(res)
	out := map[int]famName{}
	var mu sync.Mutex
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, lab := range order {
		st := res.Stats[lab]
		var ex []string
		if l, ok := pyObjGet(st, "examples").([]any); ok {
			for _, v := range l {
				id := asInt64(v)
				s := ""
				if r := byID[id]; r != nil {
					s = strings.ReplaceAll(sv(r.Summary), "\n", " ")
				}
				ex = append(ex, "- "+Trunc(s, 220))
			}
		}
		var sib []int
		if len(res.Groups) > 0 {
			for _, o := range order {
				if o != lab && res.Groups[o] == res.Groups[lab] {
					sib = append(sib, o)
				}
			}
		}
		sibText := ""
		if len(sib) > 0 {
			var lines []string
			for _, o := range sib[:min(12, len(sib))] {
				lines = append(lines, "- "+famReadableList(res.Top[o], 8))
			}
			sibText = strings.ReplaceAll(famSiblings, "{lines}", strings.Join(lines, "\n"))
		}
		prompt := strings.NewReplacer("{n}", fmt.Sprint(famSize(st)), "{terms}", famReadableList(res.Top[lab], 15),
			"{examples}", strings.Join(ex, "\n"), "{siblings}", sibText).Replace(famNamePrompt)
		wg.Add(1)
		go func(lab int, prompt string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var ans jdict
			fail := ""
			raw, err := retry(ctx, 3, 10, func() (string, error) {
				return env.complete(ctx, ref, prompt, call{Temp: 0, MaxTokens: 4000, Kind: "families"})
			})
			if err == nil && PyStrip(raw) != "" {
				ans, err = jsonObject(raw)
			}
			if err != nil {
				fail, ans = pyExc(err), nil
			}
			name := Trunc(strings.Join(PyFields(jOrStr(ans.g("name"))), " "), 90)
			var n famName
			if name != "" {
				n = famName{name, Trunc(strings.Join(PyFields(jOrStr(ans.g("description"))), " "), 400), "model (" + ref.Label() + ")"}
			} else {
				terms := res.Top[lab][:min(4, len(res.Top[lab]))]
				rd := make([]string, len(terms))
				for i, t := range terms {
					rd[i] = famReadableTerm(t)
				}
				why := ""
				if fail != "" {
					why = ": " + fail
				}
				n = famName{strings.Join(rd, " · "), "", "top terms (the model gave no name" + why + ")"}
			}
			mu.Lock()
			out[lab] = n
			mu.Unlock()
		}(lab, prompt)
	}
	wg.Wait()
	return out, nil
}

// famNameGroups is families.name_groups: each broad kind named from its families' names and sizes.
func famNameGroups(ctx context.Context, env *Env, res *FamResult, names map[int]famName, model string) (map[int]famName, error) {
	noModel := env.modelProblem(ctx, model) != ""
	ref, err := env.resolve(ctx, model)
	if err != nil && !noModel {
		return nil, err
	}
	env.model()
	by := map[int][]int{}
	var gorder []int
	for lab, g := range res.Groups {
		if _, ok := res.Stats[lab]; !ok {
			continue
		}
		if _, ok := by[g]; !ok {
			gorder = append(gorder, g)
		}
		by[g] = append(by[g], lab)
	}
	out := map[int]famName{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, g := range gorder {
		labs := append([]int(nil), by[g]...)
		sort.SliceStable(labs, func(i, j int) bool { return famSize(res.Stats[labs[i]]) > famSize(res.Stats[labs[j]]) })
		var lines []string
		for _, l := range labs {
			lines = append(lines, fmt.Sprintf("- %s (%s reports)", names[l].Name, Commas(famSize(res.Stats[l]))))
		}
		prompt := strings.ReplaceAll(famGroupPrompt, "{lines}", strings.Join(lines, "\n"))
		if noModel {
			out[g] = famName{names[labs[0]].Name, "", "its largest family (no chat model is ready)"}
			continue
		}
		wg.Add(1)
		go func(g int, labs []int, prompt string) {
			defer wg.Done()
			var ans jdict
			raw, err := retry(ctx, 3, 10, func() (string, error) {
				return env.complete(ctx, ref, prompt, call{Temp: 0, MaxTokens: 2000, Kind: "families"})
			})
			if err == nil && PyStrip(raw) != "" {
				ans, err = jsonObject(raw)
			}
			if err != nil {
				ans = nil
			}
			name := Trunc(strings.Join(PyFields(jOrStr(ans.g("name"))), " "), 60)
			var n famName
			if name != "" {
				n = famName{name, Trunc(strings.Join(PyFields(jOrStr(ans.g("description"))), " "), 300), "model (" + ref.Label() + ")"}
			} else {
				first, ok := names[labs[0]]
				fn := first.Name
				if !ok {
					fn = fmt.Sprintf("kind %d", g+1)
				}
				n = famName{fn, "", "its largest family (the model gave no name)"}
			}
			mu.Lock()
			out[g] = n
			mu.Unlock()
		}(g, labs, prompt)
	}
	wg.Wait()
	return out, nil
}

// pyDumps is json.dumps(v) (Python's default separators and ensure_ascii).
func pyDumps(v any) string {
	var b strings.Builder
	w := bufio.NewWriter(&b)
	writePyJSON(w, v)
	w.Flush()
	return b.String()
}

// famStore is families.store: the previous families replaced by this run in one transaction; then the model
// file for the run (and the older runs' files of this database removed). Returns the run id.
func famStore(ctx context.Context, env *Env, res *FamResult, names, groupNames map[int]famName) (int64, error) {
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	for _, q := range []string{"DELETE FROM sighting_family_neighbors", "DELETE FROM sighting_family", "DELETE FROM report_family_runs"} {
		if _, err := tx.Exec(ctx, q); err != nil {
			return 0, err
		}
	}
	var sil any
	if len(res.Scores) > 0 {
		if v, ok := res.Scores[res.K]; ok {
			sil = float32(v)
		}
	}
	silh := pyObj{}
	for _, c := range sortedKeysInt(res.Scores) {
		silh.Keys = append(silh.Keys, fmt.Sprint(c))
		silh.Vals = append(silh.Vals, pyRound(res.Scores[c], 4))
	}
	notes := pyObj{Keys: []string{"silhouettes", "fit_rows", "nuforc_in_fit", "k_fitted", "merged"},
		Vals: []any{silh, int64(res.FitRows), int64(res.NuforcFit), int64(res.KFitted), int64(res.Merged)}}
	params := pyDumps(res.Params)
	var run int64
	if err := tx.QueryRow(ctx, "INSERT INTO report_family_runs(params,k,silhouette,n_rows,n_clustered,seconds,notes) "+
		"VALUES($1::jsonb,$2,$3,$4,$5,$6,$7::jsonb) RETURNING id", params, res.K, sil, res.NRows, res.NClustered,
		float32(res.Seconds), pyDumps(notes)).Scan(&run); err != nil {
		return 0, err
	}
	groups := res.Groups
	if len(groups) == 0 {
		groups = make([]int, res.K)
		for i := range groups {
			groups[i] = i
		}
	}
	order := famStatsOrder(res)
	gsize := map[int]int{}
	for _, lab := range order {
		gsize[groups[lab]] += famSize(res.Stats[lab])
	}
	gs := make([]int, 0, len(gsize))
	for g := range gsize {
		gs = append(gs, g)
	}
	sort.Ints(gs)
	for _, g := range gs {
		gn, ok := groupNames[g]
		if !ok {
			gn = famName{Name: fmt.Sprintf("kind %d", g+1)}
		}
		if _, err := tx.Exec(ctx, "INSERT INTO report_family_groups(run_id,idx,name,description,named_by,size) VALUES($1,$2,$3,$4,$5,$6)",
			run, g, gn.Name, gn.Description, gn.NamedBy, gsize[g]); err != nil {
			return 0, err
		}
	}
	famID := map[int]int64{}
	for _, lab := range order {
		st := res.Stats[lab]
		nm, ok := names[lab]
		if !ok {
			nm = famName{Name: fmt.Sprintf("family %d", lab+1)}
		}
		top := make([]any, len(res.Top[lab]))
		for i, t := range res.Top[lab] {
			top[i] = t
		}
		var stab any
		if len(res.Stability) > 0 {
			stab = float32(res.Stability[lab])
		}
		var id int64
		if err := tx.QueryRow(ctx, "INSERT INTO report_families(run_id,idx,name,description,named_by,size,top_terms,stats,x,y,method,"+
			"group_idx,stability) VALUES($1,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,$9,$10,$11::jsonb,$12,$13) RETURNING id",
			run, lab, nm.Name, nm.Description, nm.NamedBy, famSize(st), pyDumps(top), pyDumps(st),
			float32(res.XY[lab][0]), float32(res.XY[lab][1]), params, groups[lab], stab).Scan(&id); err != nil {
			return 0, err
		}
		famID[lab] = id
	}
	recs := make([][]any, len(res.Rows))
	for i, r := range res.Rows {
		f := res.Flags[i]
		recs[i] = []any{r.ID, famID[res.Labels[i]], float32(res.Dist[i]), float32(f.Typicality), f.Outlier, f.Resembles}
	}
	if _, err := tx.CopyFrom(ctx, []string{"sighting_family"}, []string{"sighting_id", "family_id", "distance", "typicality",
		"outlier", "resembles_explained"}, pgx.CopyFromRows(recs)); err != nil {
		return 0, err
	}
	var nb [][]any
	pos := make([]int, 0, len(res.Neighbors))
	for i := range res.Neighbors {
		pos = append(pos, i)
	}
	sort.Ints(pos)
	for _, i := range pos {
		for k, n := range res.Neighbors[i] {
			nb = append(nb, []any{res.Rows[i].ID, res.Rows[n.Pos].ID, k + 1, float32(n.Sim)})
		}
	}
	if len(nb) > 0 {
		if _, err := tx.CopyFrom(ctx, []string{"sighting_family_neighbors"}, []string{"sighting_id", "neighbor_id", "rank", "sim"},
			pgx.CopyFromRows(nb)); err != nil {
			return 0, err
		}
	}
	var db string
	if err := tx.QueryRow(ctx, "SELECT current_database()").Scan(&db); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	if m := res.Model; m != nil {
		if err := famSaveRunModel(env.Workspace, db, run, m, res.Labels, famID); err != nil {
			return run, err
		}
	}
	return run, nil
}

// famSaveRunModel is families.save_model in the Go format: the family ids per label, the newest run's file
// only (older runs' files of the database are removed).
func famSaveRunModel(ws, db string, run int64, m *FamModel, labels []int, famID map[int]int64) error {
	m.DB, m.RunID = db, run
	m.FamilyIDs = make([]int64, m.K)
	for l := 0; l < m.K; l++ {
		m.FamilyIDs[l] = famID[l]
	}
	m.Labels = labels
	path := FamModelPath(ws, db, run)
	old, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "families-"+db+"-run*.json.gz"))
	if err := FamSaveModel(path, m); err != nil {
		return err
	}
	for _, f := range old {
		if f != path {
			os.Remove(f)
		}
	}
	return nil
}
