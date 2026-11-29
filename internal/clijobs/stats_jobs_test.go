package clijobs

// Parity of the three statistics commands (flaps, graph-communities, resemblance) with Python, on throwaway
// databases: the same command line through `python -m dixie` (with the fake model, under a memory cap) and
// through Go, then the stored rows, printed lines and model calls compared. flaps is compared exactly;
// graph-communities exactly on a graph whose communities are unambiguous, and by structure on a real sample
// (Louvain is randomised in both and its ids differ by design); resemblance within the solver's tolerance
// (sklearn stops early, docs/stats-comparison.md).
//
// The real-data tests copy a sample read-only from DIXIE_PARITY_SOURCE (a profile database's DSN) and are
// skipped without it.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"dixie/internal/stats"
)

// capPython runs the Python side under a memory cap (systemd-run --user --scope -p MemoryMax=1500M) where
// systemd-run is available; the scope keeps the environment and working directory.
func capPython(cmd *exec.Cmd) {
	p, err := exec.LookPath("systemd-run")
	if err != nil || os.Getenv("DIXIE_TEST_NO_SCOPE") != "" {
		return
	}
	cmd.Args = append([]string{p, "--user", "--scope", "-q", "-p", "MemoryMax=1500M", cmd.Path}, cmd.Args[1:]...)
	cmd.Path = p
}

// runPyStats runs `python -m dixie argv...` on the test database with the fake model's replies; it returns
// stdout, or the error text with wantErr.
func runPyStats(t *testing.T, d *tdb, replies []canned, wantErr bool, argv ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	js, _ := json.Marshal(argv)
	cmd := pyCmd(ctx, t, d, pyFakeModel(replies)+fmt.Sprintf("sys.argv = ['dixie'] + %s\nrunpy.run_module('dixie', run_name='__main__')\n", js))
	capPython(cmd)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if wantErr {
		if err == nil {
			t.Fatalf("python %v: no error\n%s", argv, out.String())
		}
		return errb.String()
	}
	if err != nil {
		t.Fatalf("python %v: %v\n%s\n%s", argv, err, out.String(), errb.String())
	}
	return out.String()
}

// runGoStats runs the Go command with the fake model; it returns the printed lines and the job result.
func runGoStats(t *testing.T, d *tdb, f *fakeModel, argv ...string) (string, map[string]any, error) {
	t.Helper()
	var lines []string
	env := &Env{Pool: d.Pool, Workspace: d.WS, Repo: repoDir(), DSN: d.DSN, say: func(m string) { lines = append(lines, m) }}
	if f != nil {
		env = f.env(d, &lines)
	}
	res, err := Run(context.Background(), env, argv)
	return strings.Join(lines, "\n") + "\n", res, err
}

func mustGo(t *testing.T, d *tdb, f *fakeModel, argv ...string) (string, map[string]any) {
	t.Helper()
	out, res, err := runGoStats(t, d, f, argv...)
	if err != nil {
		t.Fatalf("go %v: %v\n%s", argv, err, out)
	}
	return out, res
}

// timings masks what differs from run to run: durations and run ids.
var timingRe = regexp.MustCompile(`(in |; |, )\d+(\.\d+)? ?s\b|\brun \d+\b`)

func maskTimings(s string) string { return timingRe.ReplaceAllString(s, "${1}<t>") }

// without returns a copy of the rows without these columns.
func without(rs []map[string]any, cols ...string) []map[string]any {
	out := make([]map[string]any, len(rs))
	for i, r := range rs {
		c := map[string]any{}
		for k, v := range r {
			c[k] = v
		}
		for _, k := range cols {
			delete(c, k)
		}
		out[i] = c
	}
	return out
}

func asF(v any) float64 { f, _ := v.(float64); return f }
func asMap(v any) map[string]any {
	switch x := v.(type) {
	case map[string]any:
		return x
	case string:
		var m map[string]any
		json.Unmarshal([]byte(x), &m)
		return m
	}
	return nil
}

// ── arguments and routing ─────────────────────────────────────────────────────────────────────────────────

func TestStatsCommandsRoute(t *testing.T) {
	for argv, goes := range map[string]bool{"flaps": true, "flaps --rebuild --eps-km 25 --eps-days 1": true,
		"flaps --no-names --model big": true, "resemblance": true, "resemblance --train": true, "resemblance --score": true,
		"graph-communities": true, "graph-communities --rebuild --types person,org --no-names": true} {
		if got := Route(PyFields(argv)); got != goes {
			t.Errorf("Route(%q) = %v", argv, got)
		}
	}
}

func TestStatsArgErrorsMatchPython(t *testing.T) {
	py := venvPython(t)
	cases := [][]string{{"flaps", "--eps-km", "x"}, {"flaps", "--eps-days", "1.5"}, {"flaps", "--eps"}, {"flaps", "x"},
		{"flaps", "--eps-km=12.5", "--no"}, {"resemblance", "--tr", "--sc"}, {"resemblance", "--foo"},
		{"graph-communities", "--types"}, {"graph-communities", "--re", "--no-n"}, {"graph-communities", "--model"}}
	in, _ := json.Marshal(cases)
	cmd := exec.Command(py, "-c", `
import argparse, json, sys
from dixie import cli
class P(argparse.ArgumentParser):
    def error(self, m): raise ValueError(f"{self.prog}: {m}")
out = []
for argv in json.loads(sys.stdin.read()):
    try:
        cli.build_parser(P).parse_args(argv); out.append("")
    except ValueError as e:
        out.append(f"ValueError: {e}")
print(json.dumps(out))
`)
	cmd.Dir = repoDir()
	cmd.Stdin = strings.NewReader(string(in))
	b, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	json.Unmarshal(b, &want)
	for i, argv := range cases {
		c := commands[argv[0]]
		_, perr := parse(c.Name, c.Opts, c.Pos, argv[1:])
		got := ""
		if perr != nil {
			got = errText(perr).Error()
		}
		if got != want[i] {
			t.Errorf("%v:\n py %q\n go %q", argv, want[i], got)
		}
	}
}

// ── flaps ─────────────────────────────────────────────────────────────────────────────────────────────────

