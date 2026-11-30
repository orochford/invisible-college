package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
	"dixie/internal/config"
	"dixie/internal/feedpack"
	"dixie/internal/llm"
	"dixie/internal/profile"
	_ "dixie/internal/tools/library"  // search_knowledge, news_feeds, list_collections
	_ "dixie/internal/tools/webtools" // http_get, fetch_files and the others the Source builder is granted
)

// sites are the local web: an open site with a news page advertising its RSS feed, a release page linking
// PDFs, a CSV dataset and an API answer; and a site whose robots.txt keeps programs out.
type sites struct {
	open, closed *httptest.Server
	mu           sync.Mutex
	uas          []string // every User-Agent the sites saw
	closedPaths  []string // what the closed site was asked for
}

func newSites(t *testing.T) *sites {
	s := &sites{}
	rec := func(r *http.Request) {
		s.mu.Lock()
		s.uas = append(s.uas, r.UserAgent())
		s.mu.Unlock()
	}
	s.open = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec(r)
		switch r.URL.Path {
		case "/robots.txt":
			w.Write([]byte("User-agent: *\nDisallow: /private/\n"))
		case "/news/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte(`<html><head><title>Sky Watch News</title>
<link rel="alternate" type="application/rss+xml" title="RSS" href="/news/feed.xml"></head>
<body><h1>News</h1><a href="/terms">Terms of use</a></body></html>`))
		case "/news/feed.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Sky Watch News</title><link>` + s.open.URL + `/news/</link>
<item><title>Lights over the harbour</title><link>` + s.open.URL + `/news/1</link><guid>n1</guid></item>
<item><title>Radar report released</title><link>` + s.open.URL + `/news/2</link><guid>n2</guid></item>
<item><title>Archive opens its files</title><link>` + s.open.URL + `/news/3</link><guid>n3</guid></item>
</channel></rss>`))
		case "/releases/":
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<html><head><title>Case file releases</title></head><body>
<a href="/files/case-001.pdf">Case 001</a> <a href="/files/case-002.pdf">Case 002</a>
<a href="/files/bundle.zip">All files</a> <a href="/developers/api">Developer API</a></body></html>`))
		case "/data/sightings.csv":
			w.Header().Set("Content-Type", "text/csv")
			w.Write([]byte("date,place,shape\n1952-07-19,Washington DC,lights\n1965-12-09,Kecksburg,acorn\n"))
		case "/api/v1/cases":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"cases": [{"id": 1, "title": "Case 001"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.open.Close)
	s.closed = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec(r)
		s.mu.Lock()
		s.closedPaths = append(s.closedPaths, r.URL.Path)
		s.mu.Unlock()
		switch r.URL.Path {
		case "/robots.txt":
			w.Write([]byte("User-agent: *\nDisallow: /\n"))
		default:
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<html><body><a href="/files/secret.pdf">a file</a></body></html>`))
		}
	}))
	t.Cleanup(s.closed.Close)
	return s
}

// onlyRobots fails when the closed site was asked for anything but its robots.txt.
func (s *sites) onlyRobots(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.closedPaths {
		if p != "/robots.txt" {
			t.Errorf("the robots-disallowed site was asked for %s", p)
		}
	}
}

// honestUA fails when a request went out with another User-Agent than the app's.
func (s *sites) honestUA(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ua := range s.uas {
		if ua != clijobs.UserAgent && !strings.HasPrefix(ua, "dixie-flatline/") {
			t.Errorf("a request went out with the User-Agent %q", ua)
		}
	}
}

// ── the agent: seed, tools, preset ─────────────────────────────────────────────────────────────────────────

func uapAgent(t *testing.T) agent.ProfileAgent {
	t.Helper()
	isolate(t)
	cfg := config.Config{Repo: filepath.Join("..", "..", ".."), DatabaseURL: "postgresql://u:p@h:1/dixie_osint"}
	p, err := profile.Load(cfg, "invisible-college")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range agent.ProfileAgents(p.Agents) {
		if a.Name == "source-builder" {
			return a
		}
	}
	t.Fatal("the UAP area has no source-builder agent")
	return agent.ProfileAgent{}
}

