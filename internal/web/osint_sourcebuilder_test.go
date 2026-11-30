package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/db"
	"dixie/internal/profile"
	"dixie/internal/testdb"
	"dixie/migrations"
)

// The OSINT module off (the UAP area as shipped) and on: the agent editor, the agent list, the chat's agents and
// the Tools page; and the "Ask the Source builder" forms on News → Sources and Add documents.
func TestOSINTModuleAndSourceBuilderPages(t *testing.T) {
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
	pool.Exec(ctx, `INSERT INTO agents(name, system_prompt, temperature, tools) VALUES
		('curator', 'Keep the record straight.', 0.4, '{search_knowledge,web_search,subdomains,dns_lookup}'),
		('osint', 'Passive recon.', 0.4, '{web_search,subdomains}')`)
	worker := httptest.NewServer(http.NotFoundHandler())
	defer worker.Close()

	serve := func(modules ...string) (*httptest.Server, func(string) string) {
		f, err := profile.ParseFeatures(modules)
		if err != nil {
			t.Fatal(err)
		}
		s := New(pool, "Test", "test", worker.URL)
		s.Profile = ProfileInfo{Conversation: "college", DefaultAgent: "curator", Features: f}
		// the catalog as GoCatalog builds it for the area: a few tools, then the area's modules (Registry.Keep)
		reg := agent.NewRegistry()
		for _, n := range []string{"search_knowledge", "web_search", "subdomains", "dns_lookup"} {
			group := map[string]string{"search_knowledge": "library", "web_search": "recon", "subdomains": "osint", "dns_lookup": "recon"}[n]
			reg.Register(agent.Spec{Name: n, Group: group, Description: n, Enabled: true}, agent.ExecFunc(
				func(context.Context, agent.Call) (agent.Output, error) { return agent.Output{OK: true}, nil }))
		}
		reg.Presets["recon"] = []string{"web_search", "dns_lookup"}
		reg.Presets["osint"] = []string{"subdomains"}
		reg.Keep(func(n string) bool { return f.Has(profile.ToolModule(n)) }, func(p string) bool { return f.Has(profile.PresetModule(p)) })
		s.SetChat(ChatOptions{Registry: reg})
		ts := httptest.NewServer(s)
		t.Cleanup(ts.Close)
		return ts, func(path string) string {
			t.Helper()
			resp, err := http.Get(ts.URL + path)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != 200 {
				t.Fatalf("%s: %d %s", path, resp.StatusCode, b)
			}
			return string(b)
		}
	}
	var curatorID string
	pool.QueryRow(ctx, "SELECT id::text FROM agents WHERE name='curator'").Scan(&curatorID)
	grantsIn := func(page string) []string { // what the editor's form posts back: ticked boxes and hidden grants
		var out []string
		for _, m := range regexp.MustCompile(`<input type="(checkbox|hidden)" name="tool" value="([^"]+)"( checked)?>`).FindAllStringSubmatch(page, -1) {
			if m[1] == "hidden" || m[3] != "" {
				out = append(out, m[2])
			}
		}
		slices.Sort(out)
		return out
	}

	// ── off ──
	ts, get := serve("sightings", "uap-stats", "sky")
	list := get("/system/agents?t=tok")
	if !strings.Contains(list, ">Curator</a>") || strings.Contains(list, ">Osint</a>") {
		t.Error("the osint agent is listed with the module off")
	}
	if !strings.Contains(list, "Hidden with a module that is off here") || !strings.Contains(list, "osint <span class=\"note\">(needs the OSINT module)</span>") {
		t.Error("the list doesn't say the osint agent is hidden with its module")
	}
	edit := get("/system/agents/" + curatorID + "?t=tok&tab=tools")
	if !strings.Contains(edit, "Granted, but needs the OSINT module") || !strings.Contains(edit, "dns_lookup, subdomains") {
		t.Error("the editor doesn't show the OSINT grants as needing the module")
	}
	if strings.Contains(edit, `type="checkbox" name="tool" value="subdomains"`) || strings.Contains(edit, `type="checkbox" name="tool" value="dns_lookup"`) {
		t.Error("the editor offers OSINT tools with the module off")
	}
	if strings.Contains(edit, `data-preset='["subdomains"]'`) {
		t.Error("the osint preset is offered")
	}
	posted := grantsIn(edit)
	if !slices.Equal(posted, []string{"dns_lookup", "search_knowledge", "subdomains", "web_search"}) {
		t.Fatalf("the form would save %v", posted)
	}
	// saving the agent keeps the grants (a prompt edit, as a researcher would)
	form := url.Values{"t": {"tok"}, "name": {"curator"}, "prompt": {"Keep the record straight. Always."}, "temperature": {"0.4"},
		"use_rag": {"1"}, "tab": {"prompt"}, "tool": posted}
	req, _ := http.NewRequest("POST", ts.URL+"/system/agents/"+curatorID+"?t=tok", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", ts.URL)
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var saved []string
	var prompt string
	pool.QueryRow(ctx, "SELECT tools, system_prompt FROM agents WHERE name='curator'").Scan(&saved, &prompt)
	slices.Sort(saved)
	if prompt != "Keep the record straight. Always." || !slices.Equal(saved, []string{"dns_lookup", "search_knowledge", "subdomains", "web_search"}) {
		t.Errorf("saved %q %v", prompt, saved)
	}
	tools := get("/system/tools?t=tok")
	if !strings.Contains(tools, "OSINT module: 10 tool(s)") || strings.Contains(tools, "<b>subdomains</b>") {
		t.Error("the Tools page")
	}
	chat := get("/chat?t=tok")
	if !strings.Contains(chat, "curator") || regexp.MustCompile(`"name":\s*"osint"`).MatchString(chat) {
		t.Error("the chat offers the osint agent with the module off")
	}

	// ── on ──
	_, get = serve("sightings", "uap-stats", "sky", "osint")
	if list := get("/system/agents?t=tok"); !strings.Contains(list, ">Osint</a>") || strings.Contains(list, "Hidden with a module") {
		t.Error("the osint agent is not back with the module on")
	}
	edit = get("/system/agents/" + curatorID + "?t=tok&tab=tools")
	if strings.Contains(edit, "needs the OSINT module") || !strings.Contains(edit, `value="subdomains" checked`) || !strings.Contains(edit, `value="dns_lookup" checked`) {
		t.Error("the editor doesn't tick the OSINT grants with the module on")
	}
	if !regexp.MustCompile(`"name":\s*"osint"`).MatchString(get("/chat?t=tok")) {
		t.Error("the chat doesn't offer the osint agent with the module on")
	}
	if strings.Contains(get("/system/tools?t=tok"), "OSINT module:") {
		t.Error("the Tools page still lists the OSINT tools as off")
	}

	// ── the Source builder's entry points ──
	for _, p := range []string{"/news?t=tok", "/add?t=tok"} {
		if strings.Contains(get(p), "data-source-builder") {
			t.Errorf("%s offers the Source builder where the area has none", p)
		}
	}
	pool.Exec(ctx, "INSERT INTO agents(name, system_prompt, tools) VALUES('source-builder', 'Add sources.', '{source_probe}')")
	for _, p := range []string{"/news?t=tok", "/add?t=tok"} {
		page := get(p)
		for _, want := range []string{`<form class="srcbuilder" method="get" action="/chat" data-source-builder>`,
			`name="agent" value="source-builder"`, `name="c" value="new"`, `name="t" value="tok"`, `name="url" type="url"`,
			`name="ask" value="Help me add a source the app doesn&#x27;t support yet:"`, "Ask the Source builder"} {
			if !strings.Contains(page, want) {
				t.Errorf("%s: no %q", p, want)
			}
		}
	}
	if strings.Contains(get("/news?t=tok"), "__SOURCEBUILDER__") {
		t.Error("placeholder left in the page")
	}
	// the chat reads ?agent=&ask=&url= and prefills a new chat with that agent
	chat = get("/chat?t=tok&c=new&agent=source-builder&ask=x&url=https://example.org/")
	for _, want := range []string{`QS.get("agent")`, "pendingAgent = askAgent.id", `What I want from it: `} {
		if !strings.Contains(chat, want) {
			t.Errorf("chat.html: no %q", want)
		}
	}
	var cfgAgents []string
	if m := regexp.MustCompile(`"agents":\s*(\[[^\]]*\])`).FindStringSubmatch(chat); m != nil {
		var as []map[string]any
		json.Unmarshal([]byte(m[1]), &as)
		for _, a := range as {
			cfgAgents = append(cfgAgents, a["name"].(string))
		}
	}
	if !slices.Contains(cfgAgents, "source-builder") {
		t.Errorf("chat agents %v", cfgAgents)
	}
}

func TestIntegrationKeyAllowed(t *testing.T) {
	for v, want := range map[string]bool{"SKYARCHIVE_API_KEY": true, "OPENAI_API_KEY": false, "ANTHROPIC_API_KEY": false,
		"DATABASE_URL": false, "DIXIE_WEB_TOKEN": false, "PGPASSWORD": false, "lower": false, "A": false} {
		if integrationKeyAllowed(v) != want {
			t.Errorf("%s: %v", v, !want)
		}
	}
}