// seedFlaps: a steady background of reports in four cities over 2008-2018, and four bursts: a catalogue
// burst (San Diego), a multi-source one (Phoenix), one on 4 July (Seattle) and one from a single document
// (Chicago), plus rows the scan must leave out.
func seedFlaps(t *testing.T, d *tdb) {
	d.exec(t, `INSERT INTO collections(id, name, slug, kind) VALUES (1, 'NUFORC', 'nuforc', 'records'),
		(2, 'MUFON', 'mufon', 'records')`)
	d.exec(t, `INSERT INTO documents(id, title, source, collection_id) VALUES (1, 'NUFORC catalogue', 'catalog://nuforc', 1),
		(2, 'MUFON cases', 'mufon.pdf', 2), (3, 'A letter', 'letter.pdf', 2), (4, 'GEIPAN', 'geipan://cases', NULL)`)
	type city struct {
		loc, region, country string
		lat, lon             float64
	}
	cities := []city{{"San Diego", "CA", "USA", 32.72, -117.16}, {"Phoenix", "AZ", "USA", 33.45, -112.07},
		{"Seattle", "WA", "United States", 47.61, -122.33}, {"Chicago", "IL", "USA", 41.88, -87.63}}
	shapes := []string{"light", "Disk", "", "triangle", "fireball"}
	outcomes := []string{"", "unexplained", "insufficient data", "balloon"}
	id := 0
	var vals []string
	add := func(doc int, date string, c city, dl, dn float64, shape, outcome, expl, summary, prec, review string) {
		id++
		q := func(s string) string {
			if s == "" {
				return "NULL"
			}
			return "'" + strings.ReplaceAll(s, "'", "''") + "'"
		}
		vals = append(vals, fmt.Sprintf("(%d, %d, %s, %s, %s, %s, %g, %g, %s, %s, %s, %s, %s, %s)", id, doc, q(date), q(c.loc),
			q(c.region), q(c.country), c.lat+dl, c.lon+dn, q(prec), q(shape), q(outcome), q(expl), q(summary), q(review)))
	}
	start := time.Date(2008, 1, 1, 0, 0, 0, 0, time.UTC)
	for ci, c := range cities {
		for k := 0; k < 200; k++ {
			day := start.AddDate(0, 0, k*20+ci*3)
			add(1, day.Format("2006-01-02"), c, float64(k%7)*0.01, float64(k%5)*-0.01, shapes[k%5], outcomes[k%4], "",
				fmt.Sprintf("Report %d:  a light   over %s\nmoving slowly", k, c.loc), "place", "")
		}
	}
	burst := func(n, doc int, date0 string, c city, shape, outcome, expl string) {
		d0, _ := time.Parse("2006-01-02", date0)
		for k := 0; k < n; k++ {
			add(doc, d0.AddDate(0, 0, k%3).Format("2006-01-02"), c, float64(k)*0.003, float64(k)*0.002, shape, outcome, expl,
				fmt.Sprintf("Witness %d saw %s lights over %s", k, shape, c.loc), "coordinates", "")
		}
	}
	burst(15, 1, "2015-11-03", cities[0], "light", "", "")
	burst(6, 1, "2012-03-13", cities[1], "triangle", "unexplained", "")
	burst(5, 2, "2012-03-13", cities[1], "Triangle", "unexplained", "")
	burst(9, 1, "2012-07-03", cities[2], "fireball", "explained", "fireworks")
	burst(7, 3, "2014-06-10", city{"Peoria", "IL", "USA", 40.69, -89.59}, "orb", "", "")
	// left out: dropped, imprecise place, partial date, impossible coordinates
	add(1, "2015-11-04", cities[0], 0, 0, "light", "", "", "dropped row", "place", "dropped")
	add(1, "2015-11-04", cities[0], 0, 0, "light", "", "", "region only", "region", "")
	add(1, "2015-11", cities[0], 0, 0, "light", "", "", "month only", "place", "")
	add(1, "2015-11-04", city{"Nowhere", "", "", 95, 10}, 0, 0, "", "", "", "bad latitude", "place", "")
	add(4, "2015-11-04", cities[0], 0, 0, "", "", "", "a GEIPAN row with no collection", "place", "")
	d.exec(t, `INSERT INTO sightings(id, document_id, date, location, region, country, lat, lon, geo_precision, shape, outcome,
		explanation, summary, review) VALUES `+strings.Join(vals, ",\n"))
	d.exec(t, `INSERT INTO events(id, date, year, place, n_reports, n_documents, n_collections) VALUES (1, '2015-11-03', 2015,
		'San Diego', 3, 1, 1)`)
	burstStart := 801
	d.exec(t, `INSERT INTO event_sightings(event_id, sighting_id) VALUES (1, $1), (1, $2), (1, $3)`, burstStart, burstStart+1, burstStart+2)
	fixSequences(t, d, "sightings", "documents", "collections", "events")
}

var flapReplies = []canned{
	{Needle: "Places: San Diego", Reply: `{"name": "Lights over San Diego,   California, November 2015", "description": "Bright  lights\nmoving slowly."}`},
	{Needle: "Places: Seattle", Reply: "```json\n{\"name\": \"Fireballs over Seattle, 4 July 2012\", \"description\": \"Orange lights.\"}\n```"},
	{Needle: "Places: Peoria", Reply: `{"description": "no name given"}`},
	{Needle: "Name this burst", Reply: `{"name": "Triangle reports, Phoenix, March 2012", "description": "Triangles."}`},
}

func flapKey(r map[string]any) string { return fmt.Sprint(r["start_date"], "|", r["place"], "|", r["n_reports"]) }

// flapSnapshot is the newest run's rows: the run, its flaps and their reports (keyed by flap, not id).
func flapSnapshot(t *testing.T, d *tdb) (map[string]any, []map[string]any, []map[string]any) {
	run := rows(t, d, "SELECT * FROM flap_runs ORDER BY id DESC LIMIT 1")
	if len(run) == 0 {
		t.Fatal("no flap run")
	}
	id := run[0]["id"]
	fl := rows(t, d, fmt.Sprintf("SELECT * FROM flaps WHERE run_id=%v", id))
	rep := rows(t, d, fmt.Sprintf("SELECT f.start_date, f.place, f.n_reports, r.sighting_id, r.typicality FROM flap_reports r "+
		"JOIN flaps f ON f.id=r.flap_id WHERE f.run_id=%v", id))
	return without(run, "id", "created_at", "seconds")[0], without(fl, "id", "run_id", "created_at"), rep
}

