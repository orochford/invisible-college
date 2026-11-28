package clijobs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dixie/internal/llm"
	"dixie/internal/web"
)

const assignFixPlan = `[{"id": 1, "name": "Luis Elizondo", "type": "person", "keep": ["Lue Elizondo"],
 "groups": [{"name": "Christopher Mellon", "type": "person", "aliases": ["Chris Mellon", "Mellon"]},
            {"name": "Robert Bigelow", "type": "person", "aliases": ["Bigelow"]}, {"name": "Nobody Here", "type": "person", "aliases": []}],
 "drop": ["he"]}]`

func seedAssign(t *testing.T, d *tdb) {
	seedBadMerge(t, d)
	d.exec(t, `UPDATE documents SET author = 'Leslie Kean' WHERE id = 1`)
	d.exec(t, `INSERT INTO entities(id, name, type, aliases) VALUES (6, 'Harold Puthoff', 'person', '{"Hal"}'),
		(7, 'H. E. Puthoff', 'person', '{}'), (8, 'Puthoff Institute', 'org', '{}')`)
	d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id) VALUES (6, 6, 'met', 2), (7, 6, 'met', 3), (8, 7, 'met', 2)`)
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES
		(1, 0, '1', 'Long ago   Christopher Mellon briefed the Pentagon about it. Mellon said so, and others agreed.'),
		(1, 1, '2', 'Elizondo ran AATIP for years; Hal Puthoff advised.'),
		(2, 2, '3', 'Mellon met Bigelow at the ranch.'), (2, 3, '4', 'the witness, Chris Mellon, agreed with Bigelow')`)
	d.exec(t, `INSERT INTO evidence(id, entity_id, relation_id, document_id, page_idx, quote) VALUES
		(9, 6, NULL, 1, 1, 'Hal Puthoff advised'), (10, 1, NULL, 1, 1, 'Puthoff advised Elizondo')`)
	fixSequences(t, d, "entities", "relations", "evidence")
	os.MkdirAll(filepath.Join(d.WS, "graph"), 0o755)
	os.WriteFile(filepath.Join(d.WS, "graph", "fix-plan-20260101-000000.json"), []byte(assignFixPlan), 0o644)
	os.WriteFile(filepath.Join(d.WS, "graph", "fix-plan-20250101-000000.json"), []byte("not json"), 0o644)
}

func TestGraphAuditAssignMatchParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	replies := []canned{
		{Needle: "no entity has exactly that name", Reply: `{"1": {"match": 6, "same": [7, 8, 99], "new": null},
			"2": {"match": null, "same": [], "new": {"name": "Robert Bigelow (BAASS)", "type": "person"}}}`},
		{Needle: "was a bad merge: it absorbed links", Reply: `<think>reading</think>{"1": {"x": 1, "c": "high"}, "2": {"x": 0, "c": "high"},
			"3": {"x": "name: Hal Puthoff", "c": "high"}, "4": {"x": "name: Puthoff Group", "c": "high"}, "5": {"x": "2", "c": "low"},
			"6": "unclear", "7": {"x": "unclear"}, "8": {"x": true, "c": "high"}}`},
	}
	for _, d := range []*tdb{py, gd} {
		seedAssign(t, d)
	}
	newFakeModel(t, py, replies)
	fm := newFakeModel(t, gd, replies)
	var lines []string
	env := fm.env(gd, &lines)
	env.Graph = web.NewGraphFix(gd.Pool, env.LLM.(*llm.Client))
	goRun := func(argv ...string) string {
		lines = nil
		if _, err := Run(t.Context(), env, argv); err != nil {
			t.Fatalf("go %v: %v", argv, err)
		}
		return normPaths(strings.Join(lines, "\n")+"\n", gd.WS)
	}
	sameFile := func(what, prefix string) (string, string) {
		pf, gf := newestFile(t, filepath.Join(py.WS, "graph"), prefix), newestFile(t, filepath.Join(gd.WS, "graph"), prefix)
		pb, _ := os.ReadFile(pf)
		gb, _ := os.ReadFile(gf)
		if a, b := normPaths(string(pb), py.WS), normPaths(string(gb), gd.WS); a != b {
			t.Errorf("%s files differ:\n py: %s\n go: %s", what, a, b)
		}
		return pf, gf
	}
	ents := "SELECT id, name, type, aliases, description, attrs FROM entities"
	rels := "SELECT id, src_id, rel, dst_id FROM relations"
	evs := "SELECT id, entity_id, relation_id, quote FROM evidence"
	compare := func(what string) {
		key := func(r map[string]any) string { return jStr(r["id"]) }
		sameRows(t, what+" entities", rows(t, py, ents), rows(t, gd, ents), key)
		sameRows(t, what+" relations", rows(t, py, rels), rows(t, gd, rels), key)
		sameRows(t, what+" evidence", rows(t, py, evs), rows(t, gd, evs), key)
	}

	// a sample, with the pages' own entities as candidates (written to its own file, not used below)
	pout := normPaths(runPythonScript(t, py, replies, pyCLI("graph-audit", "--assign", "1", "--sample", "3", "--page-candidates")), py.WS)
	gout := goRun("graph-audit", "--assign", "1", "--sample", "3", "--page-candidates")
	sameLines(t, "--assign --sample", pout, gout)
	sameFile("assign sample", "assign-")
	for _, d := range []*tdb{py, gd} {
		m, _ := filepath.Glob(filepath.Join(d.WS, "graph", "assign-*-sample.json"))
		for _, f := range m {
			os.Remove(f)
		}
	}

	pout = normPaths(runPythonScript(t, py, replies, pyCLI("graph-audit", "--assign", "1")), py.WS)
	gout = goRun("graph-audit", "--assign", "1")
	sameLines(t, "--assign", pout, gout)
	pf, gf := sameFile("assign", "assign-")
	t.Log(gout)
	if b, _ := os.ReadFile(gf); true {
		t.Log(string(b)[:min(1500, len(b))])
	}
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)

	pout = normPaths(runPythonScript(t, py, replies, pyCLI("graph-audit", "--match-names", pf)), py.WS)
	gout = goRun("graph-audit", "--match-names", gf)
	sameLines(t, "--match-names", pout, gout)
	pm, gm := sameFile("match", "match-")
	t.Log(gout)

	pout = normPaths(runPythonScript(t, py, nil, pyCLI("graph-audit", "--apply-assign", pf)), py.WS)
	gout = goRun("graph-audit", "--apply-assign", gf)
	sameLines(t, "--apply-assign", pout, gout)
	compare("after --apply-assign")

	pout = normPaths(runPythonScript(t, py, nil, pyCLI("graph-audit", "--apply-match", pm)), py.WS)
	gout = goRun("graph-audit", "--apply-match", gm)
	sameLines(t, "--apply-match", pout, gout)
	compare("after --apply-match")
	t.Log(gout)
}