func TestSourceBuilderSeed(t *testing.T) {
	a := uapAgent(t)
	if a.Model == nil || *a.Model != "role:chat" || a.Temperature != 0.2 {
		t.Errorf("model %v temperature %v", a.Model, a.Temperature)
	}
	want := []string{"source_probe", "source_subscribe", "source_watch", "integration_add", "source_record", "http_get",
		"web_search", "archive_lookup", "archive_snapshots", "fetch_files", "list_integrations", "read_integration_docs",
		"call_api", "news_feeds", "list_collections", "search_knowledge"}
	if !slices.Equal(a.Tools, want) {
		t.Errorf("tools:\n%v\nwant\n%v", a.Tools, want)
	}
	// a narrow list: no shell, no deleting, no OSINT recon, no graph edits
	for _, bad := range []string{"run_shell", "run_python", "write_file", "delete_document", "subdomains", "graph_merge", "news_subscribe"} {
		if slices.Contains(a.Tools, bad) {
			t.Errorf("the Source builder has %s", bad)
		}
	}
	for _, must := range []string{"robots.txt", "User-Agent", "source_probe", "Set nothing up until the researcher says yes",
		"secret_name", "Keys for integrations", "source_record", "Sources added", "401, 403 or 429", "proxies"} {
		if !strings.Contains(a.SystemPrompt, must) {
			t.Errorf("the prompt doesn't say %q", must)
		}
	}
	// the preset expands to the five tools, and each granted tool is in the UAP area's catalog
	if got := agent.ExpandToolPresets([]string{"sources"}); !slices.Equal(got, Names) {
		t.Errorf("preset sources = %v", got)
	}
	for _, n := range Names {
		s := specs[n]
		want := n == "source_subscribe" || n == "source_watch" || n == "integration_add"
		if s.ApprovalDefault != want {
			t.Errorf("%s approval_default %v, want %v", n, s.ApprovalDefault, want)
		}
	}
}

func TestSourceBuilderSeededIntoDatabase(t *testing.T) {
	a := uapAgent(t)
	pool := newPool(t)
	ctx := context.Background()
	tables := []map[string]any{{"name": "curator", "system_prompt": "x", "tools": []any{"read_only"}},
		{"name": a.Name, "system_prompt": a.SystemPrompt, "model": "role:chat", "temperature": 0.2,
			"tools": []any{"sources", "http_get", "web_search", "archive_lookup", "archive_snapshots", "fetch_files",
				"list_integrations", "read_integration_docs", "call_api", "news_feeds", "list_collections", "search_knowledge"}}}
	// an older database that already had the area's agents: the new one is added once
	if _, err := pool.Exec(ctx, "INSERT INTO agents(name, system_prompt, tools) VALUES('curator', 'x', '{}')"); err != nil {
		t.Fatal(err)
	}
	pool.Exec(ctx, `INSERT INTO settings(key, value) VALUES('profile_agents_seeded:invisible-college', '["curator"]')`)
	if err := agent.SeedDefaults(ctx, pool, tables, nil, "invisible-college", "curator"); err != nil {
		t.Fatal(err)
	}
	got, err := agent.GetAgentByName(ctx, pool, "source-builder")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Tools, a.Tools) {
		t.Errorf("seeded tools %v", got.Tools)
	}
}

// ── integration_add ────────────────────────────────────────────────────────────────────────────────────────

const goodTOML = `name = "skyarchive"
description = "Sky Archive case API: search cases and fetch their files."
base_url = "https://api.skyarchive.example/v1"
auth_header = "X-Api-Key"
auth_template = "{secret}"
secret_name = "SKYARCHIVE_API_KEY"
key_optional = true
approval = "writes"
`