func testFlapsParity(t *testing.T, d *tdb, replies []canned, argvs [][]string, exactLines bool) {
	f := newFakeModel(t, d, replies)
	for _, argv := range argvs {
		d.exec(t, "DELETE FROM llm_usage")
		py := runPyStats(t, d, replies, false, argv...)
		pRun, pFlaps, pRep := flapSnapshot(t, d)
		pUse := usageRows(t, d)
		d.exec(t, "DELETE FROM llm_usage")
		if !strings.Contains(strings.Join(argv, " "), "--rebuild") { // the first build: Go starts from no run too
			d.exec(t, "DELETE FROM flap_runs")
		}
		gol, res := mustGo(t, d, f, argv...)
		gRun, gFlaps, gRep := flapSnapshot(t, d)
		gUse := usageRows(t, d)
		what := strings.Join(argv, " ")
		sameLines(t, what, maskTimings(py), maskTimings(gol))
		if !jsonEq(pRun, gRun) {
			t.Errorf("%s: flap_runs:\n py %v\n go %v", what, pRun, gRun)
		}
		sameRows(t, what+": flaps", pFlaps, gFlaps, flapKey)
		sameRows(t, what+": flap_reports", pRep, gRep, func(r map[string]any) string { return flapKey(r) + fmt.Sprint("|", r["sighting_id"]) })
		sameRows(t, what+": llm_usage", pUse, gUse, usageKey)
		if len(pFlaps) == 0 {
			t.Errorf("%s: no flaps found", what)
		}
		t.Logf("%s: %d flaps, %d reports in flaps, %d model calls; %s", what, len(pFlaps), len(pRep), len(f.requests()),
			strings.SplitN(py, "\n", 2)[0])
		// the job result: the same shape (the run id and the time differ)
		pres := pyJobResult(t, d, argv...)
		_, gres := mustGo(t, d, f, argv...)
		g := goJobResult(t, d, gres)
		for _, m := range []map[string]any{pres, g, res} {
			if r, ok := m["result"].(map[string]any); ok {
				delete(r, "run")
				delete(r, "seconds")
			}
			m["summary"] = maskTimings(fmt.Sprint(m["summary"]))
		}
		if !jsonEq(pres, g) {
			t.Errorf("%s: job result:\n py %v\n go %v", what, pres, g)
		}
	}
	// the listing (no --rebuild): the newest run, identical lines and result
	py := runPyStats(t, d, replies, false, "flaps")
	gol, _ := mustGo(t, d, f, "flaps")
	sameLines(t, "flaps (list)", py, gol)
	pres := pyJobResult(t, d, "flaps")
	_, gres := mustGo(t, d, f, "flaps")
	if g := goJobResult(t, d, gres); !jsonEq(pres, g) {
		t.Errorf("flaps (list): job result:\n py %v\n go %v", Trunc(fmt.Sprint(pres), 2000), Trunc(fmt.Sprint(g), 2000))
	}
	if n := rows(t, d, "SELECT count(*) AS n FROM flap_runs")[0]["n"]; asF(n) != 3 {
		t.Errorf("flap_runs kept: %v, want 3", n)
	}
}

func jsonEq(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	var u, v any
	json.Unmarshal(x, &u)
	json.Unmarshal(y, &v)
	return fmt.Sprint(u) == fmt.Sprint(v)
}

func TestFlapsParity(t *testing.T) {
	d := newDB(t)
	seedFlaps(t, d)
	testFlapsParity(t, d, flapReplies, [][]string{{"flaps"}, {"flaps", "--rebuild", "--eps-km", "25", "--eps-days", "1"},
		{"flaps", "--rebuild", "--no-names"}, {"flaps", "--rebuild", "--eps-km=80", "--model", "small"}}, true)
	// what the seed exercises: names from the model (whitespace collapsed), a name by place and date, the kinds,
	// a holiday coincidence
	var got []string
	for _, r := range rows(t, d, "SELECT name, named_by, kind, stats->'coincidences' AS co FROM flaps WHERE run_id=(SELECT max(id) FROM flap_runs) ORDER BY name") {
		got = append(got, fmt.Sprint(r["name"], " | ", r["named_by"], " | ", r["kind"], " | ", r["co"]))
	}
	all := strings.Join(got, "\n")
	for _, want := range []string{"Lights over San Diego, California, November 2015 | model (small→openai/fake-small) |",
		"Peoria, IL, 2014-06-10 | place and date (the model gave no name) | one document", "multi-source", "single source",
		"4 July (fireworks"} {
		if !strings.Contains(all, want) {
			t.Errorf("flaps lack %q:\n%s", want, all)
		}
	}
	// a model that fails: every flap is named by place and date, with the error
	d2 := newDB(t)
	seedFlaps(t, d2)
	f := newFakeModel(t, d2, []canned{{Needle: "Name this burst", Status: 400, Reply: "bad request"}})
	out, _ := mustGo(t, d2, f, "flaps", "--rebuild")
	names := rows(t, d2, "SELECT name, named_by FROM flaps ORDER BY name")
	for _, r := range names {
		if !strings.HasPrefix(fmt.Sprint(r["named_by"]), "place and date (the model gave no name: APIError") {
			t.Errorf("named_by %v", r["named_by"])
		}
	}
	if len(names) == 0 || len(f.requests()) != len(names) || !strings.Contains(out, "naming") {
		t.Errorf("%d flaps, %d calls (no retry on a bad request)\n%s", len(names), len(f.requests()), out)
	}
	for _, r := range f.requests() {
		if r.Model != "fake-small" || r.Temperature == nil || *r.Temperature != 0 || r.MaxTokens != 4000 {
			t.Errorf("call options: %+v", r)
		}
	}
}

func copyFlapSample(t *testing.T, d *tdb) bool {
	src := sourceDB(t)
	if src == nil {
		return false
	}
	sids := `(SELECT s.id FROM sightings s JOIN (VALUES (32.72,-117.16),(41.57,-87.78),(33.45,-112.07),(47.61,-122.33)) b(la,lo)
		ON abs(s.lat-b.la)<0.7 AND abs(s.lon-b.lo)<0.9 WHERE s.date BETWEEN '1994' AND '2019')`
	docs := "(SELECT document_id FROM sightings WHERE id IN " + sids + ")"
	copyRowsFrom(t, src, d, "collections", "SELECT * FROM collections")
	copyRowsFrom(t, src, d, "documents", "SELECT id, title, source, collection_id, published, author, kind FROM documents WHERE id IN "+docs)
	n := copyRowsFrom(t, src, d, "sightings", "SELECT id, document_id, page_idx, date, year, time_of_day, location, region, country, "+
		"lat, lon, geo_precision, duration, object_count, shape, color, sensors, outcome, explanation, summary, review FROM sightings "+
		"WHERE id IN "+sids)
	evs := "(SELECT event_id FROM event_sightings WHERE sighting_id IN " + sids + ")"
	copyRowsFrom(t, src, d, "events", "SELECT * FROM events WHERE id IN "+evs)
	copyRowsFrom(t, src, d, "event_sightings", "SELECT * FROM event_sightings WHERE sighting_id IN "+sids)
	fixSequences(t, d, "sightings", "documents", "collections", "events")
	t.Logf("copied %d real reports", n)
	return true
}

func TestFlapsParityRealSample(t *testing.T) {
	d := newDB(t)
	if !copyFlapSample(t, d) {
		t.Skip("DIXIE_PARITY_SOURCE not set")
	}
	testFlapsParity(t, d, []canned{{Needle: "Places: San Diego", Reply: `{"name": "Lights over San Diego", "description": "Lights."}`},
		{Needle: "Name this burst", Reply: `{"name": "A flap", "description": "Reports."}`}},
		[][]string{{"flaps", "--rebuild"}, {"flaps", "--rebuild", "--no-names", "--eps-km", "100", "--eps-days", "7"}}, true)
}

// ── graph-communities ───────────────────────────────────────────────────────────────────────────────────────

