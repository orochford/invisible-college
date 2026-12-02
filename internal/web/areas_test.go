package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/profile"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func areaPool(t *testing.T, token string) *pgxpool.Pool {
	t.Helper()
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
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', $1)", token)
	return pool
}

// Two research areas in one site: the cookie and ?profile= switch, data never crosses, one token for both,
// modules gate the menu and the routes.
func TestSiteServesEveryArea(t *testing.T) {
	ctx := context.Background()
	pa, pb := areaPool(t, "tokA"), areaPool(t, "tokB")
	pa.Exec(ctx, "INSERT INTO jobs(kind, status) VALUES('alpha.only', 'done')")
	pb.Exec(ctx, "INSERT INTO jobs(kind, status) VALUES('beta.only', 'done')")
	fa, _ := profile.ParseFeatures([]string{"sightings", "uap-stats", "sky"})
	fb, _ := profile.ParseFeatures([]string{"texts"})
	sa, sb := New(pa, "Invisible College", "test", ""), New(pb, "Scriptorium", "test", "")
	sa.Profile = ProfileInfo{Name: "uap", Features: fa}
	sb.Profile = ProfileInfo{Name: "eso", Features: fb}
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.URL.RawQuery) })
	sa.Handle("/echo", echo)
	sb.Handle("/echo", echo)
	site := NewSite("uap", []*Area{
		{Name: "uap", Title: "Invisible College", Subtitle: "UAP research", Accent: "#ff9e64", Features: fa, Server: sa},
		{Name: "eso", Title: "Scriptorium", Subtitle: "esoteric & mystical studies", Features: fb, Server: sb},
		{Name: "crypto", Title: "Bestiary", Features: profile.Features{profile.Core: true}, Err: "database dixie_crypto: does not exist"},
	})
	ts := httptest.NewServer(site)
	defer ts.Close()
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, path, cookie string, hdr map[string]string, body string) (int, string, http.Header) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: profileCookie, Value: cookie})
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}
	html := map[string]string{"Accept": "text/html"}

	// one token for the install: the default area's; the other area's own settings.web_token opens nothing
	for _, c := range []string{"", "uap", "eso"} {
		if code, _, _ := do("GET", "/system/jobs?t=tokB", c, nil, ""); code != 403 {
			t.Errorf("cookie %q, the other area's token: %d", c, code)
		}
		if code, _, _ := do("GET", "/system/jobs", c, nil, ""); code != 403 {
			t.Errorf("cookie %q, no token: %d", c, code)
		}
	}
	// first visit: the default area
	if code, body, _ := do("GET", "/system/jobs?t=tokA", "", nil, ""); code != 200 || !strings.Contains(body, "alpha.only") || strings.Contains(body, "beta.only") {
		t.Fatalf("default area: %d alpha=%v beta=%v", code, strings.Contains(body, "alpha.only"), strings.Contains(body, "beta.only"))
	}
	// the switch link: a cookie, then the page without the parameter
	code, _, h := do("GET", "/system/jobs?t=tokA&profile=eso", "", nil, "")
	if code != 303 || h.Get("Location") != "/system/jobs?t=tokA" || !strings.Contains(h.Get("Set-Cookie"), "dixie_profile=eso") {
		t.Fatalf("switch: %d %v", code, h)
	}
	if code, _, _ := do("GET", "/?t=tokA&profile=nope", "", nil, ""); code != 404 {
		t.Errorf("unknown area: %d", code)
	}
	if code, _, h := do("GET", "/?profile=eso", "", nil, ""); code != 403 || h.Get("Set-Cookie") != "" {
		t.Errorf("switch without the token: %d", code)
	}
	// the cookie's area, its data only
	if _, body, _ := do("GET", "/system/jobs?t=tokA", "eso", nil, ""); !strings.Contains(body, "beta.only") || strings.Contains(body, "alpha.only") {
		t.Error("cookie eso shows the wrong area's jobs")
	}
	// a page's own requests name their area, which wins over the cookie (another tab switched since)
	if _, body, _ := do("GET", "/system/jobs?t=tokA", "eso", map[string]string{profileHeader: "uap"}, ""); !strings.Contains(body, "alpha.only") {
		t.Error("X-Dixie-Profile ignored")
	}
	if _, body, _ := do("GET", "/echo?t=tokA&_profile=eso&x=1", "uap", nil, ""); body != "t=tokA&x=1" {
		t.Errorf("_profile reached the handler: %q", body)
	}
	// a write goes to the area the page names, and only there
	form := url.Values{"t": {"tokA"}, "do": {"toggle"}, "key": {"news_schedule"}, "on": {"0"}}.Encode()
	code, _, _ = do("POST", "/system/jobs?t=tokA&_profile=eso", "uap", map[string]string{"Origin": ts.URL,
		"Content-Type": "application/x-www-form-urlencoded"}, form)
	if code != 303 {
		t.Fatalf("toggle: %d", code)
	}
	var va, vb string
	pa.QueryRow(ctx, "SELECT coalesce((SELECT value FROM settings WHERE key='news_schedule'), '')").Scan(&va)
	pb.QueryRow(ctx, "SELECT coalesce((SELECT value FROM settings WHERE key='news_schedule'), '')").Scan(&vb)
	if va != "" || vb != "off" {
		t.Fatalf("the write crossed areas: uap %q, eso %q", va, vb)
	}

	// the menu: each area's modules, and the switcher with every area
	_, ua, _ := do("GET", "/system/jobs?t=tokA", "uap", nil, "")
	_, eb, _ := do("GET", "/system/jobs?t=tokA", "eso", nil, "")
	for _, slug := range []string{"atlas", "trends", "flaps", "families", "resemblance", "retellings", "review", "claims", "disputes"} {
		if !strings.Contains(ua, `data-slug="`+slug+`"`) {
			t.Errorf("uap menu lacks %s", slug)
		}
		if strings.Contains(eb, `data-slug="`+slug+`"`) {
			t.Errorf("eso menu has %s", slug)
		}
	}
	for _, slug := range []string{"home", "library", "chat", "graph", "timelines", "dossier", "news", "add", "jobs"} {
		if !strings.Contains(eb, `data-slug="`+slug+`"`) {
			t.Errorf("eso menu lacks %s", slug)
		}
	}
	for _, want := range []string{`class="dx-brand dx-switch"`, `data-profile="eso"`, "Invisible College", "Scriptorium", "Bestiary",
		"not set up", `profile=uap`, `--pa: #ff9e64`, `aria-current="true"`, `<svg class="dx-mark"`, `<i class="dx-pa"></i>`} {
		if !strings.Contains(eb, want) {
			t.Errorf("eso shell lacks %q", want)
		}
	}
	if strings.Count(eb, `class="dx-grp"`) != 4 { // Research, Explore (graph, timelines), Evidence, System
		t.Errorf("eso menu groups: %d", strings.Count(eb, `class="dx-grp"`))
	}

	// routes of a module the area doesn't have: 404, a page for a browser, JSON for the rest
	code, body, _ := do("GET", "/atlas?t=tokA", "eso", html, "")
	if code != 404 || !strings.Contains(body, "Not enabled for this research area") || !strings.Contains(body, "Sightings") ||
		!strings.Contains(body, "profile=uap") || !strings.Contains(body, `data-slug="library"`) {
		t.Errorf("/atlas in eso: %d %.300s", code, body)
	}
	code, body, _ = do("GET", "/trends/data?t=tokA", "eso", nil, "")
	var e struct{ Error, Module string }
	if code != 404 || json.Unmarshal([]byte(body), &e) != nil || e.Module != "sightings" || !strings.Contains(e.Error, "not enabled") {
		t.Errorf("/trends/data in eso: %d %s", code, body)
	}
	if code, _, _ := do("GET", "/review/queue?t=tokA", "eso", nil, ""); code != 404 {
		t.Errorf("/review/queue in eso: %d", code)
	}
	if code, _, _ := do("GET", "/atlas/sky/1?t=tokA", "eso", nil, ""); code != 404 {
		t.Errorf("/atlas/sky/ in eso: %d", code)
	}
	if code, _, _ := do("GET", "/review/queue?t=tokA", "uap", nil, ""); code == 404 {
		t.Error("/review/queue in uap: 404")
	}
	// the dashboard of an area without sightings has no sightings tiles
	_, home, _ := do("GET", "/?t=tokA", "eso", nil, "")
	if strings.Contains(home, "Waiting for review") || strings.Contains(home, ">Sightings<") || !strings.Contains(home, "Documents") {
		t.Error("eso dashboard shows sightings tiles")
	}
	_, home, _ = do("GET", "/?t=tokA", "uap", nil, "")
	if !strings.Contains(home, "Waiting for review") {
		t.Error("uap dashboard lacks the review tile")
	}

	// an area whose database can't be opened: its pages say so, behind the same token
	if code, _, _ := do("GET", "/library", "crypto", nil, ""); code != 403 {
		t.Errorf("unavailable area without token: %d", code)
	}
	code, body, _ = do("GET", "/library?t=tokA", "crypto", html, "")
	if code != 503 || !strings.Contains(body, "dixie_crypto") || !strings.Contains(body, "Bestiary") {
		t.Errorf("unavailable area: %d %.200s", code, body)
	}
	// nav counts come from the area's own database
	pb.Exec(ctx, "INSERT INTO jobs(kind, status, finished_at) VALUES('x', 'failed', now())")
	var na, nb map[string]int64
	_, body, _ = do("GET", "/_go/nav?t=tokA", "uap", nil, "")
	json.Unmarshal([]byte(body), &na)
	_, body, _ = do("GET", "/_go/nav?t=tokA", "eso", nil, "")
	json.Unmarshal([]byte(body), &nb)
	if na["jobs_failed"] != 0 || nb["jobs_failed"] != 1 {
		t.Errorf("nav counts: uap %v eso %v", na, nb)
	}
}

// With one area there is no switcher, and a server without features shows every module.
func TestSingleAreaShellIsUnchanged(t *testing.T) {
	s := &Server{Title: "Invisible College"}
	nav := s.Nav("tok", "Home", "home", "")
	if strings.Contains(nav, `class="dx-brand dx-switch"`) || !strings.Contains(nav, `<a class="dx-brand" href="/?t=tok">`) || !strings.Contains(nav, `data-slug="atlas"`) {
		t.Errorf("%.400s", nav)
	}
}

// Every route the server registers belongs to a module (internal/profile/modules.go).
func TestEveryRouteHasAModule(t *testing.T) {
	s := New(nil, "t", "t", "")
	for _, p := range s.Owned() {
		if _, ok := profile.Routes[p]; !ok {
			t.Errorf("route %s has no module in profile.Routes", p)
		}
	}
	for p := range profile.Routes {
		if s.match1(p) == nil {
			t.Errorf("profile.Routes lists %s, which the server doesn't register", p)
		}
	}
}

func (s *Server) match1(p string) http.Handler {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.handlers[p]
}