func TestParseIntegration(t *testing.T) {
	in, err := ParseIntegration("skyarchive", goodTOML)
	if err != nil {
		t.Fatal(err)
	}
	if in.SecretName != "SKYARCHIVE_API_KEY" || in.AuthHeader != "X-Api-Key" || !in.KeyOptional {
		t.Fatalf("%+v", in)
	}
	open, err := ParseIntegration("openapi", `base_url = "https://open.example/api"`)
	if err != nil || open.Approval != "writes" || open.SecretName != "" {
		t.Fatalf("%+v %v", open, err)
	}
	bad := []struct{ name, toml, why string }{
		{"../evil", goodTOML, "bad name"},
		{"a/b", goodTOML, "bad name"},
		{"..", goodTOML, "bad name"},
		{"Sky", goodTOML, "bad name"},
		{"sky.toml", goodTOML, "bad name"},
		{"skyarchive", `name = "skyarchive"` + "\nbase_url = \"https://x.example\"\nbroken = [", "not valid TOML"},
		{"skyarchive", "name = 'other'\nbase_url = 'https://x.example'", "is not"},
		{"skyarchive", "base_url = 'https://x.example'\napi_key = 'abc'", "unknown field"},
		{"skyarchive", "base_url = 'https://x.example'\n[headers]\nX = 'y'", "unknown field"},
		{"skyarchive", "base_url = 'https://x.example/v1?api_key=sk-live-1234567890abcdef'", "query"},
		{"skyarchive", "base_url = 'https://user:pass@x.example'", "user name or password"},
		{"skyarchive", "base_url = 'ftp://x.example'", "http(s)"},
		{"skyarchive", "description = 'x'", "base_url is needed"},
		{"skyarchive", "base_url = 'https://x.example'\nsecret_name = 'SKY'\nauth_template = 'Prefix Words For Testing That Run On And On And On Past The Limit {secret}'", "too long"},
		{"skyarchive", "base_url = 'https://x.example'\nsecret_name = 'SKY_KEY'\nauth_template = 'Token 9f8e7d6c5b4a39281706f5e4d3c2b1a0{secret}'", "key or token"},
		{"skyarchive", "base_url = 'https://x.example'\nsecret_name = 'SKY_KEY'\nauth_template = 'Bearer'", "{secret}"},
		{"skyarchive", "base_url = 'https://x.example'\ndescription = 'use key ghp_abcdefghijklmnopqrstuvwxyz0123456789'", "key or token"},
		{"skyarchive", "base_url = 'https://x.example'\ndescription = 'api_key: 4f9a8b7c6d5e4f3a2b1c'", "key or token"},
		{"skyarchive", "base_url = 'https://x.example'\nsecret_name = 'lower_case'", "UPPER_CASE"},
		{"skyarchive", "base_url = 'https://x.example'\nsecret_name = 'OPENAI_API_KEY'", "reserved"},
		{"skyarchive", "base_url = 'https://x.example'\nsecret_name = 'ANTHROPIC_API_KEY'", "reserved"},
		{"skyarchive", "base_url = 'https://x.example'\nsecret_name = 'DATABASE_URL'", "reserved"},
		{"skyarchive", "base_url = 'https://x.example'\nsecret_name = 'DIXIE_WEB_TOKEN'", "reserved"},
		{"skyarchive", "base_url = 'https://x.example'\napproval = 'sometimes'", "one of"},
		{"skyarchive", "base_url = 'https://x.example'\nauth_template = 'Basic abc'", "without secret_name"},
	}
	for _, c := range bad {
		if _, err := ParseIntegration(c.name, c.toml); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s / %q: %v, want %q", c.name, c.toml, err, c.why)
		}
	}
}