// seedCommunities: six cliques of distinct sizes (10, 8, 6, 4, 3, 2 entities), chained by single weak ties, with
// pair weights that give every member a distinct strength; two brokers tied to two cliques each; and
// entities the analysis leaves out. Louvain has one right answer here, and betweenness is exact (fewer than
// 500 nodes), so Go and Python must store the same rows.
func seedCommunities(t *testing.T, d *tdb) {
	d.exec(t, `INSERT INTO documents(id, title, source) VALUES (1, 'Project memo', 'a.pdf'), (2, 'A book on the case', 'b.pdf'),
		(3, 'Letters', 'c.pdf')`)
	names := []string{"Alpha", "Bravo", "Charlie", "Delta", "Echo", "Foxtrot", "Golf", "Hotel", "India", "Juliett", "Kilo",
		"Lima", "Mike", "November", "Oscar", "Papa", "Quebec", "Romeo", "Sierra", "Tango", "Uniform", "Victor", "Whiskey",
		"Xray", "Yankee", "Zulu", "Amber", "Basil", "Cedar", "Daisy", "Elder", "Fern", "Ginger"}
	var ents []string
	id := 0
	var cliques [][]int
	for _, size := range []int{10, 8, 6, 4, 3, 2} { // sizes stay distinct whichever clique a broker joins
		var c []int
		for k := 0; k < size; k++ {
			id++
			typ := []string{"person", "org", "program"}[id%3]
			ents = append(ents, fmt.Sprintf("(%d, '%s %s', '%s')", id, names[id-1], []string{"Smithson", "Agency", "Project"}[id%3], typ))
			c = append(c, id)
		}
		cliques = append(cliques, c)
	}
	brokerA, brokerB := id+1, id+2
	ents = append(ents, fmt.Sprintf("(%d, 'Jacques Broker', 'person')", brokerA), fmt.Sprintf("(%d, 'NICAP Liaison', 'org')", brokerB),
		"(100, 'the witness', 'person'), (101, 'Bob', 'person'), (102, 'U.S. Navy F/A-18F pilot', 'person'), "+
			"(103, 'Some Event', 'event'), (104, 'Lonely Person', 'person')")
	d.exec(t, "INSERT INTO entities(id, name, type) VALUES "+strings.Join(ents, ", "))
	rel := 0
	var rels, evid []string
	tie := func(a, b, n int, doc int, quote string) {
		for k := 0; k < n; k++ {
			rel++
			rels = append(rels, fmt.Sprintf("(%d, %d, 'worked_with_%d', %d)", rel, a, k, b))
			if doc > 0 && k == 0 {
				evid = append(evid, fmt.Sprintf("(%d, %d, '%s')", rel, doc, quote))
			}
		}
	}
	for ci, c := range cliques {
		for i := 0; i < len(c); i++ {
			for j := i + 1; j < len(c); j++ {
				// strength of a member: 3(k-2)·id + const, so no two members tie (brokers and chain ties add at most 3)
				tie(c[i], c[j], 3*(c[i]+c[j])+ci, 1+(c[i]+c[j])%3, fmt.Sprintf("%d and %d met", c[i], c[j]))
			}
		}
		if ci > 0 {
			tie(cliques[ci-1][0], c[len(c)-1], 1, 0, "")
		}
	}
	tie(brokerA, cliques[0][1], 2, 2, "the broker wrote to him")
	tie(brokerA, cliques[1][2], 2, 3, "and to her as well, at length")
	tie(brokerB, cliques[2][0], 2, 1, "NICAP liaison")
	tie(brokerB, cliques[3][1], 1, 0, "")
	tie(100, cliques[0][0], 3, 1, "the witness said")
	tie(101, cliques[1][0], 2, 0, "")
	tie(102, cliques[2][0], 2, 0, "")
	tie(103, cliques[0][2], 2, 0, "")
	tie(104, 104, 1, 0, "")
	d.exec(t, "INSERT INTO relations(id, src_id, rel, dst_id) VALUES "+strings.Join(rels, ", "))
	d.exec(t, "INSERT INTO evidence(relation_id, document_id, quote) VALUES "+strings.Join(evid, ", "))
	fixSequences(t, d, "entities", "relations", "documents")
}

var communityReplies = []canned{
	{Needle: "These are communities found", Reply: `<think>hmm</think>{"1": {"name": "  The largest circle  ", "summary": "They met."},
		"2": {"name": "Second group"}, "3": "not an object", "4": {"name": "", "summary": "unnamed but summarised"}}`},
}

func commSnapshot(t *testing.T, d *tdb) (map[string]any, []map[string]any, []map[string]any) {
	run := rows(t, d, "SELECT * FROM graph_community_runs ORDER BY id DESC LIMIT 1")
	if len(run) == 0 {
		t.Fatal("no community run")
	}
	id := run[0]["id"]
	r := without(run, "id", "created_at", "runtime_s")[0]
	if p := asMap(r["params"]); p != nil {
		delete(p, "implementation")
		r["params"] = p
	}
	return r, without(rows(t, d, fmt.Sprintf("SELECT * FROM graph_communities WHERE run_id=%v", id)), "run_id"),
		without(rows(t, d, fmt.Sprintf("SELECT * FROM entity_community WHERE run_id=%v", id)), "run_id")
}

func TestGraphCommunitiesParity(t *testing.T) {
	d := newDB(t)
	seedCommunities(t, d)
	f := newFakeModel(t, d, communityReplies)
	for _, argv := range [][]string{{"graph-communities"}, {"graph-communities", "--rebuild", "--no-names"},
		{"graph-communities", "--rebuild", "--types", "person, org,program,event"}} {
		d.exec(t, "DELETE FROM llm_usage")
		py := runPyStats(t, d, communityReplies, false, argv...)
		pRun, pComm, pEnt := commSnapshot(t, d)
		pUse := usageRows(t, d)
		d.exec(t, "DELETE FROM llm_usage")
		if !strings.Contains(strings.Join(argv, " "), "--rebuild") {
			d.exec(t, "DELETE FROM graph_community_runs")
		}
		gol, _ := mustGo(t, d, f, argv...)
		gRun, gComm, gEnt := commSnapshot(t, d)
		gUse := usageRows(t, d)
		what := strings.Join(argv, " ")
		sameLines(t, what, maskTimings(py), maskTimings(gol))
		if !jsonEq(pRun, gRun) {
			t.Errorf("%s: run:\n py %v\n go %v", what, pRun, gRun)
		}
		sameRows(t, what+": graph_communities", pComm, gComm, func(r map[string]any) string { return fmt.Sprint(r["cid"]) })
		sameRows(t, what+": entity_community", pEnt, gEnt, func(r map[string]any) string { return fmt.Sprint(r["entity_id"]) })
		sameRows(t, what+": llm_usage", pUse, gUse, usageKey)
		t.Logf("%s: %d communities, %d entities\n%s", what, len(pComm), len(pEnt), py)
		pres := pyJobResult(t, d, argv...)
		_, gres := mustGo(t, d, f, argv...)
		g := goJobResult(t, d, gres)
		pres["result"], g["result"] = nil, nil // the run id
		pres["summary"], g["summary"] = maskTimings(fmt.Sprint(pres["summary"])), maskTimings(fmt.Sprint(g["summary"]))
		if !jsonEq(pres, g) {
			t.Errorf("%s: job result:\n py %v\n go %v", what, pres, g)
		}
	}
	for _, r := range f.requests() {
		if r.Temperature == nil || *r.Temperature != 0 || r.MaxTokens != 12000 {
			t.Errorf("call options: %+v", r)
		}
	}
	if n := rows(t, d, "SELECT count(*) AS n FROM graph_community_runs")[0]["n"]; asF(n) != 3 {
		t.Errorf("runs kept: %v", n)
	}
}

