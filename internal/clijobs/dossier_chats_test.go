package clijobs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dixie/internal/dossierchat"
)

// Answers filed from the chat outlive a rebuild of the dossier (canned summary, fake embedder), and changing them
// rewrites the files and the library copy without one.
func TestDossierChatsSurviveRebuild(t *testing.T) {
	ctx := context.Background()
	d := newDB(t)
	seedDossier(t, d)
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	fm := newFakeModel(t, d, []canned{{Needle: "case dossier about one UAP incident", Reply: dosReply}})
	fw := newFakeWorker(t)
	build := func() {
		var lines []string
		if _, err := Run(ctx, importEnv(t, d, fm, fw, &lines), []string{"dossier", "e:1"}); err != nil {
			t.Fatal(err)
		}
	}
	const slug = "socorro-new-mexico-1964-04-24"
	read := func(ext string) string {
		b, err := os.ReadFile(filepath.Join(d.WS, "dossiers", slug+ext))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	libText := func() (string, int) {
		var text string
		var n int
		if err := d.Pool.QueryRow(ctx, `SELECT p.text, (SELECT count(*) FROM chunks c WHERE c.document_id=d.id) FROM documents d
			JOIN doc_pages p ON p.document_id=d.id WHERE d.source=$1`, "dossier:"+slug).Scan(&text, &n); err != nil {
			t.Fatal(err)
		}
		return text, n
	}
	build()
	generated, genJSON := read(".md"), read(".json")

	d.exec(t, "INSERT INTO conversations(id, title) VALUES (1, 'Socorro')")
	d.exec(t, `INSERT INTO messages(id, conversation_id, role, content) VALUES (1, 1, 'user', 'Who saw the Socorro landing?'),
		(2, 1, 'assistant', 'Police officer Lonnie Zamora saw “a shiny object land near Socorro” [doc 1 p. 12]. Hector Quintanilla investigated it [doc 1 p. 12].')`)
	a, err := dossierchat.FromMessage(ctx, d.Pool, 2)
	if err != nil {
		t.Fatal(err)
	}
	a.Slug, a.Note = slug, "Compare with the Blue Book card."
	a.Check = dossierchat.RunCheck(ctx, d.Pool, a.Citations, dossierchat.CheckOpts{Site: "test"})
	if err := dossierchat.Insert(ctx, d.Pool, a); err != nil {
		t.Fatal(err)
	}
	// through the hook the web routes use
	if err := dossierchat.DoRefresh(ctx, dossierchat.Env{Pool: d.Pool, Workspace: d.WS, Worker: fw.srv.URL}, slug); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		md := read(".md")
		if normDossier(dossierchat.Base(md), d) != normDossier(generated, d) {
			t.Errorf("%s: the generated part changed", when)
		}
		for _, w := range []string{"\n## From research chats\n", "### Who saw the Socorro landing?",
			"- [doc 1 p. 12](/doc/1?label=12): verified (the quoted words are on doc 1 p. 12)",
			"- [doc 1 p. 12](/doc/1?label=12): verified (every figure and name of the sentence is on doc 1 p. 12)",
			"**Note:** Compare with the Blue Book card."} {
			if !strings.Contains(md, w) {
				t.Errorf("%s: md lacks %q", when, w)
			}
		}
		if h := read(".html"); !strings.Contains(h, "<h2>From research chats</h2>") || !strings.Contains(h, "<h3>Who saw the Socorro landing?</h3>") {
			t.Errorf("%s: html lacks the section", when)
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(read(".json")), &meta); err != nil {
			t.Fatal(err)
		}
		if cs, _ := meta["chats"].([]any); len(cs) != 1 || meta["label"] != "Socorro, New Mexico, 1964-04-24" || meta["reports"] != 3.0 {
			t.Errorf("%s: json %v", when, meta)
		}
		text, n := libText()
		if !strings.Contains(text, "## From research chats") || !strings.Contains(text, "Compare with the Blue Book card.") || n == 0 {
			t.Errorf("%s: library copy (%d chunks):\n%s", when, n, text)
		}
	}
	check("after adding")
	build()
	check("after the rebuild")

	if slug2, err := dossierchat.Remove(ctx, d.Pool, a.ID); err != nil || slug2 != slug {
		t.Fatal(slug2, err)
	}
	env := importEnv(t, d, fm, fw, new([]string))
	if err := env.dosRefresh(ctx, slug, "web"); err != nil {
		t.Fatal(err)
	}
	if md := read(".md"); normDossier(md, d) != normDossier(generated, d) {
		t.Errorf("after removing: md\n%s", md)
	}
	if js := read(".json"); normDossier(js, d) != normDossier(genJSON, d) {
		t.Errorf("after removing: json\n%s\nwant\n%s", js, genJSON)
	}
	if text, _ := libText(); strings.Contains(text, "research chats") {
		t.Error("after removing: the library copy keeps the section")
	}
}