func TestIntegrationAdd(t *testing.T) {
	home := isolate(t)
	pool := newPool(t)
	env := newEnv(t, pool)
	dir := IntegrationsDir()
	if !strings.HasPrefix(dir, home) {
		t.Fatalf("integrations go to %s, not under the test's %s", dir, home)
	}
	docs := "# Sky Archive API\n\nSource: https://skyarchive.example/docs (read 2026-11-30).\n\n`GET /cases?q=...` with header X-Api-Key: <API key>."
	args := js(map[string]any{"name": "skyarchive", "toml": goodTOML, "docs": docs})
	// approval first: denied, nothing written
	ok, out, asked := call(t, env, "integration_add", args, false)
	if ok || !asked || !strings.Contains(out, "denied") {
		t.Fatalf("denied: %v %v %s", ok, asked, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "skyarchive.toml")); !os.IsNotExist(err) {
		t.Fatal("written without approval")
	}
	ok, out, _ = call(t, env, "integration_add", args, true)
	if !ok || !strings.Contains(out, "SKYARCHIVE_API_KEY") || !strings.Contains(out, "Keys for integrations") {
		t.Fatalf("%v %s", ok, out)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "skyarchive.toml"))
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseIntegration("skyarchive", strings.Replace(string(raw), "docs = \"skyarchive.md\"\n", "", 1))
	if err != nil || back.BaseURL != "https://api.skyarchive.example/v1" || !strings.Contains(string(raw), `docs = "skyarchive.md"`) {
		t.Fatalf("%v\n%s", err, raw)
	}
	if md, _ := os.ReadFile(filepath.Join(dir, "skyarchive.md")); !strings.Contains(string(md), "Sky Archive API") {
		t.Fatalf("docs: %s", md)
	}
	var base, secret, approval string
	var docID *int64
	if err := pool.QueryRow(context.Background(), "SELECT base_url, secret_name, approval, docs_document_id FROM integrations WHERE name='skyarchive'").
		Scan(&base, &secret, &approval, &docID); err != nil || secret != "SKYARCHIVE_API_KEY" || approval != "writes" || docID == nil {
		t.Fatalf("registered: %v %s %s %v", err, secret, approval, docID)
	}
	// list_integrations (call_api's list) shows it, with its key missing
	if _, out, _ := call(t, env, "list_integrations", "{}", false); !strings.Contains(out, "skyarchive") || !strings.Contains(out, "MISSING: SKYARCHIVE_API_KEY") {
		t.Errorf("list_integrations: %s", out)
	}
	// again without replace: refused; with replace: done
	if ok, out, _ := call(t, env, "integration_add", args, true); ok || !strings.Contains(out, "exists already") {
		t.Errorf("second add: %v %s", ok, out)
	}
	if ok, out, _ := call(t, env, "integration_add", js(map[string]any{"name": "skyarchive", "toml": goodTOML, "replace": true}), true); !ok {
		t.Errorf("replace: %s", out)
	}
	// refused: a key in the docs, a key in the TOML, a path out of the folder
	for _, c := range []struct{ args, why string }{
		{js(map[string]any{"name": "other", "toml": strings.ReplaceAll(goodTOML, "skyarchive", "other"), "docs": "Use the header X-Api-Key: sk-live-9a8b7c6d5e4f3a2b1c0d"}), "key or token"},
		{js(map[string]any{"name": "other", "toml": "base_url = 'https://x.example'\ntoken = 'abc'"}), "unknown field"},
		{js(map[string]any{"name": "../../outside", "toml": goodTOML}), "bad name"},
	} {
		ok, out, _ := call(t, env, "integration_add", c.args, true)
		if ok || !strings.Contains(out, c.why) {
			t.Errorf("%s: %v %s", c.args, ok, out)
		}
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"skyarchive.md", "skyarchive.toml"}) {
		t.Errorf("the folder holds %v", names)
	}
	if _, err := os.Stat(filepath.Join(home, "outside.toml")); err == nil {
		t.Error("written outside the integrations folder")
	}
}

// ── the probe ─────────────────────────────────────────────────────────────────────────────────────────────