func copyGraphSample(t *testing.T, d *tdb) bool {
	src := sourceDB(t)
	if src == nil {
		return false
	}
	// the relations quoted from a random sample of documents, between people, organisations and programmes
	docs := `(SELECT id FROM (SELECT DISTINCT document_id AS id FROM evidence WHERE document_id IS NOT NULL) x ORDER BY md5(id::text) LIMIT 400)`
	rels := `(SELECT r.id FROM relations r JOIN entities a ON a.id=r.src_id JOIN entities b ON b.id=r.dst_id
		WHERE a.type IN ('person','org','program') AND b.type IN ('person','org','program')
		AND r.id IN (SELECT relation_id FROM evidence WHERE document_id IN ` + docs + `))`
	ents := `(SELECT src_id FROM relations WHERE id IN ` + rels + ` UNION SELECT dst_id FROM relations WHERE id IN ` + rels + `)`
	copyRowsFrom(t, src, d, "documents", "SELECT id, title, source FROM documents WHERE id IN "+docs)
	ne := copyRowsFrom(t, src, d, "entities", "SELECT id, name, type, aliases FROM entities WHERE id IN "+ents)
	nr := copyRowsFrom(t, src, d, "relations", "SELECT id, src_id, rel, dst_id FROM relations WHERE id IN "+rels)
	copyRowsFrom(t, src, d, "evidence", "SELECT relation_id, document_id, page_idx, quote FROM evidence WHERE relation_id IN "+rels+
		" AND document_id IN "+docs)
	fixSequences(t, d, "entities", "relations", "documents")
	t.Logf("copied %d entities, %d relations", ne, nr)
	return true
}

// partition reads a run's communities as entity -> cid.
func partition(t *testing.T, d *tdb, run any) map[int64]int {
	out := map[int64]int{}
	for _, r := range rows(t, d, fmt.Sprintf("SELECT entity_id, cid FROM entity_community WHERE run_id=%v", run)) {
		out[int64(asF(r["entity_id"]))] = int(asF(r["cid"]))
	}
	return out
}

func TestGraphCommunitiesStructureRealSample(t *testing.T) {
	d := newDB(t)
	if !copyGraphSample(t, d) {
		t.Skip("DIXIE_PARITY_SOURCE not set")
	}
	replies := []canned{{Needle: "These are communities found", Reply: `{"1": {"name": "A", "summary": "a"}, "2": {"name": "B"},
		"3": {"name": "C"}, "4": {"name": "D"}, "5": {"name": "E"}, "6": {"name": "F"}, "7": {"name": "G"}, "8": {"name": "H"}}`}}
	f := newFakeModel(t, d, replies)
	// two Python runs (seed 0 both times, so the same partition) and two Go runs; Python against Go is judged by
	// Python's own seed-to-seed agreement, measured here with seeds 0 and 1 in-process
	py := runPyStats(t, d, replies, false, "graph-communities", "--rebuild")
	pRun, pComm, pEnt := commSnapshot(t, d)
	pID := rows(t, d, "SELECT max(id) AS id FROM graph_community_runs")[0]["id"]
	pUse := usageRows(t, d)
	d.exec(t, "DELETE FROM llm_usage")
	gol, _ := mustGo(t, d, f, "graph-communities", "--rebuild")
	gRun, gComm, gEnt := commSnapshot(t, d)
	gID := rows(t, d, "SELECT max(id) AS id FROM graph_community_runs")[0]["id"]
	gUse := usageRows(t, d)
	t.Logf("python:\n%s\ngo:\n%s", py, gol)
	// the same graph, the same exclusions, the same entities
	for _, k := range []string{"n_nodes", "n_edges", "method"} {
		if fmt.Sprint(pRun[k]) != fmt.Sprint(gRun[k]) {
			t.Errorf("run %s: py %v go %v", k, pRun[k], gRun[k])
		}
	}
	exKey := func(v any) []string {
		var l []map[string]any
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				l = append(l, e.(map[string]any))
			}
		}
		var ks []string
		for _, e := range l {
			ks = append(ks, fmt.Sprint(e["id"], e["why"], e["degree"]))
		}
		sort.Strings(ks)
		return ks
	}
	if a, b := exKey(pRun["excluded"]), exKey(gRun["excluded"]); fmt.Sprint(a) != fmt.Sprint(b) {
		t.Errorf("excluded differ: py %d go %d", len(a), len(b))
	}
	if !jsonEq(without([]map[string]any{asMap(pRun["params"])}, "implementation"), without([]map[string]any{asMap(gRun["params"])}, "implementation")) {
		t.Errorf("params: py %v go %v", pRun["params"], gRun["params"])
	}
	pp, gp := partition(t, d, pID), partition(t, d, gID)
	if len(pp) != len(gp) {
		t.Fatalf("entity_community: py %d entities, go %d", len(pp), len(gp))
	}
	for id := range pp {
		if _, ok := gp[id]; !ok {
			t.Fatalf("entity %d only in Python's run", id)
		}
	}
	ari, nmi := stats.ARI(pp, gp), stats.NMI(pp, gp)
	pm, gm := asF(pRun["modularity"]), asF(gRun["modularity"])
	t.Logf("communities py %d go %d; modularity py %.4f go %.4f; stability py %.3f go %.3f; ARI %.3f NMI %.3f",
		len(pComm), len(gComm), pm, gm, asF(pRun["stability"]), asF(gRun["stability"]), ari, nmi)
	if math.Abs(pm-gm) > 0.02 {
		t.Errorf("modularity: py %.4f go %.4f", pm, gm)
	}
	if nc, gc := float64(len(pComm)), float64(len(gComm)); math.Abs(nc-gc) > 0.1*nc+3 {
		t.Errorf("communities: py %v go %v", nc, gc)
	}
	if nmi < 0.75 {
		t.Errorf("Python and Go partitions agree too little: NMI %.3f, ARI %.3f", nmi, ari)
	}
	// the same number of names asked for and given, the same calls
	named := func(cs []map[string]any) int {
		n := 0
		for _, c := range cs {
			if c["name"] != nil {
				n++
			}
		}
		return n
	}
	if named(pComm) != named(gComm) {
		t.Errorf("named communities: py %d go %d", named(pComm), named(gComm))
	}
	sameRows(t, "llm_usage", pUse, gUse, usageKey)
	// roles: the same rule; bridges among the top-betweenness nodes
	roles := func(es []map[string]any) map[string]int {
		m := map[string]int{}
		for _, e := range es {
			m[fmt.Sprint(e["role"])]++
		}
		return m
	}
	t.Logf("roles py %v go %v", roles(pEnt), roles(gEnt))
	bridges := func(es []map[string]any) map[int64]bool {
		m := map[int64]bool{}
		for _, e := range es {
			if e["role"] == "bridge" {
				m[int64(asF(e["entity_id"]))] = true
			}
		}
		return m
	}
	pb, gb := bridges(pEnt), bridges(gEnt)
	common := 0
	for id := range pb {
		if gb[id] {
			common++
		}
	}
	t.Logf("bridges py %d go %d common %d", len(pb), len(gb), common)
	if len(pb) > 0 && common == 0 {
		t.Errorf("no bridge in common (py %d, go %d)", len(pb), len(gb))
	}
	// the stored JSON has the same shape: every key Python writes, Go writes
	keysOf := func(v any) string {
		var l []any
		json.Unmarshal([]byte(fmt.Sprint(v)), &l)
		switch x := v.(type) {
		case []any:
			l = x
		}
		if len(l) == 0 {
			return ""
		}
		m, _ := l[0].(map[string]any)
		return strings.Join(sortedKeys(m), ",")
	}
	for _, k := range []string{"top_members", "key_docs", "links"} {
		if a, b := keysOf(pComm[0][k]), keysOf(gComm[0][k]); a != b {
			t.Errorf("%s keys: py %s go %s", k, a, b)
		}
	}
	for _, es := range [][]map[string]any{pEnt, gEnt} {
		for _, e := range es {
			if e["role"] == "bridge" {
				if keysOf(e["bridges"]) != "evidence,to_cid,via,via_name,weight" {
					t.Errorf("bridge keys %s", keysOf(e["bridges"]))
				}
				break
			}
		}
	}
}

