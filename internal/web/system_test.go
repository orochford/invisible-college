package web

import (
	"context"
	"dixie/internal/agent"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/mcp"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func TestSystemPages(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', 'tok')")
	pool.Exec(ctx, "INSERT INTO agents(name, system_prompt, tools) VALUES('curator', 'Be careful.', '{search_knowledge}')")
	pool.Exec(ctx, "INSERT INTO collections(name, slug) VALUES('UFO books', 'ufo-books')")
	py := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tools" {
			w.Write([]byte(`{"tools":[{"name":"search_knowledge","group":"library","description":"search","source":"built-in","approval_default":false,"enabled":true,"approval":null},
			{"name":"run_shell","group":"other","description":"shell","source":"built-in","approval_default":true,"enabled":true,"approval":null}],
			"presets":{"read_only":["search_knowledge"]}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer py.Close()
	s := New(pool, "Test", "test", py.URL)
	s.Profile = ProfileInfo{Conversation: "college", DefaultAgent: "curator", EmbeddingModel: "fastembed/BAAI/bge-m3", EmbeddingDim: 1024}
	ts := httptest.NewServer(s)
	defer ts.Close()
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string) (int, string) {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	post := func(path string, form url.Values, origin string) (int, string) {
		form.Set("t", "tok")
		req, _ := http.NewRequest("POST", ts.URL+path+"?t=tok", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Location")
	}
	for _, p := range []string{"/system/agents", "/system/agents/1", "/system/agents/new", "/system/models", "/system/tools",
		"/system/rag", "/system/jobs", "/system/usage?days=7"} {
		if code, _ := get(p); code != 403 {
			t.Errorf("%s without token: %d", p, code)
		}
		if code, body := get(p + map[bool]string{true: "&", false: "?"}[strings.Contains(p, "?")] + "t=tok"); code != 200 || !strings.Contains(body, "dx-side") {
			t.Errorf("%s: %d", p, code)
		}
	}
	if code, _ := post("/system/rag", url.Values{"rag_top_k": {"8"}}, "http://evil.test"); code != 403 {
		t.Fatalf("cross-site post accepted: %d", code)
	}
	// what a browser sends (regression: the app's RAG page answered "forbidden"): pages are served with
	// Referrer-Policy same-origin, so a form post carries the page's Origin; a browser that still sends
	// "Origin: null" (no-referrer somewhere) says Sec-Fetch-Site: same-origin; a cross-site post says cross-site.
	if rp := func() string { resp, _ := http.Get(ts.URL + "/system/rag?t=tok"); resp.Body.Close(); return resp.Header.Get("Referrer-Policy") }(); rp != "same-origin" {
		t.Errorf("Referrer-Policy %q: under no-referrer browsers post with Origin: null", rp)
	}
	browserPost := func(origin, site, tok string) int {
		form := url.Values{"rag_top_k": {"5"}, "t": {tok}}
		req, _ := http.NewRequest("POST", ts.URL+"/system/rag?t=tok&_profile=invisible-college", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, c := range []struct {
		origin, site, tok string
		want              int
	}{
		{ts.URL, "same-origin", "tok", 303},
		{"null", "same-origin", "tok", 303},
		{"null", "", "tok", 403},
		{"null", "cross-site", "tok", 403},
		{"http://evil.test", "cross-site", "tok", 403},
		{"null", "same-origin", "wrong", 303}, // the ?t= query token still authorises
	} {
		if got := browserPost(c.origin, c.site, c.tok); got != c.want {
			t.Errorf("post with Origin %q, Sec-Fetch-Site %q, form t %q: %d, want %d", c.origin, c.site, c.tok, got, c.want)
		}
	}
	code, loc := post("/system/rag", url.Values{"rag_top_k": {"8"}, "rag_candidates": {"30"}, "max_tool_steps": {"12"},
		"rag_hybrid": {"1"}, "rerank_model": {"off"}, "scope": {"1"}}, ts.URL)
	if code != 303 || !strings.Contains(loc, "flash=saved") {
		t.Fatalf("rag save: %d %s", code, loc)
	}
	var v string
	for k, want := range map[string]string{"rag_top_k": "8", "rag_candidates": "30", "rag_hybrid": "on", "rerank_model": "off",
		"library_scope": "[1]", "max_tool_steps": "12"} {
		pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", k).Scan(&v)
		if v != want {
			t.Errorf("%s = %q, want %q", k, v, want)
		}
	}
	post("/system/tools", url.Values{"name": {"run_shell"}, "enabled": {"0"}}, ts.URL)
	var en bool
	pool.QueryRow(ctx, "SELECT enabled FROM tool_settings WHERE name='run_shell'").Scan(&en)
	if en {
		t.Error("tool not switched off")
	}
	post("/system/tools", url.Values{"name": {"run_shell"}, "enabled": {"1"}}, ts.URL)
	var n int
	pool.QueryRow(ctx, "SELECT count(*) FROM tool_settings").Scan(&n)
	if n != 0 {
		t.Error("back to defaults should remove the override row")
	}
	code, loc = post("/system/agents/new", url.Values{"name": {"skeptic"}, "temperature": {"0.2"}, "prompt": {"Doubt."},
		"tool": {"search_knowledge", "run_shell"}, "use_rag": {"1"}}, ts.URL)
	var tools []string
	pool.QueryRow(ctx, "SELECT tools FROM agents WHERE name='skeptic'").Scan(&tools)
	if code != 303 || strings.Join(tools, ",") != "search_knowledge,run_shell" {
		t.Fatalf("new agent: %d %s %v", code, loc, tools)
	}
	post("/system/agents/1/use", url.Values{}, ts.URL)
	pool.QueryRow(ctx, "SELECT value FROM settings WHERE key='current_agent:college'").Scan(&v)
	if v != "curator" {
		t.Errorf("chat agent key: %q", v)
	}
	post("/system/models", url.Values{"do": {"save"}, "alias": {"small"}, "model": {"anthropic/claude-haiku-5-5"},
		"tool_mode": {"native"}, "price_in": {"0.1"}, "price_out": {"0.5"}}, ts.URL)
	var price float64
	pool.QueryRow(ctx, "SELECT price_out FROM model_aliases WHERE alias='small'").Scan(&price)
	if price != 0.5 {
		t.Errorf("alias price %v", price)
	}
	post("/system/jobs", url.Values{"do": {"run"}, "kind": {"backup.graph"}}, ts.URL)
	var args string
	pool.QueryRow(ctx, "SELECT args::text FROM jobs WHERE kind='backup.graph'").Scan(&args)
	if !strings.Contains(args, "force") {
		t.Errorf("run now: %q", args)
	}
	post("/system/jobs", url.Values{"do": {"cancel"}, "id": {"1"}}, ts.URL)
	pool.QueryRow(ctx, "SELECT status FROM jobs WHERE id=1").Scan(&v)
	if v != "cancelled" {
		t.Errorf("cancel queued job: %q", v)
	}
}

func TestAgentPages(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', 'tok')")
	// The MCP servers come from mcp.json (internal/mcp), no longer from the worker.
	oldDir := mcp.ConfigDir
	mcp.ConfigDir = t.TempDir()
	defer func() { mcp.ConfigDir = oldDir }()
	os.WriteFile(filepath.Join(mcp.ConfigDir, "mcp.json"), []byte(`{"mcpServers": {"intel": {"url": "https://intel.invalid/mcp", "approval": "ask"},
		"files": {"command": "x", "enabled": false}}}`), 0o600)
	pool.Exec(ctx, `INSERT INTO agents(name, system_prompt, temperature, tools) VALUES
		('curator', 'Keep the record straight. Cite everything.', 0.4, '{search_knowledge,mcp:intel}'),
		('helper', 'Help out.', 0.7, '{search_knowledge}')`)
	py := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Dixie-Web-Token") != "tok" || r.URL.RawQuery != "" {
			http.Error(w, "no", 403)
			return
		}
		switch r.URL.Path {
		case "/tools":
			w.Write([]byte(`{"tools":[{"name":"search_knowledge","group":"library","description":"search","source":"built-in","approval_default":false,"enabled":true,"approval":null},
			{"name":"run_shell","group":"other","description":"shell","source":"built-in","approval_default":true,"enabled":true,"approval":null}],
			"presets":{"read_only":["search_knowledge"]}}`))
		case "/agent-defaults":
			w.Write([]byte(`{"agents":[{"name":"curator","prompt":"Keep the record straight. Cite everything.","tools":["search_knowledge"],
			"model":null,"temperature":0.4,"use_rag":true,"source":"profile"},
			{"name":"researcher","prompt":"Research <carefully>.","tools":["search_knowledge"],"model":"small","temperature":0.3,"use_rag":true,"source":"stock"}]}`))
		case "/mcp-servers":
			w.Write([]byte(`{"servers":[{"name":"intel","transport":"http","approval":"ask","enabled":true},
			{"name":"files","transport":"stdio","approval":"auto","enabled":false}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer py.Close()
	s := New(pool, "Test", "test", py.URL)
	// the built-in defaults are Go's (agent.AgentDefaults): this profile's curator, then the stock agents
	s.Profile = ProfileInfo{Conversation: "college", DefaultAgent: "curator", Agents: []map[string]any{{"name": "curator",
		"system_prompt": "Keep the record straight. Cite everything.", "tools": []any{"search_knowledge"}, "temperature": 0.4}}}
	// the catalog is Go's in production; here, the fake one above (this package registers no Go tools)
	reg, err := agent.LoadRegistry(ctx, &agent.Bridge{Base: py.URL, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	s.SetChat(ChatOptions{Registry: reg})
	ts := httptest.NewServer(s)
	defer ts.Close()
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string) string {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
		return string(b)
	}
	post := func(path string, form url.Values) (int, string) {
		form.Set("t", "tok")
		req, _ := http.NewRequest("POST", ts.URL+path+"?t=tok", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", ts.URL)
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		loc, _ := url.QueryUnescape(resp.Header.Get("Location"))
		return resp.StatusCode, loc
	}
	has := func(where, body string, bits ...string) {
		t.Helper()
		for _, b := range bits {
			if !strings.Contains(body, b) {
				t.Errorf("%s: missing %q", where, b)
			}
		}
	}
	countVersions := func() int {
		var n int
		pool.QueryRow(ctx, "SELECT count(*) FROM agent_versions WHERE agent_id=1").Scan(&n)
		return n
	}

	// list: built-in vs custom, counts, chat agent, missing built-ins
	list := get("/system/agents?t=tok")
	has("list", list, "+ Create agent", "Agent list", "2 total · 1 built-in · 1 custom", ">Curator</a>", ">curator</span>",
		`<span class="pill h3" title="seeded by this profile">Built-in</span>`, "Keep the record straight.", "answers in Chat",
		"Tools 1", "MCP 1", "Library on", "/system/agents/2/duplicate", "/system/agents/new?t=tok&amp;from=researcher")
	if i := strings.Index(list, ">Helper</a>"); i < 0 || !strings.Contains(list[i:i+300], "Custom") {
		t.Errorf("helper should be custom")
	}
	if strings.Contains(list, "Cite everything") {
		t.Error("the description should be the first sentence only")
	}

	// detail: tabs, built-in default beside the editor, MCP checkboxes from mcp.json
	page := get("/system/agents/1?t=tok")
	has("detail", page, `data-tab="prompt" aria-selected="true"`, "Model &amp; behaviour", "Built-in default (read-only, for reference)",
		"Restore default", `id="defprompt">Keep the record straight. Cite everything.</pre>`, `value="mcp:intel" checked`,
		`value="mcp:files"`, "asks before every call", "disabled", `data-panel="versions" hidden`, "No earlier versions yet.")
	if strings.Contains(page, `value="mcp:files" checked`) {
		t.Error("files is not granted")
	}
	if p := get("/system/agents/2?t=tok&tab=mcp"); !strings.Contains(p, `data-panel="mcp">`) || !strings.Contains(p, "Custom agent") {
		t.Error("tab param / custom agent default box")
	}
	has("new from built-in", get("/system/agents/new?t=tok&from=researcher"), `value="researcher"`, "You are a meticulous research analyst.")

	// a save that changes nothing keeps no version
	same := url.Values{"name": {"curator"}, "temperature": {"0.4"}, "prompt": {"Keep the record straight. Cite everything."},
		"tool": {"mcp:intel", "search_knowledge"}, "use_rag": {"1"}, "tab": {"tools"}}
	if code, loc := post("/system/agents/1", same); code != 303 || !strings.Contains(loc, "No changes") || !strings.Contains(loc, "tab=tools") || countVersions() != 0 {
		t.Fatalf("unchanged save: %d %s %d", code, loc, countVersions())
	}

	// save: snapshot the previous state, grant an MCP server, rename keeps the chat agent
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('current_agent:college', 'curator')")
	code, loc := post("/system/agents/1", url.Values{"name": {"keeper"}, "temperature": {"0.2"},
		"prompt": {"Keep the record straight.\nNew rule: dates first."}, "tool": {"search_knowledge", "run_shell", "mcp:intel", "mcp:files"},
		"note": {"dates first"}, "tab": {"prompt"}})
	if code != 303 || !strings.Contains(loc, "Changes saved") || !strings.Contains(loc, "#1") {
		t.Fatalf("save: %d %s", code, loc)
	}
	var vname, vprompt, vnote string
	var vtools []string
	var vtemp float64
	pool.QueryRow(ctx, "SELECT name, system_prompt, tools, note, temperature FROM agent_versions WHERE agent_id=1").Scan(&vname, &vprompt, &vtools, &vnote, &vtemp)
	if vname != "curator" || vprompt != "Keep the record straight. Cite everything." || strings.Join(vtools, ",") != "search_knowledge,mcp:intel" ||
		vnote != "dates first" || fmtTemp(vtemp) != "0.4" {
		t.Errorf("snapshot: %q %q %v %q %v", vname, vprompt, vtools, vnote, vtemp)
	}
	var tools []string
	var v string
	var rag bool
	pool.QueryRow(ctx, "SELECT tools, use_rag FROM agents WHERE id=1").Scan(&tools, &rag)
	if strings.Join(tools, ",") != "search_knowledge,run_shell,mcp:intel,mcp:files" || rag {
		t.Errorf("saved: %v rag=%v", tools, rag)
	}
	pool.QueryRow(ctx, "SELECT value FROM settings WHERE key='current_agent:college'").Scan(&v)
	if v != "keeper" {
		t.Errorf("renamed chat agent: %q", v)
	}
	var vid int64
	pool.QueryRow(ctx, "SELECT id FROM agent_versions WHERE agent_id=1").Scan(&vid)
	vs := strconv.FormatInt(vid, 10)

	// versions: list, view, compare, load into editor
	has("versions", get("/system/agents/1?t=tok&tab=versions"), "dates first", "View version", "Compare with current", "Load into editor",
		`data-panel="versions">`)
	has("view", get("/system/agents/1?t=tok&tab=versions&v="+vs), "Version #"+vs+" · saved over", "Keep the record straight. Cite everything.</pre>")
	cmp := get("/system/agents/1?t=tok&tab=versions&cmp=1&v=" + vs)
	has("compare", cmp, "compared with the current agent", `<td class="mono">curator</td><td class="mono">keeper</td>`,
		`<td>Temperature</td><td class="mono">0.4</td><td class="mono">0.2</td>`, `<td>Library</td><td class="mono">on</td><td class="mono">off</td>`,
		`<td>Tools</td><td class="mono">—</td><td class="mono">mcp:files, run_shell</td>`,
		`<span class="del">- Keep the record straight. Cite everything.</span>`, `<span class="add">+ Keep the record straight.</span>`,
		`<span class="add">+ New rule: dates first.</span>`)
	load := get("/system/agents/1?t=tok&load=" + vs)
	has("load", load, "is loaded into the editor", `name="name" value="curator"`, `id="prompt">Keep the record straight. Cite everything.</textarea>`,
		`value="restored version #`+vs+`"`, `value="mcp:files"`)
	if strings.Contains(load, `value="mcp:files" checked`) || strings.Contains(load, `value="run_shell" checked`) {
		t.Error("load should tick the version's grants only")
	}

	// restore: saving the loaded version back keeps the current one as a new version
	post("/system/agents/1", url.Values{"name": {"curator"}, "temperature": {"0.4"}, "prompt": {"Keep the record straight. Cite everything."},
		"tool": {"search_knowledge", "mcp:intel"}, "use_rag": {"1"}, "note": {"restored version #" + vs}})
	var name string
	pool.QueryRow(ctx, "SELECT name, tools FROM agents WHERE id=1").Scan(&name, &tools)
	if name != "curator" || strings.Join(tools, ",") != "search_knowledge,mcp:intel" || countVersions() != 2 {
		t.Errorf("restore: %s %v %d", name, tools, countVersions())
	}
	if p := get("/system/agents/1?t=tok"); !strings.Contains(p, "matches the editor") {
		t.Error("restored prompt should match the built-in default")
	}

	// bad input, name clash, duplicate, delete cascades the history
	if _, loc := post("/system/agents/1", url.Values{"name": {"bad name"}, "temperature": {"0.4"}}); !strings.Contains(loc, "flash=!") {
		t.Errorf("bad name accepted: %s", loc)
	}
	if _, loc := post("/system/agents/1", url.Values{"name": {"helper"}, "temperature": {"0.4"}}); !strings.Contains(loc, "already called helper") {
		t.Errorf("name clash: %s", loc)
	}
	code, loc = post("/system/agents/1/duplicate", url.Values{})
	pool.QueryRow(ctx, "SELECT name, tools FROM agents ORDER BY id DESC LIMIT 1").Scan(&name, &tools)
	if code != 303 || name != "curator-copy" || strings.Join(tools, ",") != "search_knowledge,mcp:intel" || !strings.Contains(loc, "Duplicated curator") {
		t.Errorf("duplicate: %d %s %s %v", code, loc, name, tools)
	}
	post("/system/agents/1/duplicate", url.Values{})
	pool.QueryRow(ctx, "SELECT name FROM agents ORDER BY id DESC LIMIT 1").Scan(&name)
	if name != "curator-copy-2" {
		t.Errorf("second duplicate: %s", name)
	}
	post("/system/agents/1/delete", url.Values{})
	if countVersions() != 0 {
		t.Error("versions should go with the agent")
	}
}
