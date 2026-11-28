package clijobs

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func seedClean(t *testing.T, d *tdb) {
	d.exec(t, `INSERT INTO entities(id, name, type, aliases, description, attrs) VALUES
		(1, 'SECRET', 'concept', '{}', '', '{}'), (2, '1.4(c)', 'concept', '{}', '', '{}'), (3, 'NND 917033', 'document', '{}', '', '{}'),
		(4, '(b)(6)', 'concept', '{}', '', '{}'), (5, '---', 'concept', '{}', '', '{}'), (6, '1952-07-19', 'date', '{}', '', '{}'),
		(10, 'Case #16814', 'document', '{}', '', '{}'), (11, 'Case 16814', 'document', '{"case16814"}', 'a case', '{"k": 1}'),
		(12, 'Wright Patterson AFB', 'place', '{}', '', '{}'), (13, 'Wright-Patterson Air Force Base', 'place', '{"WPAFB"}', 'base in Ohio', '{}'),
		(14, 'AARO', 'org', '{}', '', '{}'), (15, 'All-domain Anomaly Resolution Office', 'org', '{}', 'DoD office', '{}'),
		(16, 'Edward U. Condon', 'person', '{}', 'physicist', '{}'), (17, 'Dr. Condon', 'person', '{}', '', '{}'),
		(18, 'Ed Condon', 'person', '{}', '', '{}'), (19, 'Neil Armstrong', 'person', '{}', '', '{}'),
		(20, 'Mary Lou Armstrong', 'person', '{}', '', '{}'), (21, 'Armstrong', 'person', '{}', '', '{}'),
		(22, 'Table 14', 'document', '{}', '', '{}'), (23, 'Table 17', 'document', '{}', '', '{}'),
		(24, 'Condon committee', 'org', '{}', '', '{}'), (25, 'Condon Commission', 'org', '{}', '', '{}'),
		(26, '[redacted] person', 'person', '{}', '', '{}'), (27, '[Redacted]  person', 'person', '{}', '', '{}'),
		(28, 'Project Blue Book', 'program', '{}', '', '{}'), (29, 'Blue Book', 'program', '{}', '', '{}'),
		(30, 'Project Blue Book Special Report 14', 'document', '{}', '', '{}'), (31, 'Hub', 'org', '{}', '', '{}')`)
	rel := 0
	for _, e := range []int{1, 10, 11, 11, 13, 15, 16, 16, 19, 21, 24, 28, 28, 28} {
		rel++
		d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id) VALUES ($1, $2, $3, 31)`, rel, e, "r"+jStr(int64(rel)))
	}
	d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id) VALUES (40, 11, 'r2', 31), (41, 12, 'about', 13), (42, 17, 'met', 19)`)
	d.exec(t, `INSERT INTO documents(id, title, source) VALUES (1, 'doc', 'x')`)
	d.exec(t, `INSERT INTO evidence(id, entity_id, relation_id, document_id, quote) VALUES (1, 17, NULL, 1, 'Dr. Condon said'),
		(2, NULL, 40, 1, 'case'), (3, NULL, 2, 1, 'other case'), (4, 12, NULL, 1, 'at Wright Patterson')`)
	d.exec(t, `INSERT INTO graph_reviews(a, b, same) VALUES (28, 29, true), (22, 23, false)`)
	fixSequences(t, d, "entities", "relations", "evidence")
}

func TestGraphCleanParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	replies := []canned{{Needle: "You are cleaning a research knowledge graph", Rule: "any:patterson,condon,aaro~anomaly,armstrong,case"}}
	for _, d := range []*tdb{py, gd} {
		seedClean(t, d)
	}
	newFakeModel(t, py, replies)
	fm := newFakeModel(t, gd, replies)
	var lines []string
	env := fm.env(gd, &lines)
	goRun := func(argv ...string) string {
		lines = nil
		if _, err := Run(t.Context(), env, argv); err != nil {
			t.Fatalf("go %v: %v", argv, err)
		}
		return normPaths(strings.Join(lines, "\n")+"\n", gd.WS)
	}
	logOf := func(d *tdb, suffix string) string {
		m, _ := filepath.Glob(filepath.Join(d.WS, "graph", "cleanup-*"+suffix))
		sort.Strings(m)
		if len(m) == 0 {
			t.Fatalf("no cleanup log %s", suffix)
		}
		b, _ := os.ReadFile(m[len(m)-1])
		ls := strings.Split(strings.TrimSpace(string(b)), "\n")
		sort.Strings(ls)
		for _, f := range m {
			os.Remove(f)
		}
		return strings.Join(ls, "\n")
	}
	for _, argv := range [][]string{{"graph-clean", "--no-review"}, {"graph-clean"}, {"graph-clean", "--apply"}} {
		pout := normPaths(runPythonScript(t, py, replies, pyCLI(argv...)), py.WS)
		gout := goRun(argv...)
		name := strings.Join(argv, " ")
		sameLines(t, name, pout, gout)
		suffix := "-dryrun.jsonl"
		if len(argv) > 1 && argv[1] == "--apply" {
			suffix = "0.jsonl"
		}
		_ = suffix
		pl, gl := logOf(py, ".jsonl"), logOf(gd, ".jsonl")
		if pl != gl {
			t.Errorf("%s log differs:\n py: %s\n go: %s", name, pl, gl)
		}
		t.Log(gout)
	}
	key := func(r map[string]any) string { return jStr(r["id"]) }
	for _, q := range []string{"SELECT id, name, type, aliases, description, attrs FROM entities", "SELECT id, src_id, rel, dst_id FROM relations",
		"SELECT id, entity_id, relation_id FROM evidence"} {
		sameRows(t, q, rows(t, py, q), rows(t, gd, q), key)
	}
	q := "SELECT a || '-' || b AS id, same FROM graph_reviews"
	sameRows(t, "graph_reviews", rows(t, py, q), rows(t, gd, q), key)
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)
}