// ── resemblance ─────────────────────────────────────────────────────────────────────────────────────────────

// copyResemblanceSample copies, read-only, adjudicated reports of every class (at least 40 of each, so no class
// falls under 25 in training) and reports to score, with what their features need (documents, collections, sky
// checks, events). It returns the ids of further reports to score, held back for --score.
func copyResemblanceSample(t *testing.T, d *tdb) ([]int64, bool) {
	src := sourceDB(t)
	if src == nil {
		return nil, false
	}
	ctx := context.Background()
	rs, err := src.Query(ctx, rsSQL)
	if err != nil {
		t.Fatal(err)
	}
	var all []*ftRow
	for rs.Next() {
		r := &ftRow{}
		if err := rs.Scan(&r.ID, &r.Summary, &r.Shape, &r.Color, &r.TimeOfDay, &r.Duration, &r.ObjectCount, &r.Sensors,
			&r.Outcome, &r.Explanation, &r.Country, &r.Year, &r.Date, &r.Location, &r.DocumentID, &r.PageIdx, &r.Coll,
			&r.SkyBasis, &r.SunAlt, &r.SkyBodies, &r.SkyMoon, &r.SkyShowers, &r.SkyLaunches, &r.CtxFB, &r.CtxRS,
			&r.CtxWX, &r.EventID); err != nil {
			t.Fatal(err)
		}
		all = append(all, r)
	}
	rs.Close()
	docs := RsDocs(all)
	perLabel := map[string]int{}
	var keep, later []int64
	nScore := 0
	// a deterministic spread: every 7th row first, then the others
	order := make([]int, 0, len(all))
	for pass := 0; pass < 7; pass++ {
		for i := pass; i < len(all); i += 7 {
			order = append(order, i)
		}
	}
	for _, i := range order {
		r := all[i]
		dc := docs[r.ID]
		if !dc.OK {
			continue
		}
		v := fcVerdict(fcOutcomeNorm(r.Outcome))
		switch {
		case dc.Label != "" && perLabel[dc.Label] < 160 && !(dc.Label == "unexplained" && perLabel[dc.Label] >= 500):
			perLabel[dc.Label]++
			keep = append(keep, r.ID)
		case dc.Label == "" && v == "insufficient data" && nScore < 400:
			nScore++
			keep = append(keep, r.ID)
		case dc.Label == "" && v == "insufficient data" && len(later) < 150:
			later = append(later, r.ID)
		}
	}
	for l, n := range perLabel {
		if n < 40 {
			t.Logf("class %q has only %d reports in the source", l, n)
		}
	}
	ids := append(append([]int64(nil), keep...), later...)
	idList := "(SELECT unnest($1::int[]))"
	copyRowsFrom(t, src, d, "collections", "SELECT * FROM collections")
	copyRowsFrom(t, src, d, "documents", "SELECT id, title, source, collection_id, published, author, kind FROM documents WHERE id IN "+
		"(SELECT document_id FROM sightings WHERE id IN "+idList+")", ids)
	n := copyRowsFrom(t, src, d, "sightings", "SELECT id, document_id, page_idx, date, year, time_of_day, location, region, country, "+
		"lat, lon, geo_precision, duration, object_count, shape, color, sensors, outcome, explanation, summary, review FROM sightings "+
		"WHERE id IN "+idList, keep)
	copyRowsFrom(t, src, d, "sky_checks", "SELECT * FROM sky_checks WHERE sighting_id IN "+idList, keep)
	copyRowsFrom(t, src, d, "events", "SELECT * FROM events WHERE id IN (SELECT event_id FROM event_sightings WHERE sighting_id IN "+idList+")", ids)
	copyRowsFrom(t, src, d, "event_sightings", "SELECT * FROM event_sightings WHERE sighting_id IN "+idList, keep)
	fixSequences(t, d, "sightings", "documents", "collections", "events")
	t.Logf("copied %d reports (%d classes: %v), %d held back", n, len(perLabel), perLabel, len(later))
	// the held-back rows, for --score
	d.exec(t, "CREATE TABLE held_sightings AS SELECT * FROM sightings WHERE false")
	d.exec(t, "CREATE TABLE held_sky AS SELECT * FROM sky_checks WHERE false")
	d.exec(t, "CREATE TABLE held_es AS SELECT * FROM event_sightings WHERE false")
	copyRowsFrom(t, src, d, "held_sightings", "SELECT id, document_id, page_idx, date, year, time_of_day, location, region, country, "+
		"lat, lon, geo_precision, duration, object_count, shape, color, sensors, outcome, explanation, summary, review FROM sightings "+
		"WHERE id IN "+idList, later)
	copyRowsFrom(t, src, d, "held_sky", "SELECT * FROM sky_checks WHERE sighting_id IN "+idList, later)
	copyRowsFrom(t, src, d, "held_es", "SELECT * FROM event_sightings WHERE sighting_id IN "+idList, later)
	return later, true
}

func addHeld(t *testing.T, d *tdb) {
	cols := "id, document_id, page_idx, date, year, time_of_day, location, region, country, lat, lon, geo_precision, " +
		"duration, object_count, shape, color, sensors, outcome, explanation, summary, review"
	d.exec(t, "INSERT INTO sightings("+cols+") SELECT "+cols+" FROM held_sightings")
	d.exec(t, "INSERT INTO sky_checks SELECT * FROM held_sky")
	d.exec(t, "INSERT INTO event_sightings SELECT * FROM held_es")
}

func dropHeld(t *testing.T, d *tdb) {
	d.exec(t, "DELETE FROM sightings WHERE id IN (SELECT id FROM held_sightings)")
}

