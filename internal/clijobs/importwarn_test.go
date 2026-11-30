package clijobs

// What fails after a document is stored (graph extraction, no usable model) leaves the file imported with a
// warning, and the document waiting for graph extraction; `graph` with no collection takes the waiting ones.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func warnDrop(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "drop")
	os.MkdirAll(dir, 0o755)
	body := "# Report 1\n\n" + strings.Repeat("Two witnesses saw a bright disc hover over the river for ten minutes. ", 20)
	if err := os.WriteFile(filepath.Join(dir, "r1.txt"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func warnEnv(t *testing.T, d *tdb, fm *fakeModel, lines *[]string) *Env {
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	env := fm.env(d, lines) // the real llm.Client, so the model check runs
	env.WorkerURL = newFakeWorker(t).srv.URL
	return env
}

func importedRow(t *testing.T, res map[string]any) map[string]any {
	t.Helper()
	l, _ := res["result"].([]any)
	if len(l) != 1 {
		t.Fatalf("result %v", res)
	}
	m := map[string]any{}
	for _, kv := range l[0].(jdict) {
		m[kv.K] = kv.V
	}
	return m
}

func pendingDocs(t *testing.T, d *tdb) int {
	var n int
	d.Pool.QueryRow(t.Context(), "SELECT count(*) FROM documents WHERE meta ? 'graph_pending'").Scan(&n)
	return n
}

func TestImportGraphFailureIsAWarning(t *testing.T) {
	d := newDB(t)
	replies := []canned{{Needle: "Extract a knowledge graph", Reply: "model is overloaded", Status: 400}}
	fm := newFakeModel(t, d, replies)
	var lines []string
	env := warnEnv(t, d, fm, &lines)
	res, err := Run(t.Context(), env, []string{"import", warnDrop(t), "--graph"})
	if err != nil {
		t.Fatal(err)
	}
	r := importedRow(t, res)
	out := strings.Join(lines, "\n")
	if r["status"] != "imported" || r["doc_id"] == nil {
		t.Fatalf("status %v: %v\n%s", r["status"], r["message"], out)
	}
	msg, _ := r["message"].(string)
	if !strings.HasPrefix(msg, "1 page; graph extraction failed: ") {
		t.Errorf("message %q", msg)
	}
	if !strings.Contains(out, ": imported as doc ") || !strings.Contains(out, "done: 1 imported, 0 already there, 0 failed") ||
		!strings.Contains(out, "1 imported with warnings") {
		t.Errorf("output:\n%s", out)
	}
	if pendingDocs(t, d) != 1 {
		t.Errorf("the document is not waiting for graph extraction")
	}
}

func TestImportWithoutModelSkipsGraph(t *testing.T) {
	d := newDB(t)
	fm := newFakeModel(t, d, nil)
	t.Setenv("ANTHROPIC_API_KEY", "")
	d.exec(t, "UPDATE model_aliases SET model='anthropic/claude-test', api_base=NULL WHERE alias='small'")
	var lines []string
	env := warnEnv(t, d, fm, &lines)
	res, err := Run(t.Context(), env, []string{"import", warnDrop(t), "--graph"})
	if err != nil {
		t.Fatal(err)
	}
	r := importedRow(t, res)
	msg, _ := r["message"].(string)
	if r["status"] != "imported" || msg != "1 page; graph extraction skipped: no chat model is ready (System → Models)" {
		t.Errorf("status %v message %q", r["status"], msg)
	}
	if n := len(fm.requests()); n != 0 {
		t.Errorf("%d model calls without a usable model", n)
	}
	if pendingDocs(t, d) != 1 {
		t.Fatal("the document is not waiting for graph extraction")
	}
	var reason string
	d.Pool.QueryRow(t.Context(), "SELECT meta->'graph_pending'->>'reason' FROM documents").Scan(&reason)
	if !strings.Contains(reason, "ANTHROPIC_API_KEY") {
		t.Errorf("pending reason %q", reason)
	}
	// still no model: `graph` with no collection skips them again and says so
	lines = nil
	if _, err := Run(t.Context(), env, []string{"graph"}); err != nil {
		t.Fatal(err)
	}
	if out := strings.Join(lines, "\n"); !strings.Contains(out, "graph extraction skipped for 1 document(s): no chat model is ready") {
		t.Errorf("graph without a model:\n%s", out)
	}
	// a model now: `graph` takes the waiting document and clears its mark
	d.exec(t, "UPDATE model_aliases SET model='openai/fake-small', api_base=$1 WHERE alias='small'", fm.srv.URL+"/v1")
	fm.canned = importReplies()
	lines = nil
	if _, err := Run(t.Context(), env, []string{"graph"}); err != nil {
		t.Fatal(err)
	}
	out := strings.Join(lines, "\n")
	if !strings.Contains(out, "graph from pages of 1 waiting document(s)") || pendingDocs(t, d) != 0 {
		t.Errorf("graph of the waiting documents (pending %d):\n%s", pendingDocs(t, d), out)
	}
	var at string
	d.Pool.QueryRow(t.Context(), "SELECT coalesce(meta->'graph'->>'at','') FROM documents").Scan(&at)
	if at == "" {
		t.Error("not marked as graphed")
	}
	var ents int
	d.Pool.QueryRow(t.Context(), "SELECT count(*) FROM entities").Scan(&ents)
	if ents == 0 {
		t.Error("no entities")
	}
	// nothing waiting: says so
	lines = nil
	Run(t.Context(), env, []string{"graph"})
	if out := strings.Join(lines, "\n"); !strings.Contains(out, "no documents are waiting for graph extraction") {
		t.Errorf("nothing waiting:\n%s", out)
	}
	// --doc: that document, graphed or not
	var id int64
	d.Pool.QueryRow(t.Context(), "SELECT id FROM documents").Scan(&id)
	lines = nil
	if _, err := Run(t.Context(), env, []string{"graph", "--doc", itoa(id)}); err != nil {
		t.Fatal(err)
	}
	if out := strings.Join(lines, "\n"); !strings.Contains(out, "graph from pages of 1 document(s): doc ") {
		t.Errorf("--doc:\n%s", out)
	}
	if _, err := Run(t.Context(), env, []string{"graph", "--doc", "999999"}); err == nil || !strings.Contains(err.Error(), "no document 999999") {
		t.Errorf("--doc of no document: %v", err)
	}
}

// The chain after an import, with no usable model: graph and sightings are skipped with a note (the documents
// wait for the graph), the other steps run, nothing fails.
func TestChainWithoutModel(t *testing.T) {
	d := newDB(t)
	fm := newFakeModel(t, d, nil)
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("HF_TOKEN", "")
	d.exec(t, "UPDATE model_aliases SET model='anthropic/claude-test', api_base=NULL WHERE alias='small'")
	d.exec(t, "INSERT INTO collections(name, slug, kind) VALUES('Drop', 'drop', 'records')")
	d.exec(t, `INSERT INTO documents(title, source, kind, meta, collection_id) VALUES('A', 'a', 'text', '{}', (SELECT id FROM collections))`)
	d.exec(t, "INSERT INTO doc_pages(document_id, idx, label, text) VALUES((SELECT id FROM documents), 0, '1', 'a bright disc')")
	var lines []string
	env := warnEnv(t, d, fm, &lines)
	env.NoSky, env.NoUAPStats = true, true
	out, err := env.runChain(t.Context(), "Drop", env.Say)
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Join(out, " | ")
	if !strings.HasPrefix(j, "graph extraction skipped for 1 document(s): no chat model is ready (System → Models); 1 waiting for it | sightings skipped: the extraction model cannot run (it needs a Hugging Face key (HF_TOKEN)); see System → Models") {
		t.Errorf("chain: %s", j)
	}
	if len(fm.requests()) != 0 || pendingDocs(t, d) != 1 {
		t.Errorf("model calls %d, pending %d", len(fm.requests()), pendingDocs(t, d))
	}
}

func itoa(n int64) string { return PyStr(n) }
