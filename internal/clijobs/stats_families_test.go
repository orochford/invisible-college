package clijobs

// Report families: Go against Python on throwaway databases. Python builds the families (`families --rebuild`, canned
// names), its saved model is converted to the Go file (scripts/families_model_to_go.py), and then the two read it:
// the reader's neighbours (worker_api.neighbours against FamNeighbours) and placing new reports (`families
// --assign` against famAssignNew). With DIXIE_PARITY_SOURCE, a sample of real reports is used instead of the seed.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"dixie/internal/stats"
)

var famReplies = []canned{
	{Needle: "Name the group", Reply: `{"name": "A family", "description": "Reports alike."}`},
	{Needle: "Name the kind", Reply: `{"name": "A kind", "description": "Families alike."}`},
}

var famThemes = [][]string{
	{"orange", "orbs", "drifting", "slowly", "silent", "glowing", "formation", "fading", "lantern-like", "evening"},
	{"metallic", "disc", "hovering", "daylight", "reflective", "spinning", "dome", "silver", "shiny", "rim"},
	{"triangle", "black", "huge", "three", "lights", "corners", "humming", "low", "overhead", "craft"},
	{"string", "lights", "line", "moving", "single", "file", "evenly", "spaced", "train", "dots"},
	{"landing", "beings", "occupants", "short", "figures", "craft", "ground", "traces", "burned", "grass"},
	{"fireball", "green", "streak", "trail", "falling", "fast", "bright", "flash", "breaking", "sparks"},
}

var famFrench = []string{"lumiere orange silencieuse immobile dans le ciel puis disparait", "boule lumineuse rouge vitesse rapide " +
	"trainee", "disque metallique brillant stationnaire au-dessus de la route", "triangle avec trois lumieres blanches silencieux " +
	"au-dessus des maisons"}