type rsRow struct {
	family, stated string
	p, pu          float64
	feats, nbs     []string
}

func rsScores(t *testing.T, d *tdb) map[string]rsRow {
	out := map[string]rsRow{}
	for _, r := range rows(t, d, "SELECT * FROM resemblance_scores") {
		x := rsRow{family: fmt.Sprint(r["family"]), stated: fmt.Sprint(r["stated"]), p: asF(r["p"]), pu: asF(r["p_unexplained"])}
		var fs, ns []map[string]any
		b, _ := json.Marshal(r["top_features"])
		json.Unmarshal(b, &fs)
		b, _ = json.Marshal(r["neighbours"])
		json.Unmarshal(b, &ns)
		for _, f := range fs {
			x.feats = append(x.feats, fmt.Sprint(f["feature"], "|", f["label"]))
			if len(f) != 3 {
				t.Fatalf("top_features entry %v", f)
			}
		}
		for _, n := range ns {
			x.nbs = append(x.nbs, fmt.Sprint(n["id"]))
			if len(n) != 10 {
				t.Fatalf("neighbour entry %v", n)
			}
		}
		out[fmt.Sprint(r["sighting_id"], "|", r["kind"])] = x
	}
	return out
}

func overlap(a, b []string) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	m := map[string]bool{}
	for _, x := range a {
		m[x] = true
	}
	n := 0
	for _, x := range b {
		if m[x] {
			n++
		}
	}
	return float64(n) / float64(max(len(a), len(b)))
}

// compareScores: the same reports scored, the same stated labels; families, probabilities, features and
// neighbours as close as sklearn's early stop allows.
func compareScores(t *testing.T, what string, py, gol map[string]rsRow, resembles bool) {
	if resembles {
		n := 0
		for k := range py {
			if strings.HasSuffix(k, "|resembles") {
				n++
				if _, ok := gol[k]; !ok {
					t.Errorf("%s: %s only from Python", what, k)
				}
			}
		}
		if n == 0 {
			t.Fatalf("%s: nothing scored", what)
		}
	}
	same, total, maxDP, sumDP, feat, nb := 0, 0, 0.0, 0.0, 0.0, 0.0
	mis := 0
	for k, p := range py {
		g, ok := gol[k]
		if !ok {
			if strings.HasSuffix(k, "|mislabel") {
				mis++
			}
			continue
		}
		total++
		if p.stated != g.stated {
			t.Errorf("%s: %s stated %q vs %q", what, k, p.stated, g.stated)
		}
		if p.family == g.family {
			same++
			dp := math.Abs(p.p - g.p)
			maxDP, sumDP = math.Max(maxDP, dp), sumDP+dp
			feat += overlap(p.feats, g.feats)
			nb += overlap(p.nbs, g.nbs)
		}
	}
	for k := range gol {
		if _, ok := py[k]; !ok && strings.HasSuffix(k, "|mislabel") {
			mis++
		}
	}
	fs := float64(same)
	t.Logf("%s: %d rows in both (py %d, go %d); same family %d (%.1f%%); |Δp| mean %.5f max %.5f; features overlap %.3f; "+
		"neighbours overlap %.3f; mislabel rows in one only: %d", what, total, len(py), len(gol), same, 100*fs/float64(total),
		sumDP/fs, maxDP, feat/fs, nb/fs, mis)
	if fs/float64(total) < 0.97 || maxDP > 0.05 || feat/fs < 0.9 || (resembles && nb/fs < 0.75) {
		t.Errorf("%s: Python and Go scores differ more than the solver tolerance explains", what)
	}
}

func TestResemblanceParityRealSample(t *testing.T) {
	d := newDB(t)
	held, ok := copyResemblanceSample(t, d)
	if !ok {
		t.Skip("DIXIE_PARITY_SOURCE not set")
	}
	// not built yet: both say so
	py := runPyStats(t, d, nil, false, "resemblance")
	gol, _ := mustGo(t, d, nil, "resemblance")
	sameLines(t, "resemblance (none)", py, gol)
	pyErr := runPyStats(t, d, nil, true, "resemblance", "--score")
	_, _, err := runGoStats(t, d, nil, "resemblance", "--score")
	if err == nil || !strings.Contains(pyErr, err.Error()) {
		t.Errorf("--score with no run: py %q go %v", Trunc(pyErr, 300), err)
	}

	// 1. Python trains (run 1), then scores held-back reports with its pickle
	pyTrain := runPyStats(t, d, nil, false, "resemblance", "--train")
	pRun := rows(t, d, "SELECT * FROM resemblance_runs ORDER BY id DESC LIMIT 1")[0]
	pScores := rsScores(t, d)
	// Go can't score from Python's pickle: it says there is no saved model (its own file is missing)
	_, _, err = runGoStats(t, d, nil, "resemblance", "--score")
	if err == nil || err.Error() != "ValueError: no saved model: run `resemblance --train` first" {
		t.Errorf("go --score on a Python run: %v", err)
	}
	addHeld(t, d)
	pyRe := runPyStats(t, d, nil, false, "resemblance", "--score")
	pRescored := rsScores(t, d)
	dropHeld(t, d)

	// 2. Go trains (run 2) on the same reports, then scores the same held-back reports with its JSON model
	goTrain, gres := mustGo(t, d, nil, "resemblance", "--train")
	gRun := rows(t, d, "SELECT * FROM resemblance_runs ORDER BY id DESC LIMIT 1")[0]
	gScores := rsScores(t, d)
	addHeld(t, d)
	goRe, _ := mustGo(t, d, nil, "resemblance", "--score")
	gRescored := rsScores(t, d)
	t.Logf("python:\n%s%s\ngo:\n%s%s", pyTrain, pyRe, goTrain, goRe)

	// printed lines: the same apart from timings and the metrics' last digits
	// (the mislabel list sits on a threshold, so a borderline report or two may fall either side: 1,192 against
	// 1,190 on the full data)
	num := regexp.MustCompile(`\d+\.\d+`)
	misRe := regexp.MustCompile(`([\d,]+) possible mislabel`)
	mis := func(s string) int {
		m := misRe.FindStringSubmatch(s)
		if m == nil {
			return -1
		}
		n, _ := pyInt(strings.ReplaceAll(m[1], ",", ""))
		return n
	}
	if pm, gm := mis(pyTrain), mis(goTrain); pm < 0 || gm < 0 || absInt(pm-gm) > max(2, pm/100) {
		t.Errorf("mislabel count: py %d go %d", pm, gm)
	}
	norm := func(s string) string { return misRe.ReplaceAllString(num.ReplaceAllString(maskTimings(s), "N"), "M possible mislabel") }
	sameLines(t, "resemblance --train", norm(pyTrain), norm(goTrain))
	sameLines(t, "resemblance --score", pyRe, goRe)
	if !strings.Contains(goRe, fmt.Sprintf("%d report(s) scored", len(held))) && len(held) > 0 {
		t.Logf("held back %d; rescored: %s", len(held), goRe)
	}

	// the run row
	if pRun["n_train"] != gRun["n_train"] || pRun["model_version"] != gRun["model_version"] {
		t.Errorf("run: py %v/%v go %v/%v", pRun["n_train"], pRun["model_version"], gRun["n_train"], gRun["model_version"])
	}
	pp, gp := asMap(pRun["params"]), asMap(gRun["params"])
	for _, m := range []map[string]any{pp, gp} {
		delete(m, "score_seconds")
		delete(m, "implementation")
	}
	if !jsonEq(pp, gp) {
		t.Errorf("params:\n py %v\n go %v", pp, gp)
	}
	compareMetrics(t, "metrics", asMap(pRun["metrics"]), asMap(gRun["metrics"]))
	pi, gi := asMap(pRun["importances"]), asMap(gRun["importances"])
	if strings.Join(sortedKeys(pi), ",") != strings.Join(sortedKeys(gi), ",") {
		t.Errorf("importances classes: py %v go %v", sortedKeys(pi), sortedKeys(gi))
	}
	io, in := 0.0, 0
	for c := range pi {
		lab := func(v any) []string {
			var out []string
			for _, e := range v.([]any) {
				m := e.(map[string]any)
				out = append(out, fmt.Sprint(m["feature"], "|", m["label"]))
			}
			return out
		}
		io += overlap(lab(pi[c]), lab(gi[c]))
		in++
	}
	t.Logf("importances overlap %.3f", io/float64(in))
	if io/float64(in) < 0.8 {
		t.Errorf("importances overlap %.3f", io/float64(in))
	}
	compareScores(t, "--train", pScores, gScores, true)
	compareScores(t, "--score", pRescored, gRescored, true)

	// the job result has the same keys and counts
	r := gres["result"].(map[string]any)
	if fmt.Sprint(r["n_train"]) != fmt.Sprint(pRun["n_train"]) || r["skipped_gone"] != 0 {
		t.Errorf("result %v", Trunc(fmt.Sprint(r), 500))
	}
	// the listing, on the same rows
	py = runPyStats(t, d, nil, false, "resemblance")
	gol, _ = mustGo(t, d, nil, "resemblance")
	sameLines(t, "resemblance (list)", py, gol)
	pres := pyJobResult(t, d, "resemblance")
	_, gl := mustGo(t, d, nil, "resemblance")
	if g := goJobResult(t, d, gl); !jsonEq(pres, g) {
		t.Errorf("listing job result differs:\n py %v\n go %v", Trunc(fmt.Sprint(pres), 800), Trunc(fmt.Sprint(g), 800))
	}
	// the model file reloads to the same predictions
	m, err := rsLoadModel(rsModelPath(d.WS, int64(asF(gRun["id"]))))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Classes) < 5 || len(m.Names) != len(m.Words.Vocab)+len(m.Fields.Vocab) {
		t.Errorf("model file: %d classes, %d names", len(m.Classes), len(m.Names))
	}
}