func TestProbe(t *testing.T) {
	isolate(t)
	s := newSites(t)
	env := &agent.NativeEnv{}
	cases := []struct {
		url  string
		want []string
	}{
		{s.open.URL + "/news/", []string{"Kind: web page “Sky Watch News”", "Feeds it advertises:\n- " + s.open.URL + "/news/feed.xml",
			"[terms] " + s.open.URL + "/terms", "Suggested way in: subscribe to the advertised feed"}},
		{s.open.URL + "/news/feed.xml", []string{"Kind: RSS feed “Sky Watch News”, 3 item(s)", "- Lights over the harbour", "source_subscribe"}},
		{s.open.URL + "/releases/", []string{"Document links: 3 (pdf 2, zip 1)", "[api] " + s.open.URL + "/developers/api", "source_watch"}},
		{s.open.URL + "/data/sightings.csv", []string{"Kind: downloadable file “sightings.csv”", "date,place,shape", "fetch_files"}},
		{s.open.URL + "/api/v1/cases", []string{"Kind: an API's answer (application/json)", "integration_add"}},
		{s.open.URL + "/private/x.html", []string{"robots.txt: disallowed", "BLOCKED"}},
		{s.closed.URL + "/records/", []string{"BLOCKED", "do not try another route"}},
	}
	for _, c := range cases {
		ok, out, _ := call(t, env, "source_probe", js(map[string]any{"url": c.url}), false)
		if !ok {
			t.Errorf("%s: %s", c.url, out)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: no %q in\n%s", c.url, w, out)
			}
		}
	}
	_, out, _ := call(t, env, "source_probe", js(map[string]any{"url": s.open.URL + "/releases/", "types": []string{"pdf"}}), false)
	if !strings.Contains(out, "a page watch would pick 2 link(s)") || strings.Contains(out, "bundle.zip\n") {
		t.Errorf("dry run:\n%s", out)
	}
	s.honestUA(t)
	s.onlyRobots(t)
}

// ── end to end: the agent loop with a scripted model ─────────────────────────────────────────────────────

type run struct {
	results []agent.ToolResult
	calls   []agent.ToolCall
	asked   []string
	final   string
	offered []string
}

func runAgent(t *testing.T, env *agent.NativeEnv, ask string, steps ...step) run {
	t.Helper()
	a := uapAgent(t)
	ctx := context.Background()
	var id int64
	if err := env.DB.QueryRow(ctx, "INSERT INTO agents(name, system_prompt, temperature, tools) VALUES($1,$2,$3,$4) ON CONFLICT (name) DO UPDATE SET tools=EXCLUDED.tools RETURNING id",
		a.Name, a.SystemPrompt, a.Temperature, a.Tools).Scan(&id); err != nil {
		t.Fatal(err)
	}
	f, _ := profile.ParseFeatures([]string{"sightings", "uap-stats", "sky"})
	reg := agent.GoCatalog(ctx, env, agent.Overrides{}, func(n string) bool { return f.Has(profile.ToolModule(n)) },
		func(p string) bool { return f.Has(profile.PresetModule(p)) })
	env.Registry = reg
	if !slices.Equal(reg.Presets["sources"], Names) {
		t.Errorf("the UAP catalog's preset sources = %v", reg.Presets["sources"])
	}
	for _, n := range a.Tools {
		if _, ok := reg.Get(n); !ok {
			t.Errorf("the Source builder's %s is not in the UAP area's catalog", n)
		}
	}
	llmFake := newScript(t, steps...)
	var r run
	deps := agent.Deps{LLM: &llm.Client{}, Registry: reg, DB: env.DB, Models: env.Models, Fallback: &agent.Fallback{},
		Approve: func(_ context.Context, _ agent.Agent, tool string, _ map[string]any) bool {
			r.asked = append(r.asked, tool)
			return true // the researcher said yes
		}}
	ag := agent.Agent{ID: id, Name: a.Name, SystemPrompt: a.SystemPrompt, Temperature: a.Temperature, Tools: a.Tools}
	msgs := []llm.Message{{Role: "system", Content: a.SystemPrompt}, {Role: "user", Content: ask}}
	for ev, err := range agent.Run(ctx, deps, ag, msgs, agent.Options{Model: llmFake.ref(), MaxSteps: 10}) {
		if err != nil {
			t.Fatal(err)
		}
		switch e := ev.(type) {
		case agent.ToolCall:
			r.calls = append(r.calls, e)
		case agent.ToolResult:
			r.results = append(r.results, e)
		case agent.Final:
			r.final = e.Text
		}
	}
	if len(llmFake.tools) > 0 {
		r.offered = llmFake.tools[0]
	}
	return r
}

