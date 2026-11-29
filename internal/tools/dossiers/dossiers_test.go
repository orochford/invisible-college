package dossiers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	_ "dixie/internal/clijobs" // the dossier's files and library copy (dossierchat.Refresh)
	"dixie/internal/db"
	"dixie/internal/dossierchat"
	"dixie/internal/testdb"
	"dixie/migrations"
)

type models struct{}

func (models) Embed(_ context.Context, _ string, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = make([]float32, 1024)
		out[i][0] = 1
	}
	return out, nil
}
func (models) Rerank(_ context.Context, _, _ string, p []string) ([]float64, error) {
	return make([]float64, len(p)), nil
}

func TestAddToDossier(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	for _, q := range []string{
		"INSERT INTO agents(id, name, model, system_prompt) VALUES (1, 'Dixie', 'fake', 'x')",
		"INSERT INTO documents(id, title, source) VALUES (1, 'The Socorro Landing', 'book:socorro')",
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES (1, 0, '12', 'Police officer Lonnie Zamora saw a shiny object land near Socorro in 1964.')",
		"SELECT setval('documents_id_seq', 10)",
		"INSERT INTO conversations(id, title) VALUES (1, 'Socorro'), (2, 'Empty')",
		`INSERT INTO messages(id, conversation_id, role, content, agent_id) VALUES (1, 1, 'user', 'Who saw it?', NULL),
			(2, 1, 'assistant', 'Lonnie Zamora saw it in 1964 [doc 1 p. 12].', 1), (3, 1, 'user', 'File that in the Socorro dossier.', NULL),
			(4, 2, 'user', 'Hello', NULL)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	ws := t.TempDir()
	dir := filepath.Join(ws, "dossiers")
	os.MkdirAll(dir, 0o755)
	for _, s := range []string{"socorro-1964", "socorro-1967"} {
		os.WriteFile(filepath.Join(dir, s+".md"), []byte("# Dossier: "+s+"\n"), 0o644)
		os.WriteFile(filepath.Join(dir, s+".json"), []byte(`{"label": "Socorro `+s[8:]+`", "reports": 1}`), 0o644)
	}
	env := &agent.NativeEnv{DB: pool, Workspace: ws, Models: models{}}
	reg := agent.NativeRegistry(ctx, env)
	tl, ok := reg.Get("add_to_dossier")
	if !ok || !tl.ApprovalDefault || tl.Group != "library edit" || tl.Source != "built-in" {
		t.Fatalf("catalog entry: %+v %v", tl, ok)
	}
	ag := agent.Agent{ID: 1, Name: "Dixie", Model: "fake", Tools: []string{"add_to_dossier"}}
	asked := 0
	run := func(conv int64, approve bool, args string) (bool, string) {
		ex := agent.Executing{Registry: reg, Overrides: agent.Overrides{}, Turn: agent.TurnContext{Kind: "chat", Conversation: conv},
			Approve: func(context.Context, agent.Agent, string, map[string]any) bool { asked++; return approve }}
		ok, out, _ := agent.Execute(ctx, ex, ag, "add_to_dossier", args)
		return ok, out
	}

	// approval is asked, and a refusal files nothing
	if ok, out := run(1, false, `{"dossier": "socorro-1964"}`); ok || out != agent.DeniedText || asked != 1 {
		t.Fatalf("denied: %v %q (asked %d)", ok, out, asked)
	}
	// the latest saved answer, into a dossier named by its title
	ok, out := run(1, true, `{"dossier": "Socorro 1964", "note": "as asked"}`)
	if !ok || !strings.Contains(out, `Filed into an existing dossier, "Socorro 1964" (/dossier/view/socorro-1964#chats), as attachment 1.`) ||
		!strings.Contains(out, "Citations checked: 1 verified, 0 mismatch, 0 unchecked.") || strings.Contains(out, "not updated") {
		t.Fatalf("filed: %v %q", ok, out)
	}
	a, _ := dossierchat.Get(ctx, pool, 1)
	if a.Question != "Who saw it?" || a.Answer != "Lonnie Zamora saw it in 1964 [doc 1 p. 12]." || a.AddedBy != "Dixie" || a.Note != "as asked" ||
		len(a.MessageIDs) != 2 || a.Agent != "Dixie" {
		t.Errorf("attachment: %+v", a)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "socorro-1964.md")); !strings.Contains(string(b), "filed by Dixie") {
		t.Errorf("md:\n%s", b)
	}
	// an answer given as text: the latest question, into a new dossier
	ok, out = run(1, true, `{"new_title": "Zamora", "answer": "Zamora was a police officer of Albuquerque [doc 1 p. 12]."}`)
	if !ok || !strings.Contains(out, `Filed into a new dossier from chats, "Zamora" (/dossier/view/zamora#chats)`) ||
		!strings.Contains(out, "0 verified, 1 mismatch") || !strings.Contains(out, "D1 /doc/1?label=12: not on doc 1 p. 12: Albuquerque") {
		t.Fatalf("new: %v %q", ok, out)
	}
	if a, _ := dossierchat.Get(ctx, pool, 2); a.Question != "File that in the Socorro dossier." || a.MessageIDs[0] != 3 || a.Model != "fake" {
		t.Errorf("given answer: %+v", a)
	}
	for _, c := range []struct {
		conv int64
		args string
		want string
	}{{1, `{"dossier": "socorro"}`, "several dossiers match \"socorro\": socorro-1964 (Socorro 1964), socorro-1967 (Socorro 1967)"},
		{1, `{"dossier": "roswell"}`, `no dossier matches "roswell"`},
		{1, `{}`, "say which dossier"},
		{2, `{"dossier": "socorro-1967"}`, "this conversation has no saved answer yet"},
		{0, `{"dossier": "socorro-1967"}`, "not in a conversation: give the answer to file"}} {
		if ok, out := run(c.conv, true, c.args); ok || !strings.Contains(out, c.want) {
			t.Errorf("%s: %v %q", c.args, ok, out)
		}
	}
	// not granted: not run
	ag.Tools = nil
	if ok, out := run(1, true, `{"dossier": "socorro-1964"}`); ok || !strings.Contains(out, "not available to this agent") {
		t.Errorf("ungranted: %q", out)
	}
}