// compareMetrics: counts equal, rates within 0.01.
func compareMetrics(t *testing.T, path string, a, b any) {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || strings.Join(sortedKeys(x), ",") != strings.Join(sortedKeys(y), ",") {
			t.Errorf("%s: keys py %v go %v", path, sortedKeys(x), b)
			return
		}
		for k := range x {
			compareMetrics(t, path+"."+k, x[k], y[k])
		}
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			t.Errorf("%s: py %v go %v", path, a, b)
			return
		}
		for i := range x {
			compareMetrics(t, fmt.Sprint(path, "[", i, "]"), x[i], y[i])
		}
	case float64:
		y, _ := b.(float64)
		isCount := strings.HasSuffix(path, ".n") || strings.Contains(path, ".classes.") || strings.HasSuffix(path, ".folds")
		if isCount && x != y || !isCount && math.Abs(x-y) > 0.011 {
			t.Errorf("%s: py %v go %v", path, x, y)
		}
	default:
		if fmt.Sprint(a) != fmt.Sprint(b) {
			t.Errorf("%s: py %v go %v", path, a, b)
		}
	}
}

// ── the model file ──────────────────────────────────────────────────────────────────────────────────────────

func TestResemblanceModelFileRoundTrip(t *testing.T) {
	var rows []*ftRow
	words := []string{"bright orange light hovered silently", "triangle three lights slow", "fast moving star like light",
		"disc metallic hovering daylight", "fireball green trail fast", "lantern drifting orange slow"}
	labels := []string{"unexplained", "resolved", "unexplained", "insufficient data", "resolved", "resolved"}
	expl := []string{"", "aircraft", "", "", "meteor", "chinese lantern"}
	for i := 0; i < 240; i++ {
		s := fmt.Sprintf("%s near town %d with witnesses", words[i%6], i%11)
		sh := []string{"light", "triangle", "disk", "fireball"}[i%4]
		e := expl[i%6]
		var ep *string
		if e != "" {
			ep = sPtr(e)
		}
		y := int64(1960 + i%50)
		rows = append(rows, &ftRow{ID: int64(i + 1), Summary: sPtr(s), Shape: sPtr(sh), Outcome: sPtr(labels[i%6]), Explanation: ep,
			Country: sPtr("USA"), Year: &y, Coll: []string{"NUFORC", "Blue Book"}[i%2], Location: sPtr("Town")})
	}
	m, err := RsTrain(rows, RsDocs(rows))
	if err != nil {
		t.Fatal(err)
	}
	path := rsModelPath(t.TempDir(), 7)
	if err := rsSaveModel(path, m, 7); err != nil {
		t.Fatal(err)
	}
	back, err := rsLoadModel(path)
	if err != nil {
		t.Fatal(err)
	}
	X1, _, _, _, _ := rsVectorise(m.Score, m.Words, m.Fields)
	X2, _, _, _, _ := rsVectorise(m.Score, back.Words, back.Fields)
	p1, p2 := rsProba(m.Model, X1, m.Classes), rsProba(back.Model, X2, back.Classes)
	for i := range p1 {
		for k := range p1[i] {
			if p1[i][k] != p2[i][k] {
				t.Fatalf("row %d class %d: %v after reload, %v before", i, k, p2[i][k], p1[i][k])
			}
		}
	}
	if fmt.Sprint(rsContrib(m.Model, m.Names, X1, 0, m.Classes[0])) != fmt.Sprint(rsContrib(back.Model, back.Names, X2, 0, back.Classes[0])) {
		t.Error("contributions differ after reload")
	}
	os.WriteFile(path, []byte("not gzip"), 0o644)
	if _, err := rsLoadModel(path); err == nil {
		t.Error("a broken model file loads")
	}
}

func TestResemblanceReadable(t *testing.T) {
	for in, want := range map[string]string{"w:orange light": `word "orange light"`, "f:shape_sphere_orb": "shape: sphere orb",
		"f:part_evening": "part of day: evening", "f:src_nuforc_self_reported": "source: nuforc self reported",
		"f:sky_checked": "sky: checked", "f:other": "other", "dec_1990s": "decade: 1990s"} {
		if got := rsReadable(in); got != want {
			t.Errorf("readable(%q) = %q, want %q", in, got, want)
		}
	}
}
