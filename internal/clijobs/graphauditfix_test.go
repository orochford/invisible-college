package clijobs

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"dixie/internal/llm"
	"dixie/internal/web"
)

func seedBadMerge(t *testing.T, d *tdb) {
	d.exec(t, `INSERT INTO entities(id, name, type, aliases, description) VALUES
		(1, 'Luis Elizondo', 'person', '{"Lue Elizondo","Christopher Mellon","Chris Mellon","he","the witness","Mellon","Bigelow"}', 'AATIP'),
		(2, 'Pentagon', 'org', '{}', ''), (3, 'AATIP', 'program', '{}', ''), (4, 'Christopher Mellon', 'person', '{"C. Mellon"}', ''),
		(5, 'Robert Bigelow', 'person', '{}', '')`)
	d.exec(t, `INSERT INTO documents(id, title, source) VALUES (1, 'doc', 'x'), (2, 'doc2', 'y')`)
	d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id) VALUES (1, 1, 'briefed', 2), (2, 1, 'ran', 3), (3, 2, 'hired', 1),
		(4, 1, 'met', 5), (5, 4, 'briefed', 2)`)
	d.exec(t, `INSERT INTO evidence(id, entity_id, relation_id, document_id, page_idx, quote) VALUES
		(1, NULL, 1, 1, 0, 'Christopher Mellon briefed the Pentagon'),
		(2, NULL, 2, 1, 1, 'Elizondo ran AATIP'),
		(3, NULL, 3, 2, NULL, 'the Pentagon hired the witness Mellon'),
		(4, NULL, 4, 2, 2, 'Mellon met Bigelow'),
		(5, 1, NULL, 1, 0, 'Mellon said so'),
		(6, 1, NULL, 1, 0, 'Lue Elizondo said so'),
		(7, 1, NULL, 2, 3, 'the witness, Chris Mellon, agreed'),
		(8, 1, NULL, 2, 3, '')`)
	fixSequences(t, d, "entities", "relations", "evidence", "documents")
}

var (
	tsRe = regexp.MustCompile(`\d{8}-\d{6}`)
)

func normPaths(out, ws string) string { return tsRe.ReplaceAllString(strings.ReplaceAll(out, ws, "WS"), "TS") }

func newestFile(t *testing.T, dir, prefix string) string {
	m, _ := filepath.Glob(filepath.Join(dir, prefix+"*"))
	if len(m) == 0 {
		t.Fatalf("no %s* in %s", prefix, dir)
	}
	return m[len(m)-1]
}

func TestGraphAuditFixApplyReassignParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	replies := []canned{{Needle: "has collected names through bad merges", Reply: "<think>sorting</think>```json\n" +
		`{"keep": [1, "Lue Elizondo"], "groups": [{"name": "Christopher Mellon", "type": "person", "ids": [2, "3", 5]},
		  {"name": "Robert Bigelow", "ids": [6]}, {"name": "", "ids": [1]}], "drop": [4, 99]}` + "\n```"}}
	for _, d := range []*tdb{py, gd} {
		seedBadMerge(t, d)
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
	ents := "SELECT id, name, type, aliases, description, attrs, created_by FROM entities"
	rels := "SELECT id, src_id, rel, dst_id FROM relations"
	evs := "SELECT id, entity_id, relation_id, quote FROM evidence"
	compare := func(what string) {
		key := func(r map[string]any) string { return jStr(r["id"]) }
		sameRows(t, what+" entities", rows(t, py, ents), rows(t, gd, ents), key)
		sameRows(t, what+" relations", rows(t, py, rels), rows(t, gd, rels), key)
		sameRows(t, what+" evidence", rows(t, py, evs), rows(t, gd, evs), key)
	}

	pout := normPaths(runPythonScript(t, py, replies, pyCLI("graph-audit", "--fix", "1, 77")), py.WS)
	gout := goRun("graph-audit", "--fix", "1, 77")
	sameLines(t, "--fix", pout, gout)
	pf, gf := newestFile(t, filepath.Join(py.WS, "graph"), "fix-plan-"), newestFile(t, filepath.Join(gd.WS, "graph"), "fix-plan-")
	pb, _ := os.ReadFile(pf)
	gb, _ := os.ReadFile(gf)
	if string(pb) != string(gb) {
		t.Errorf("plan files differ:\n py: %s\n go: %s", pb, gb)
	}
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)

	pout = normPaths(runPythonScript(t, py, nil, pyCLI("graph-audit", "--apply-plan", pf)), py.WS)
	gout = goRun("graph-audit", "--apply-plan", gf)
	sameLines(t, "--apply-plan", strings.ReplaceAll(pout, "fix-plan-TS", "X"), strings.ReplaceAll(gout, "fix-plan-TS", "X"))
	compare("after --apply-plan")

	pout = normPaths(runPythonScript(t, py, nil, pyCLI("graph-audit", "--reassign", pf)), py.WS)
	gout = goRun("graph-audit", "--reassign", gf)
	sameLines(t, "--reassign", pout, gout)
	compare("after --reassign")
	if len(newestFile(t, filepath.Join(gd.WS, "graph"), "backup-before-reassign-")) == 0 {
		t.Error("no backup")
	}
	// Python reads the plan file Go wrote, and the other way round
	py2 := normPaths(runPythonScript(t, py, nil, pyCLI("graph-audit", "--reassign", gf)), py.WS)
	if !strings.Contains(py2, "quoted links") {
		t.Errorf("python on the go plan file: %s", py2)
	}
	t.Log(gout)
}
