package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/llm"
	"dixie/internal/rag"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func TestBuildMessagesNotes(t *testing.T) {
	noKeys(t)
	ws := t.TempDir()
	hist := []llm.Message{llm.User("earlier"), llm.Assistant("reply")}
	a := Agent{Name: "osint", SystemPrompt: "You are OSINT.", Tools: []string{"search_knowledge", "check_text", "username_search", "http_get"}}
	b := BuildMessages(context.Background(), nil, nil, a, "who is x?", BuildOptions{History: hist, UseRAG: true, Workspace: ws, Scope: "  example.org  "})
	want := "You are OSINT.\n\nYou can call tools: search_knowledge, check_text, username_search, http_get. Use them instead of guessing. " +
		"File and shell tools operate inside the workspace " + ws + ". Some tools need operator approval; if one is denied, carry on without it." +
		"\n\n" + CitationRules + "\n\n" + EvidenceRules +
		"\n\nAuthorised engagement scope (set by the operator):\nexample.org\nActive testing, scanning and enumeration are permitted only " +
		"against targets inside this scope. Passive research on public information is fine for anything. If a target's scope status is unclear, ask before touching it."
	if b.Messages[0].Content != want {
		t.Errorf("system\n%q\nwant\n%q", b.Messages[0].Content, want)
	}
	if len(b.Messages) != 4 || b.Messages[1].Content != "earlier" || b.Messages[3].Role != "user" || b.Messages[3].Content != "who is x?" || b.NContext != 0 {
		t.Errorf("messages %+v", b.Messages)
	}
	// No tools: the prompt alone. No scope with an active tool: the no-scope rule.
	if got := BuildMessages(context.Background(), nil, nil, Agent{SystemPrompt: "p"}, "q", BuildOptions{}).Messages[0].Content; got != "p" {
		t.Errorf("no tools %q", got)
	}
	got := BuildMessages(context.Background(), nil, nil, Agent{SystemPrompt: "p", Tools: []string{"run_shell"}}, "q", BuildOptions{Workspace: ws}).Messages[0].Content
	if !strings.HasSuffix(got, "\n\nNo engagement scope is set. Passive research on public information is fine. Do not run active "+
		"scans, probes or tests against systems; ask the operator to set a scope with /scope first.") || strings.Contains(got, "Evidence grading") {
		t.Errorf("no scope %q", got)
	}
	// The default workspace is DIXIE_WORKSPACE, resolved.
	t.Setenv("DIXIE_WORKSPACE", ws+"/sub/../")
	if got := BuildMessages(context.Background(), nil, nil, Agent{Tools: []string{"x"}}, "q", BuildOptions{}).Messages[0].Content; !strings.Contains(got, "workspace "+ws+".") {
		t.Errorf("default workspace %q", got)
	}
}

type bagModels struct{ fail error }

func (m bagModels) Embed(_ context.Context, _ string, texts []string) ([][]float32, error) {
	if m.fail != nil {
		return nil, m.fail
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, 1024)
		for _, w := range strings.Fields(strings.ToLower(t)) {
			v[len(w)%1024]++
		}
		out[i] = v
	}
	return out, nil
}

func (bagModels) Rerank(_ context.Context, _, _ string, ps []string) ([]float64, error) {
	out := make([]float64, len(ps))
	for i := range ps {
		out[i] = 0.9 - float64(i)/10
	}
	return out, nil
}

func pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	p, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	c, err := p.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBuildMessagesWithLibrary(t *testing.T) {
	noKeys(t)
	t.Setenv("DIXIE_RERANK_MODEL", "r")
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/x")
	rag.ForgetConfig()
	p := pool(t)
	ctx := context.Background()
	var doc int64
	if err := p.QueryRow(ctx, "INSERT INTO documents(title, source, tags) VALUES('Hynek notes','t://1','{hynek}') RETURNING id").Scan(&doc); err != nil {
		t.Fatal(err)
	}
	vecs, _ := bagModels{}.Embed(ctx, "", []string{"close encounters of the third kind"})
	if _, err := p.Exec(ctx, "INSERT INTO chunks(document_id, idx, content, embedding) VALUES($1, 0, 'close encounters of the third kind', $2::text::vector)",
		doc, rag.VectorLiteral(vecs[0])); err != nil {
		t.Fatal(err)
	}
	a := Agent{SystemPrompt: "S", UseRAG: true}
	b := BuildMessages(ctx, p, bagModels{}, a, "third kind encounters", BuildOptions{UseRAG: true})
	if b.NContext != 1 || b.Search == nil || b.SearchError != nil {
		t.Fatalf("built %+v", b)
	}
	wantCtx := "S\n\nContext documents retrieved from the knowledge base:\n\n[1] (doc " + itoa(doc) + ": Hynek notes, #0, score "
	if !strings.HasPrefix(b.Messages[0].Content, wantCtx) || !strings.HasSuffix(b.Messages[0].Content, ", tags hynek)\nclose encounters of the third kind") {
		t.Errorf("system %q", b.Messages[0].Content)
	}
	// The agent's use_rag off, or the turn's: no search.
	a.UseRAG = false
	if b := BuildMessages(ctx, p, bagModels{}, a, "third kind", BuildOptions{UseRAG: true}); b.Search != nil || b.Messages[0].Content != "S" {
		t.Errorf("use_rag off %+v", b)
	}
	// Embedding down with keyword search on: keyword hits, flagged for the caller.
	a.UseRAG = true
	b = BuildMessages(ctx, p, bagModels{fail: errors.New("worker down")}, a, "encounters", BuildOptions{UseRAG: true})
	if b.Search == nil || !b.Search.KeywordOnly || b.NContext != 1 {
		t.Errorf("keyword fallback %+v", b)
	}
	// Embedding down and nothing to fall back to: the note Python adds.
	p.Exec(ctx, "INSERT INTO settings(key, value) VALUES('rag_hybrid', 'off')")
	rag.ForgetConfig()
	b = BuildMessages(ctx, p, bagModels{fail: errors.New("worker down")}, a, "encounters", BuildOptions{UseRAG: true})
	if b.SearchError == nil || b.Messages[0].Content != "S\n\n(Knowledge base unavailable: Error: embed query: worker down)" {
		t.Errorf("unavailable %q", b.Messages[0].Content)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestDescribeCall(t *testing.T) {
	s := Spec{Name: "web_search", SummaryKeys: []string{"query", "max_results"}}
	o, m := PreviewArgs(`{"max_results": 5, "query": "line one\nline two"}`)
	if got := s.DescribeCall(o); got != "web_search(query=line one line two, max_results=5)" {
		t.Errorf("%q", got)
	}
	if m["max_results"] != 5.0 {
		t.Errorf("preview %v", m)
	}
	// No summary keys: every argument in the model's order, Python's str() of each.
	s = Spec{Name: "t"}
	o, _ = PreviewArgs(`{"b": true, "a": null, "c": [1, "x", 2.5], "d": {"k": "it's"}, "e": 1e-5, "f": 3.0}`)
	if got := s.DescribeCall(o); got != `t(b=True, a=None, c=[1, 'x', 2.5], d={'k': "it's"}, e=1e-05, f=3.0)` {
		t.Errorf("%q", got)
	}
	long := strings.Repeat("é", 90)
	o, _ = PreviewArgs(`{"q": "` + long + `"}`)
	if got := s.DescribeCall(o); got != "t(q="+strings.Repeat("é", 80)+"…)" {
		t.Errorf("%q", got)
	}
	o, m = PreviewArgs(`not json`)
	if got := s.DescribeCall(o); got != "t(raw=not json)" || m["raw"] != "not json" {
		t.Errorf("%q %v", got, m)
	}
	if o, m = PreviewArgs("  "); len(o) != 0 || len(m) != 0 {
		t.Error("blank args")
	}
}

func TestTruncateAndSecrets(t *testing.T) {
	if Truncate("abc", 3) != "abc" || Truncate("abcdé", 3) != "abc\n\n[truncated 2 chars]" {
		t.Error("truncate")
	}
	for p, want := range map[string]bool{"/w/.env": true, "/w/.env.local": true, "/w/a.pem": true, "/w/id_rsa.pub": true,
		"/w/my_secret_notes.txt": true, "/w/.ssh/config": true, "/w/x/.aws/creds": true, "/w/credentials.json": true,
		"/w/report.md": false, "/w/env.txt": false, "/w/keys.txt": false} {
		if IsSecretFile(p) != want {
			t.Errorf("%s: %v", p, !want)
		}
	}
	ws := t.TempDir()
	os.MkdirAll(filepath.Join(ws, "sub"), 0o755)
	if got, err := ResolveInWorkspace(ws, "sub/../notes.md"); err != nil || got != filepath.Join(resolvePath(ws), "notes.md") {
		t.Errorf("inside %q %v", got, err)
	}
	if _, err := ResolveInWorkspace(ws, "../escape"); err == nil || !strings.Contains(err.Error(), "outside the workspace") {
		t.Errorf("outside %v", err)
	}
	if _, err := ResolveInWorkspace(ws, "/etc/passwd"); err == nil {
		t.Error("absolute outside accepted")
	}
	if _, err := ResolveInWorkspace(ws, "sub/.env"); err == nil || !strings.Contains(err.Error(), "secrets file") {
		t.Errorf("secret %v", err)
	}
}

func TestRegistryHelpers(t *testing.T) {
	b := newBridge(t, nil)
	r := registry(t, b)
	if r.Names()[0] != "call_api" || len(r.Names()) != 6 {
		t.Errorf("names %v", r.Names())
	}
	if got := r.ExpandGrants([]string{"mcp:box", "search_knowledge", "mcp_thing", "search_knowledge"}); !reflect.DeepEqual(got, []string{"mcp_thing", "search_knowledge"}) {
		t.Errorf("expand %v", got)
	}
	ov := r.CatalogOverrides()
	if ov.IsEnabled("web_search") || !ov.IsEnabled("search_knowledge") {
		t.Errorf("catalog overrides %+v", ov)
	}
	a, dropped := r.WebAgent(Agent{Tools: []string{"mcp:box", "search_knowledge"}})
	if !reflect.DeepEqual(a.Tools, []string{"search_knowledge"}) || !reflect.DeepEqual(dropped, []string{"mcp_thing"}) {
		t.Errorf("web agent %v %v", a.Tools, dropped)
	}
	ra := r.ReaderAgent(Agent{Tools: []string{"run_shell"}}, Overrides{"read_document": {Enabled: true, Approval: "always"}})
	if !reflect.DeepEqual(ra.Tools, []string{"search_knowledge"}) {
		t.Errorf("reader %v", ra.Tools)
	}
	if !ov.NeedsApproval("x", true) || (Overrides{"x": {Approval: "never"}}).NeedsApproval("x", true) {
		t.Error("needs approval")
	}
	// A wrong token is refused without leaking it.
	bad := &Bridge{Base: b.URL, Token: "wrong"}
	if _, err := bad.Catalog(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 403") || strings.Contains(err.Error(), "wrong") {
		t.Errorf("bad token %v", err)
	}
}

func TestDatabaseOverridesAgentsAndCallAPI(t *testing.T) {
	noKeys(t)
	p := pool(t)
	ctx := context.Background()
	for _, q := range []string{
		"INSERT INTO tool_settings(name, enabled, approval) VALUES ('web_search', false, NULL), ('run_shell', true, 'never')",
		"INSERT INTO agents(name, model, system_prompt, temperature, use_rag, tools) VALUES ('osint', 'big', 'Find.', 0.30000001, true, '{search_knowledge,call_api}')",
		"INSERT INTO integrations(name, base_url, approval) VALUES ('Shodan', 'https://api.shodan.io/v1/', 'writes'), ('Wiki', 'https://w.org', 'never')",
	} {
		if _, err := p.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	ov, err := LoadOverrides(ctx, p)
	if err != nil || ov.IsEnabled("web_search") || ov.NeedsApproval("run_shell", true) || !ov.IsEnabled("x") {
		t.Errorf("overrides %+v %v", ov, err)
	}
	a, err := GetAgentByName(ctx, p, "osint")
	if err != nil || a.Model != "big" || a.Temperature != 0.3 || !reflect.DeepEqual(a.Tools, []string{"search_knowledge", "call_api"}) || !a.UseRAG {
		t.Errorf("agent %+v %v", a, err)
	}
	if b, err := GetAgent(ctx, p, a.ID); err != nil || b.Name != "osint" {
		t.Errorf("by id %+v %v", b, err)
	}
	for _, c := range []struct {
		args  map[string]any
		ov    Overrides
		ask   bool
		label string
		url   string
	}{
		{map[string]any{"integration": "shodan", "method": "get", "path": "/host/1.1.1.1"}, nil, false, "call_api:Shodan", "https://api.shodan.io/v1/host/1.1.1.1"},
		{map[string]any{"integration": "shodan", "method": "post", "path": "scan"}, nil, true, "call_api:Shodan", "https://api.shodan.io/v1/scan"},
		{map[string]any{"integration": "wiki", "method": "post", "path": "x"}, nil, false, "call_api:Wiki", "https://w.org/x"},
		{map[string]any{"integration": "wiki", "method": "get", "path": "x"}, Overrides{"call_api": {Enabled: true, Approval: "always"}}, true, "call_api:Wiki", "https://w.org/x"},
		{map[string]any{"integration": "nope", "method": "post", "path": "x"}, nil, false, "call_api:nope", "x"},
	} {
		ask, label, shown := callAPIApproval(ctx, p, c.ov, c.args)
		if ask != c.ask || label != c.label || shown["url"] != c.url {
			t.Errorf("%v: ask %v label %q shown %v", c.args, ask, label, shown)
		}
	}

	// A turn with a database reads tool_settings fresh: web_search is not offered, run_shell needs no approval.
	m := newLLM(t, turn{calls: [][2]string{{"run_shell", `{"command": "id"}`}}}, turn{text: []string{"ok"}})
	br := newBridge(t, nil)
	deps := Deps{LLM: &llm.Client{}, Registry: registry(t, br), DB: p, Fallback: &Fallback{}}
	ag := researcher
	if _, err := collect(t, Run(ctx, deps, ag, []llm.Message{llm.User("q")}, Options{Model: m.ref()})); err != nil {
		t.Fatal(err)
	}
	if got := toolNames(m.requests()[0].Body); !reflect.DeepEqual(got, []string{"search_knowledge", "read_document", "run_shell", "call_api"}) {
		t.Errorf("offered %v", got)
	}
	if c := br.got(); len(c) != 1 || c[0].Name != "run_shell" {
		t.Errorf("bridge %+v", c)
	}
}

func TestOfflineAliasFromDatabase(t *testing.T) {
	noKeys(t)
	t.Setenv("HF_TOKEN", "hf_test")
	t.Setenv("DIXIE_RERANK_MODEL", "")
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/x")
	rag.ForgetConfig()
	p := pool(t)
	ctx := context.Background()
	hosted := newLLM(t, turn{status: 500, errBody: `{"error": "boom"}`})
	offline := newLLM(t, turn{text: []string{"Hynek wrote it [1]."}})
	t.Setenv("OFFLINE_API_BASE", offline.URL+"/v1")
	var doc int64
	p.QueryRow(ctx, "INSERT INTO documents(title, source) VALUES('The Hynek UFO Report','t://h') RETURNING id").Scan(&doc)
	p.Exec(ctx, "INSERT INTO doc_pages(document_id, idx, label, text) VALUES($1, 0, '7', '')", doc)
	vecs, _ := bagModels{}.Embed(ctx, "", []string{"who wrote the report"})
	p.Exec(ctx, "INSERT INTO chunks(document_id, idx, content, embedding, page_idx) VALUES($1, 0, $2, $3::text::vector, 0)",
		doc, "Hynek   wrote\nthe report", rag.VectorLiteral(vecs[0]))
	p.Exec(ctx, "INSERT INTO model_aliases(alias, model, api_base, tool_mode) VALUES ('offline', 'openai/qwen3.5-4b', 'env:OFFLINE_API_BASE', 'native')")
	deps := Deps{LLM: &llm.Client{HFBase: hosted.URL + "/v1"}, Registry: NewRegistry(), DB: p, Models: bagModels{},
		Down: &llm.DownRegistry{}, Fallback: &Fallback{Alias: "offline", Passages: 4, MaxTokens: 300}}
	ref := llm.ModelRef{Model: "huggingface/zai-org/GLM-5.3", Alias: "big", ToolMode: "native"}
	evs, err := collect(t, Run(ctx, deps, researcher, []llm.Message{llm.User("who wrote the report")}, Options{Model: ref}))
	if err != nil {
		t.Fatal(err)
	}
	f := finalOf(t, evs)
	want := "_Hosted model unavailable (HTTP 500). Answering offline with **offline** (qwen3.5-4b) from the 1 best library " +
		"passage(s), without tools or earlier messages: slower and less thorough than usual._\n\nHynek wrote it [1]." +
		"\n\n**Passages used**\n[1] doc " + itoa(doc) + ": The Hynek UFO Report, p. 7"
	if f.Text != want {
		t.Errorf("final\n%q\nwant\n%q", f.Text, want)
	}
	um := offline.requests()[0].Body["messages"].([]any)[1].(map[string]any)["content"]
	if um != "Passages:\n\n[1] The Hynek UFO Report, p. 7:\nHynek wrote the report\n\nQuestion: who wrote the report" {
		t.Errorf("offline prompt %q", um)
	}
	if offline.requests()[0].Body["max_tokens"] != 300.0 {
		t.Error("max tokens")
	}
	// The offline alias unset: the notice Python gives.
	t.Setenv("OFFLINE_API_BASE", "")
	deps.Down = &llm.DownRegistry{}
	evs, err = collect(t, Run(ctx, deps, researcher, []llm.Message{llm.User("q")}, Options{Model: ref}))
	if err != nil {
		t.Fatal(err)
	}
	if f := finalOf(t, evs); f.Text != "_The hosted model is unavailable (HTTP 500) and the offline model isn't set up: "+
		"model alias 'offline' needs OFFLINE_API_BASE to be set (endpoint for openai/qwen3.5-4b)_" {
		t.Errorf("not set up %q", f.Text)
	}
}