func (r run) result(t *testing.T, name string) agent.ToolResult {
	t.Helper()
	for _, x := range r.results {
		if x.Name == name {
			return x
		}
	}
	t.Fatalf("no %s result; results %+v", name, r.results)
	return agent.ToolResult{}
}

func noteText(t *testing.T, env *agent.NativeEnv) string {
	t.Helper()
	var text string
	env.DB.QueryRow(context.Background(), `SELECT coalesce(string_agg(p.text, E'\n' ORDER BY p.idx), '') FROM doc_pages p
		JOIN documents d ON d.id = p.document_id WHERE d.source = 'note://Sources added'`).Scan(&text)
	return text
}

func TestSourceBuilderEndToEnd(t *testing.T) {
	isolate(t)
	pool := newPool(t)
	env := newEnv(t, pool)
	s := newSites(t)
	ctx := context.Background()

	t.Run("site with an RSS link", func(t *testing.T) {
		page, feed := s.open.URL+"/news/", s.open.URL+"/news/feed.xml"
		r := runAgent(t, env, "Help me add a source the app doesn't support yet: "+page,
			step{calls: [][2]string{{"source_probe", js(map[string]any{"url": page})}}},
			step{calls: [][2]string{{"source_subscribe", js(map[string]any{"url": feed, "folder": "UAP"})}}},
			step{calls: [][2]string{{"source_record", js(map[string]any{"url": feed, "method": "feed", "name": "Sky Watch News",
				"result": "3 items stored"})}}},
			step{text: "Subscribed to Sky Watch News; 3 items stored."})
		for _, n := range []string{"source_probe", "source_subscribe", "source_watch", "integration_add", "source_record", "http_get", "fetch_files"} {
			if !slices.Contains(r.offered, n) {
				t.Errorf("%s not offered to the model (offered %v)", n, r.offered)
			}
		}
		for _, n := range []string{"subdomains", "dns_lookup", "run_shell", "news_subscribe"} {
			if slices.Contains(r.offered, n) {
				t.Errorf("%s offered to the Source builder", n)
			}
		}
		if p := r.result(t, "source_probe"); !strings.Contains(p.Output, feed) || !strings.Contains(p.Output, "subscribe to the advertised feed") {
			t.Errorf("probe: %s", p.Output)
		}
		if sub := r.result(t, "source_subscribe"); !sub.OK || !strings.Contains(sub.Output, "3 item(s) stored") || !strings.Contains(sub.Output, "Lights over the harbour") {
			t.Errorf("subscribe: %+v", sub)
		}
		if !slices.Equal(r.asked, []string{"source_subscribe"}) {
			t.Errorf("asked for approval of %v", r.asked)
		}
		var n int
		pool.QueryRow(ctx, "SELECT count(*) FROM rss_feeds WHERE url=$1", feed).Scan(&n)
		if n != 1 {
			t.Errorf("%d feeds", n)
		}
		if note := noteText(t, env); !strings.Contains(note, "· feed · "+feed) || !strings.Contains(note, "First result: 3 items stored") {
			t.Errorf("note: %s", note)
		}
	})

	t.Run("page with PDF links", func(t *testing.T) {
		page := s.open.URL + "/releases/"
		r := runAgent(t, env, "Watch this release page for new case files: "+page,
			step{calls: [][2]string{{"source_probe", js(map[string]any{"url": page, "types": []string{"pdf"}})}}},
			step{calls: [][2]string{{"source_watch", js(map[string]any{"url": page, "name": "case-releases", "types": []string{"pdf"},
				"collection": "Case file releases"})}}},
			step{calls: [][2]string{{"source_record", js(map[string]any{"url": page, "method": "page_watch", "name": "case-releases",
				"result": "2 PDFs on the page now, kept as the baseline"})}}},
			step{text: "Watching the release page."})
		if p := r.result(t, "source_probe"); !strings.Contains(p.Output, "a page watch would pick 2 link(s)") {
			t.Errorf("dry run: %s", p.Output)
		}
		w := r.result(t, "source_watch")
		if !w.OK || !strings.Contains(w.Output, "records the 2 matching file(s)") {
			t.Errorf("watch: %+v", w)
		}
		if !slices.Equal(r.asked, []string{"source_watch"}) {
			t.Errorf("asked for approval of %v", r.asked)
		}
		var coll, match string
		var every float64
		if err := pool.QueryRow(ctx, "SELECT collection, match, every_hours FROM feeds WHERE name='case-releases'").Scan(&coll, &match, &every); err != nil ||
			coll != "Case file releases" || !strings.Contains(match, "pdf") || strings.Contains(match, "zip") || every != 24 {
			t.Errorf("feeds row: %v %q %q %v", err, coll, match, every)
		}
		if !feedpack.BaselinePending(ctx, pool)["case-releases"] {
			t.Error("the first check is not a baseline")
		}
		if note := noteText(t, env); !strings.Contains(note, "· page watch · "+page) || !strings.Contains(note, "Name: case-releases") {
			t.Errorf("note: %s", note)
		}
	})

	t.Run("a CSV dataset", func(t *testing.T) {
		csv := s.open.URL + "/data/sightings.csv"
		r := runAgent(t, env, "Can we bring in this dataset? "+csv,
			step{calls: [][2]string{{"source_probe", js(map[string]any{"url": csv})}}},
			step{calls: [][2]string{{"fetch_files", js(map[string]any{"url": csv, "collection": "Sightings dataset", "dry_run": true})}}},
			step{calls: [][2]string{{"source_record", js(map[string]any{"url": csv, "method": "dataset", "name": "Sightings dataset",
				"result": "1 CSV file, 2 rows (dry run)"})}}},
			step{text: "The CSV can be imported."})
		if p := r.result(t, "source_probe"); !strings.Contains(p.Output, "date,place,shape") || !strings.Contains(p.Output, "import it (fetch_files") {
			t.Errorf("probe: %s", p.Output)
		}
		if f := r.result(t, "fetch_files"); !f.OK || !strings.Contains(f.Output, "sightings.csv") {
			t.Errorf("fetch_files dry run: %+v", f)
		}
		if !slices.Equal(r.asked, []string{"fetch_files"}) {
			t.Errorf("asked for approval of %v", r.asked)
		}
		if note := noteText(t, env); !strings.Contains(note, "· dataset · "+csv) {
			t.Errorf("note: %s", note)
		}
	})

	t.Run("a robots-disallowed site is refused", func(t *testing.T) {
		page := s.closed.URL + "/records/"
		r := runAgent(t, env, "Watch "+page+" for new files",
			step{calls: [][2]string{{"source_probe", js(map[string]any{"url": page})}}},
			// a model that ignores the probe: the tools refuse anyway
			step{calls: [][2]string{{"source_watch", js(map[string]any{"url": page, "name": "closed-records"})}}},
			step{calls: [][2]string{{"source_subscribe", js(map[string]any{"url": page})}}},
			step{text: "That site asks programs not to read it, so I haven't set anything up."})
		if p := r.result(t, "source_probe"); !strings.Contains(p.Output, "BLOCKED") || !strings.Contains(p.Output, "robots.txt: disallowed") {
			t.Errorf("probe: %s", p.Output)
		}
		for _, n := range []string{"source_watch", "source_subscribe"} {
			if x := r.result(t, n); x.OK || !strings.Contains(x.Output, "not set up") || !strings.Contains(x.Output, "robots.txt disallows") {
				t.Errorf("%s: %+v", n, x)
			}
		}
		var n int
		pool.QueryRow(ctx, "SELECT count(*) FROM feeds WHERE name='closed-records' OR url LIKE $1", s.closed.URL+"%").Scan(&n)
		var m int
		pool.QueryRow(ctx, "SELECT count(*) FROM rss_feeds WHERE url LIKE $1", s.closed.URL+"%").Scan(&m)
		if n+m != 0 {
			t.Errorf("set up anyway: %d watches, %d feeds", n, m)
		}
		if strings.Contains(noteText(t, env), s.closed.URL) {
			t.Error("recorded a refused source")
		}
		s.onlyRobots(t)
	})
	s.honestUA(t)
}