// seedFamilies writes n reports (ids from first), spread over the themes, sources and outcomes.
func seedFamilies(t *testing.T, d *tdb, first, n int, seed uint64) {
	if first == 1 {
		d.exec(t, `INSERT INTO collections(id, name, slug, kind) VALUES (1, 'NUFORC', 'nuforc', 'records'),
			(2, 'GEIPAN cases', 'geipan', 'records'), (3, 'Project Blue Book', 'bluebook', 'records'), (4, 'Books', 'books', 'books')`)
		d.exec(t, `INSERT INTO documents(id, title, source, collection_id) VALUES (1, 'NUFORC catalogue', 'catalog://nuforc', 1),
			(2, 'GEIPAN', 'geipan://cases', 2), (3, 'Blue Book', 'bluebook://index', 3), (4, 'A book', 'book.pdf', 4),
			(5, 'Loose notes', 'notes.txt', NULL)`)
	}
	rng := rand.New(rand.NewPCG(seed, 99))
	shapes := []string{"light", "Disk", "", "triangle", "fireball", "orb", "cigar"}
	outcomes := []string{"", "unresolved", "insufficient data", "resolved", "hoax", "Unidentified"}
	expl := []string{"balloon", "aircraft", "Venus", "satellite", "meteor", ""}
	places := []string{"Phoenix, Arizona", "Seattle", "Lyon", "Rendlesham Forest", "Tinley Park", ""}
	countries := []string{"USA", "United States", "France", "UK", "", "unknown"}
	q := func(s string) string {
		if s == "" {
			return "NULL"
		}
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	var vals []string
	for i := 0; i < n; i++ {
		id := first + i
		ti := rng.IntN(len(famThemes))
		th := famThemes[ti]
		doc := []int{1, 1, 1, 2, 3, 4, 5}[rng.IntN(7)]
		var words []string
		for w := 0; w < 4+rng.IntN(9); w++ {
			words = append(words, th[rng.IntN(len(th))])
		}
		if rng.IntN(3) == 0 { // a word from another theme
			o := famThemes[rng.IntN(len(famThemes))]
			words = append(words, o[rng.IntN(len(o))])
		}
		place := places[rng.IntN(len(places))]
		summary := "I saw " + strings.Join(words, " ") + " near " + place + " moving north."
		switch {
		case doc == 2:
			summary = famFrench[rng.IntN(len(famFrench))] + ". Le GEIPAN classe le cas en C."
		case doc == 3 && rng.IntN(2) == 0:
			summary = fmt.Sprintf("Project Blue Book case file %d: %s, unidentified", id, place)
		case rng.IntN(25) == 0:
			summary = "Short note."
		}
		out := outcomes[rng.IntN(len(outcomes))]
		if ti == 5 { // fireballs: mostly explained, so unexplained ones near the centre "resemble explained"
			out = []string{"resolved", "resolved", "resolved", "resolved", "unresolved"}[rng.IntN(5)]
		}
		ex := ""
		if out == "resolved" {
			ex = expl[rng.IntN(len(expl))]
		}
		year := 1950 + rng.IntN(74)
		date := fmt.Sprintf("%d-%02d-%02d", year, 1+rng.IntN(12), 1+rng.IntN(28))
		if rng.IntN(5) == 0 {
			date = fmt.Sprintf("%d", year)
		}
		review := ""
		if rng.IntN(40) == 0 {
			review = "dropped"
		}
		sensors := []string{"'{}'", "'{visual}'", "'{radar}'", "'{visual,photo}'"}[rng.IntN(4)]
		vals = append(vals, fmt.Sprintf("(%d, %d, %d, %s, %d, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s)", id, doc, rng.IntN(5), q(date),
			year, q([]string{"21:30", "dusk", "", "03h15", "noon"}[rng.IntN(5)]), q(place), q(countries[rng.IntN(len(countries))]),
			q([]string{"5 minutes", "", "an hour", "30 seconds"}[rng.IntN(4)]), q([]string{"3", "", "one", "many"}[rng.IntN(4)]),
			q(shapes[rng.IntN(len(shapes))]), sensors, q(out), q(ex), q(summary), q(review)))
	}
	d.exec(t, `INSERT INTO sightings(id, document_id, page_idx, date, year, time_of_day, location, country, duration,
		object_count, shape, sensors, outcome, explanation, summary, review) VALUES `+strings.Join(vals, ",\n"))
	fixSequences(t, d, "sightings", "documents", "collections")
}

// copyFamilySample copies about n real reports (every k-th describable one, NUFORC thinned) from the source.
func copyFamilySample(t *testing.T, d *tdb, n int) ([]int64, bool) {
	src := sourceDB(t)
	if src == nil {
		return nil, false
	}
	ctx := context.Background()
	rs, err := src.Query(ctx, "SELECT id FROM sightings WHERE review IS DISTINCT FROM 'dropped' ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var all []int64
	for rs.Next() {
		var id int64
		rs.Scan(&id)
		all = append(all, id)
	}
	rs.Close()
	step := max(1, len(all)/n)
	var ids []int64
	for i := 0; i < len(all); i += step {
		ids = append(ids, all[i])
	}
	idList := "(SELECT unnest($1::int[]))"
	copyRowsFrom(t, src, d, "collections", "SELECT * FROM collections")
	copyRowsFrom(t, src, d, "documents", "SELECT id, title, source, collection_id, published, author, kind FROM documents WHERE id IN "+
		"(SELECT document_id FROM sightings WHERE id IN "+idList+")", ids)
	got := copyRowsFrom(t, src, d, "sightings", "SELECT id, document_id, page_idx, date, year, time_of_day, location, region, country, "+
		"lat, lon, geo_precision, duration, object_count, shape, color, sensors, outcome, explanation, summary, review FROM sightings "+
		"WHERE id IN "+idList, ids)
	fixSequences(t, d, "sightings", "documents", "collections")
	t.Logf("copied %d real reports", got)
	return ids, true
}

// famPyModel converts Python's saved model of the latest run to the Go file; returns the database name and run.
func famPyModel(t *testing.T, d *tdb) (string, int64) {
	var db string
	var run int64
	if err := d.Pool.QueryRow(context.Background(), "SELECT current_database(), max(id) FROM report_family_runs").Scan(&db, &run); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	src := filepath.Join(home, ".cache", "dixie", "families", fmt.Sprintf("%s-run%d.joblib", db, run))
	t.Cleanup(func() { os.Remove(src) })
	cmd := exec.Command(venvPython(t), "-I", filepath.Join(repoDir(), "scripts", "families_model_to_go.py"), src,
		FamModelPath(d.WS, db, run))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("convert: %v\n%s", err, out)
	}
	return db, run
}

type famRow struct {
	fam                int64
	dist, typ          float64
	outlier, resembles bool
	later              bool
	nb                 string
}

func famSnapshot(t *testing.T, d *tdb) map[int64]famRow {
	out := map[int64]famRow{}
	rs, err := d.Pool.Query(context.Background(), `SELECT f.sighting_id, f.family_id, f.distance, f.typicality, f.outlier,
		f.resembles_explained, f.assigned_later, coalesce((SELECT string_agg(n.neighbor_id || ':' || round(n.sim::numeric, 5), ','
		ORDER BY n.rank) FROM sighting_family_neighbors n WHERE n.sighting_id = f.sighting_id), '')
		FROM sighting_family f`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	for rs.Next() {
		var id int64
		var r famRow
		if err := rs.Scan(&id, &r.fam, &r.dist, &r.typ, &r.outlier, &r.resembles, &r.later, &r.nb); err != nil {
			t.Fatal(err)
		}
		out[id] = r
	}
	return out
}

func testFamiliesParity(t *testing.T, d *tdb, newFirst, newN int, real bool) {
	ctx := context.Background()
	out := runPyStats(t, d, famReplies, false, "families", "--rebuild", "--k", "6")
	t.Logf("python families --rebuild: %s", strings.TrimSpace(out))
	db, run := famPyModel(t, d)
	m, err := FamLoadModel(FamModelPath(d.WS, db, run))
	if err != nil {
		t.Fatal(err)
	}
	// the stored labels are the model's (Python placed every row with the same centres)
	stored := famSnapshot(t, d)
	if len(stored) != len(m.IDs) {
		t.Fatalf("%d stored rows, %d in the model", len(stored), len(m.IDs))
	}
	// the reader's neighbours: worker_api.neighbours against FamNeighbours, for every row, n=3 and n=7
	for _, n := range []int{3, 7} {
		py := runPythonScript(t, d, nil, fmt.Sprintf(`
import asyncio, asyncpg, json, os
from dixie import families as fm
from dixie.worker_api import neighbours
async def main():
    c = await asyncpg.connect(os.environ["DATABASE_URL"])
    rows = [dict(r) for r in await c.fetch(fm.SQL)]
    idx = {r["sighting_id"]: r["idx"] for r in await c.fetch("SELECT f.sighting_id, rf.idx FROM sighting_family f JOIN report_families rf ON rf.id = f.family_id")}
    await c.close()
    rows = json.loads(json.dumps(rows, default=str))
    print(json.dumps({str(k): v for k, v in neighbours(%q, %d, rows, idx, %d).items()}))
asyncio.run(main())
`, db, run, n))
		var want map[string][]int64
		if err := json.Unmarshal([]byte(strings.TrimSpace(py)), &want); err != nil {
			t.Fatalf("%v: %s", err, py)
		}
		dicts, err := queryDicts(ctx, d.Pool, famSQL)
		if err != nil {
			t.Fatal(err)
		}
		var rowsJSON []map[string]any
		b, _ := json.Marshal(dicts)
		json.Unmarshal(b, &rowsJSON)
		idx := map[int64]int{}
		rs, err := d.Pool.Query(ctx, "SELECT f.sighting_id, rf.idx FROM sighting_family f JOIN report_families rf ON rf.id = f.family_id")
		if err != nil {
			t.Fatal(err)
		}
		for rs.Next() {
			var id int64
			var l int
			rs.Scan(&id, &l)
			idx[id] = l
		}
		rs.Close()
		got, err := FamNeighbours(d.WS, db, run, rowsJSON, idx, n)
		if err != nil {
			t.Fatal(err)
		}
		same, tied := 0, 0
		for k, w := range want {
			id, _ := strconv.ParseInt(k, 10, 64)
			g := got[id]
			if fmt.Sprint(g) == fmt.Sprint(w) {
				same++
				continue
			}
			if famTiedSwap(m, rowsJSON, id, g, w) {
				tied++
				continue
			}
			t.Errorf("neighbours of %d (n=%d): go %v, python %v", id, n, g, w)
		}
		if len(got) != len(want) {
			t.Errorf("neighbours for %d rows in Go, %d in Python", len(got), len(want))
		}
		t.Logf("neighbours n=%d: %d rows, identical %d, differing only among equally similar reports %d", n, len(want), same, tied)
	}
	// placing new reports: Go first (then undone), then Python, on the same rows
	if real {
		addHeld(t, d)
	} else {
		seedFamilies(t, d, newFirst, newN, 7)
	}
	var lines []string
	env := &Env{Pool: d.Pool, Workspace: d.WS, Repo: repoDir(), DSN: d.DSN, say: func(s string) { lines = append(lines, s) }}
	res, err := famAssignNew(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	goRows := famSnapshot(t, d)
	d.exec(t, "DELETE FROM sighting_family_neighbors WHERE sighting_id IN (SELECT sighting_id FROM sighting_family WHERE assigned_later)")
	d.exec(t, "DELETE FROM sighting_family WHERE assigned_later")
	pyOut := runPyStats(t, d, nil, false, "families", "--assign")
	pyRows := famSnapshot(t, d)
	pyLines := strings.Split(strings.TrimSpace(pyOut), "\n")
	if len(lines) == 0 || pyLines[0] != lines[0] {
		t.Errorf("first line: go %q, python %q", lines, pyLines)
	}
	if gres := jsonRound(res); fmt.Sprint(gres) == "" {
		t.Errorf("no result")
	}
	nLater, nNb := 0, 0
	for id, p := range pyRows {
		g, ok := goRows[id]
		if !ok {
			t.Errorf("%d placed by Python only", id)
			continue
		}
		if !p.later {
			continue
		}
		nLater++
		if p.nb != "" {
			nNb++
		}
		if g.fam != p.fam || math.Abs(g.dist-p.dist) > 1e-6 || math.Abs(g.typ-p.typ) > 1e-9 || g.outlier != p.outlier ||
			g.resembles != p.resembles || g.nb != p.nb || !g.later {
			t.Errorf("%d: go %+v, python %+v", id, g, p)
		}
	}
	if len(goRows) != len(pyRows) {
		t.Errorf("%d rows after Go's placing, %d after Python's", len(goRows), len(pyRows))
	}
	t.Logf("placed later: %d (%d with explained neighbours); go %q / python %q; result %s", nLater, nNb, lines,
		pyLines, func() string { b, _ := json.Marshal(jsonRound(res)); return string(b) }())
	if nLater == 0 {
		t.Fatal("nothing was placed")
	}
}

// famTiedSwap reports whether two neighbour lists differ only in the order of equally similar reports (numpy's
// argsort is unstable; Go keeps the model's order).
func famTiedSwap(m *FamModel, rows []map[string]any, id int64, a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	var row *ftRow
	for _, o := range rows {
		if r := famRowFromJSON(o); r.ID == id {
			row = r
		}
	}
	if row == nil {
		return false
	}
	_, z := m.Vectorise([]*ftRow{row})
	if len(z) == 0 {
		return false
	}
	pos := map[int64]int{}
	for p, x := range m.IDs {
		pos[x] = p
	}
	sim := func(x int64) float64 { p := pos[x]; return dot32(z[0], m.Z[p*m.D:(p+1)*m.D]) }
	for i := range a {
		if math.Abs(sim(a[i])-sim(b[i])) > 1e-6 {
			return false
		}
	}
	return true
}

func TestFamiliesParity(t *testing.T) {
	d := newDB(t)
	seedFamilies(t, d, 1, 700, 1)
	testFamiliesParity(t, d, 701, 120, false)
}

func TestFamiliesParityRealSample(t *testing.T) {
	d := newDB(t)
	ids, ok := copyFamilySample(t, d, 3000)
	if !ok {
		t.Skip("DIXIE_PARITY_SOURCE not set")
	}
	// hold back the newest 200 for --assign
	sort.Slice(ids, func(a, b int) bool { return ids[a] < ids[b] })
	held := ids[max(0, len(ids)-200):]
	cols := "id, document_id, page_idx, date, year, time_of_day, location, region, country, lat, lon, geo_precision, " +
		"duration, object_count, shape, color, sensors, outcome, explanation, summary, review"
	d.exec(t, "CREATE TABLE held_sightings AS SELECT "+cols+" FROM sightings WHERE id = ANY($1::int[])", held)
	d.exec(t, "CREATE TABLE held_sky AS SELECT * FROM sky_checks WHERE false")
	d.exec(t, "CREATE TABLE held_es AS SELECT * FROM event_sightings WHERE false")
	d.exec(t, "DELETE FROM sightings WHERE id = ANY($1::int[])", held)
	testFamiliesParity(t, d, 0, 0, true)
}

func TestFamiliesModelFileRoundTrip(t *testing.T) {
	var rows []*ftRow
	rng := rand.New(rand.NewPCG(5, 6))
	coll := []string{"NUFORC", "Books", "GEIPAN cases"}
	for i := 0; i < 400; i++ {
		th := famThemes[i%len(famThemes)]
		var w []string
		for k := 0; k < 6+rng.IntN(5); k++ {
			w = append(w, th[rng.IntN(len(th))])
		}
		s := strings.Join(w, " ")
		sh := []string{"disc", "light", "triangle"}[rng.IntN(3)]
		out := []string{"resolved", "unresolved", ""}[rng.IntN(3)]
		c := coll[rng.IntN(2)]
		rows = append(rows, &ftRow{ID: int64(i + 1), Summary: &s, Shape: &sh, Outcome: &out, Coll: c})
	}
	res, err := FamFit(rows, 6, 0, 42, nil)
	if err != nil {
		t.Fatal(err)
	}
	FamMark(res)
	if res.K != 6 || len(res.Labels) != len(res.Rows) {
		t.Fatalf("k=%d, %d labels for %d rows", res.K, len(res.Labels), len(res.Rows))
	}
	a, b := map[int64]int{}, map[int64]int{}
	for i, r := range res.Rows {
		a[r.ID] = res.Labels[i]
		b[r.ID] = int(r.ID-1) % len(famThemes)
	}
	t.Logf("themes recovered: NMI %.3f", nmiOf(a, b))
	res.Model.DB, res.Model.RunID, res.Model.FamilyIDs = "x", 3, []int64{10, 11, 12, 13, 14, 15}
	path := FamModelPath(t.TempDir(), "x", 3)
	if err := FamSaveModel(path, res.Model); err != nil {
		t.Fatal(err)
	}
	m, err := FamLoadModel(path)
	if err != nil {
		t.Fatal(err)
	}
	keep, z := m.Vectorise(rows)
	for i, r := range keep {
		l, _ := m.Nearest(z[i])
		if l != res.Labels[i] || r.ID != res.Rows[i].ID {
			t.Fatalf("row %d: reloaded label %d, fitted %d", r.ID, l, res.Labels[i])
		}
	}
	idx := map[int64]int{1: res.Labels[0], 2: res.Labels[1]}
	got := m.Similar(rows[:2], idx, 3)
	if len(got[1]) != 3 || got[1][0] == 1 {
		t.Fatalf("similar: %v", got)
	}
}

func nmiOf(a, b map[int64]int) float64 { return stats.NMI(a, b) }
