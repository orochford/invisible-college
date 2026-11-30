package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/db"
	"dixie/internal/paths"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func noKeys(t *testing.T) {
	for _, k := range []string{"HF_TOKEN", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "DIXIE_DEFAULT_MODEL"} {
		t.Setenv(k, "")
	}
}

// startFixture: a new, empty UAP area in the app layout, with no API key anywhere.
func startFixture(t *testing.T) (*Server, *pgxpool.Pool, *httptest.Server) {
	t.Helper()
	noKeys(t)
	paths.SetRoot(t.TempDir())
	t.Cleanup(func() { paths.SetRoot("") })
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
	if err := agent.SeedDefaults(ctx, pool, nil, nil, "invisible-college", ""); err != nil {
		t.Fatal(err)
	}
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', 'tok')")
	s := New(pool, "Invisible College", "test", "")
	s.Profile = ProfileInfo{Name: "invisible-college", Conversation: "college"}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, pool, ts
}

func startGet(t *testing.T, ts *httptest.Server, path string) string {
	t.Helper()
	resp, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: %d %s", path, resp.StatusCode, b)
	}
	return string(b)
}

func startPost(t *testing.T, ts *httptest.Server, form url.Values) string {
	t.Helper()
	form.Set("t", "tok")
	req, _ := http.NewRequest("POST", ts.URL+"/getstarted?t=tok", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", ts.URL)
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST %v: %d", form, resp.StatusCode)
	}
	return resp.Header.Get("Location")
}

// open is the ids of the checklist's items not done yet.
func startOpen(page string) []string {
	var out []string
	for _, part := range strings.Split(page, `<li data-item="`)[1:] {
		out = append(out, part[:strings.Index(part, `"`)])
	}
	return out
}

// The dashboard's "Get started": what a new area lacks, each item done by what fixes it or dismissed; the
// default feeds only on the click.
func TestGetStartedChecklist(t *testing.T) {
	s, pool, ts := startFixture(t)
	ctx := context.Background()
	page := startGet(t, ts, "/?t=tok")
	if got := strings.Join(startOpen(page), ","); got != "model,starter,feeds,import" {
		t.Fatalf("open items %q", got)
	}
	for _, want := range []string{"Get started", "0 of 4 done", "needs a Hugging Face key (HF_TOKEN)", `href="/system/models?t=tok"`,
		`href="/setup?t=tok&amp;step=starter"`, "11 news feeds and 2 page watches", `href="/add?t=tok"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the checklist lacks %q", want)
		}
	}
	// viewing the dashboard adds no feeds
	var n int
	pool.QueryRow(ctx, "SELECT count(*) FROM rss_feeds").Scan(&n)
	if n != 0 {
		t.Fatalf("%d feeds without a click", n)
	}
	// one click adds the default list
	loc := startPost(t, ts, url.Values{"do": {"feeds"}})
	if !strings.Contains(loc, "11+news+feeds+and+2+page+watches+added") {
		t.Errorf("redirect %q", loc)
	}
	pool.QueryRow(ctx, "SELECT count(*) FROM rss_feeds").Scan(&n)
	if n != 11 {
		t.Fatalf("%d feeds after the click", n)
	}
	page = startGet(t, ts, "/?t=tok")
	if got := strings.Join(startOpen(page), ","); got != "model,starter,import" || !strings.Contains(page, "1 of 4 done") {
		t.Fatalf("after subscribing: %q", got)
	}
	// a key for the default model's provider: the model item is done
	t.Setenv("HF_TOKEN", "hf_test")
	if got := strings.Join(startOpen(startGet(t, ts, "/?t=tok")), ","); got != "starter,import" {
		t.Fatalf("with a key: %q", got)
	}
	// a document: the starter and import items are done, and with nothing open the card goes away
	homeCache.Delete(s)
	pool.Exec(ctx, "INSERT INTO documents(title, source, kind, meta) VALUES('A', 'mem://a', 'text', '{}')")
	page = startGet(t, ts, "/?t=tok")
	if strings.Contains(page, "Get started") {
		t.Errorf("the card shows with everything done: %v", startOpen(page))
	}
	// dismissing: an item stays away (per area)
	t.Setenv("HF_TOKEN", "")
	startPost(t, ts, url.Values{"do": {"dismiss"}, "item": {"model"}})
	if page = startGet(t, ts, "/?t=tok"); strings.Contains(page, `data-item="model"`) {
		t.Error("a dismissed item still shows")
	}
	if v := s.getSetting(ctx, "getstarted_dismissed:college", ""); v != "model" {
		t.Errorf("dismissed setting %q", v)
	}
}

// Chat with no usable model: a clear message with a link to System > Models, never a provider error.
func TestChatNoUsableModel(t *testing.T) {
	f := newChFix(t, nil)
	noKeys(t)
	ctx := context.Background()
	f.pool.Exec(ctx, "UPDATE settings SET value='huggingface/zai-org/GLM-5.3' WHERE key='default_model'")
	off := agent.Fallback{}
	reg, _ := f.srv.chat().registry(ctx, f.srv)
	f.srv.SetChat(ChatOptions{Models: chFakeModels{}, Fallback: &off, Registry: reg}) // the real LLM client
	cid := f.newConv(map[string]any{"title": "No key"})
	evs := f.send(map[string]any{"conversation_id": cid, "text": "What happened at Rendlesham?"}, nil)
	if got := chKinds(evs); got != "meta text saved final" {
		t.Fatalf("events %q: %v", got, evs)
	}
	txt := evs[1]["v"].(string)
	for _, want := range []string{"No chat model is ready yet", "huggingface/zai-org/GLM-5.3", "Hugging Face key (HF_TOKEN)",
		"[System → Models](/system/models?t=tok)"} {
		if !strings.Contains(txt, want) {
			t.Errorf("message lacks %q: %s", want, txt)
		}
	}
	for _, bad := range []string{"401", "missing_api_key", "APIError"} {
		if strings.Contains(txt, bad) {
			t.Errorf("message has the provider error %q", bad)
		}
	}
	rows := f.rows(cid)
	if len(rows) != 2 || rows[1].Role != "assistant" || rows[1].Content != txt {
		t.Errorf("rows %+v", rows)
	}
	// with an agent whose model works (the fake server's alias), the turn runs as before
	f.pool.Exec(ctx, "UPDATE settings SET value='fake' WHERE key='default_model'")
	evs = f.send(map[string]any{"conversation_id": cid, "text": "hello"}, nil)
	if k := chKinds(evs); strings.Contains(k, "error") || !strings.HasPrefix(k, "meta ctx") {
		t.Errorf("with a working model: %q", k)
	}
}
