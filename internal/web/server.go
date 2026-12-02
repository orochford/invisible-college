// Package web is the browser-facing server: every page, JSON endpoint and write route. Python work (local
// models, PDF rendering, the tools) goes to the worker (Worker, dixie/worker_api.py); unknown paths are 404.
package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/profile"
)

// Headers every page gets. Referrer-Policy is same-origin, not no-referrer: the page URLs carry the web token
// (?t=), which must never reach another site, but under no-referrer browsers send "Origin: null" (and no
// Referer) on a page's own form posts and fetches (the Fetch standard's "serialize a request origin"), so the
// same-origin guards (SameOrigin, nwSameOrigin) refused every write made from a real browser.
var pageHeaders = map[string]string{
	"Cache-Control":   "no-store",
	"Referrer-Policy": "same-origin",
	"X-Frame-Options": "DENY",
}

type Server struct {
	Pool    *pgxpool.Pool
	Title   string
	Version string
	Worker  string // worker base URL for health, e.g. http://127.0.0.1:8770
	Profile ProfileInfo
	// TokenSource, when set, gives the web token instead of this database's settings.web_token: one token for
	// every research area of an install (areas.go).
	TokenSource func(context.Context) string
	Site        *Site // the install's research areas (nil: this server is the only one)

	mu       sync.RWMutex
	token    string
	tokenAt  time.Time
	handlers map[string]http.Handler // path prefix -> Go handler (exact path when no trailing slash)
	nav      map[string]int64
	navAt    time.Time
}

func New(pool *pgxpool.Pool, title string, version, worker string) *Server {
	s := &Server{Pool: pool, Title: title, Version: version, Worker: worker, handlers: map[string]http.Handler{}}
	s.Handle("/_go/health", http.HandlerFunc(s.health))
	s.Handle("/_go/nav", http.HandlerFunc(s.navCounts))
	s.registerSystem()
	s.registerAnalyses()
	s.registerDatasets()
	s.registerHome()
	s.registerFamilies()
	s.registerFlaps()
	s.registerCreatures()
	s.registerResemblance()
	s.registerClaims()
	s.registerDisputes()
	s.registerRetellings()
	s.registerDossier()
	s.registerNotes()
	s.registerGraph()
	s.registerReader()
	s.registerNews()
	s.registerReview()
	s.registerAdd()
	s.registerTrends()
	s.registerChronicle()
	s.registerAtlas()
	s.registerGeo()
	s.registerMCP()
	s.registerChat() // after registerReader: it fronts /doc/<id>/chat and /doc/<id>/note
	return s
}

// Handle makes Go own a route: an exact path, or a prefix when it ends in "/".
func (s *Server) Handle(pattern string, h http.Handler) {
	s.mu.Lock()
	s.handlers[pattern] = h
	s.mu.Unlock()
}

// Owned lists the Go-owned routes (for the health page and tests).
func (s *Server) Owned() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for p := range s.handlers {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func (s *Server) match(path string) (string, http.Handler) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if h, ok := s.handlers[path]; ok {
		return path, h
	}
	best, bestLen, pat := http.Handler(nil), -1, ""
	for p, h := range s.handlers {
		if p != "/" && strings.HasSuffix(p, "/") && strings.HasPrefix(path, p) && len(p) > bestLen { // "/" is exact only
			best, bestLen, pat = h, len(p), p
		}
	}
	return pat, best
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, fontsPrefix) { // the themes' fonts (fonts.go): public, no token
		serveFont(w, r)
		return
	}
	if ServeBrand(w, r) { // the favicons (brand.go): public, no token
		return
	}
	if h := s.installPage(r.URL.Path); h != nil { // the install's own pages (backups.go): no module, token only
		if !s.Authorized(r) {
			http.Error(w, "forbidden: this page needs the link's token (?t=...)", http.StatusForbidden)
			return
		}
		for k, v := range pageHeaders {
			w.Header().Set(k, v)
		}
		h(w, r)
		return
	}
	pat, h := s.match(r.URL.Path)
	if h != nil {
		if !s.Authorized(r) {
			http.Error(w, "forbidden: this page needs the link's token (?t=...)", http.StatusForbidden)
			return
		}
		for k, v := range pageHeaders {
			w.Header().Set(k, v)
		}
		if m := profile.RouteModule(pat); !s.Profile.Features.Has(m) {
			s.moduleOff(w, r, m)
			return
		}
		h.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// Token is settings.web_token, re-read at most every 30 s so `/web newtoken` takes effect.
func (s *Server) Token(ctx context.Context) string {
	if s.TokenSource != nil {
		return s.TokenSource(ctx)
	}
	s.mu.RLock()
	tok, at := s.token, s.tokenAt
	s.mu.RUnlock()
	if tok != "" && time.Since(at) < 30*time.Second {
		return tok
	}
	var v string
	if err := s.Pool.QueryRow(ctx, "SELECT value FROM settings WHERE key='web_token'").Scan(&v); err != nil {
		return tok
	}
	s.mu.Lock()
	s.token, s.tokenAt = v, time.Now()
	s.mu.Unlock()
	return v
}

func (s *Server) Authorized(r *http.Request) bool {
	want := s.Token(r.Context())
	got := r.URL.Query().Get("t")
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	out := map[string]any{
		"server": "dixie-go", "version": s.Version, "title": s.Title, "go_routes": s.Owned(),
		"heap_mb": ms.HeapAlloc / (1 << 20), "sys_mb": ms.Sys / (1 << 20), "goroutines": runtime.NumGoroutine(),
	}
	if s.Worker != "" {
		out["worker"] = probe(r.Context(), s.Worker+"/health")
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

func probe(ctx context.Context, u string) any {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return map[string]string{"error": err.Error()}
	}
	defer resp.Body.Close()
	var v any
	if json.NewDecoder(resp.Body).Decode(&v) != nil {
		return map[string]any{"status": resp.StatusCode}
	}
	return v
}

// navCounts feeds the badges in the left menu: sightings waiting for review, and relevant news not yet read
// from the last week. Cached for a minute.
func (s *Server) navCounts(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	cached, at := s.nav, s.navAt
	s.mu.RUnlock()
	if cached == nil || time.Since(at) > time.Minute {
		out := map[string]int64{}
		var n int64
		if s.Pool.QueryRow(r.Context(), "SELECT count(*) FROM sightings WHERE NOT quote_located AND review IS NULL").Scan(&n) == nil {
			out["review"] = n
		}
		if s.Pool.QueryRow(r.Context(), `SELECT count(*) FROM jobs WHERE status='failed'
			AND finished_at > now() - interval '1 day'`).Scan(&n) == nil {
			out["jobs_failed"] = n
		}
		if s.Pool.QueryRow(r.Context(), `SELECT count(*) FROM rss_items WHERE NOT read AND relevance >= 2
			AND created_at >= now() - interval '7 days'`).Scan(&n) == nil {
			out["news"] = n
		}
		s.mu.Lock()
		s.nav, s.navAt = out, time.Now()
		s.mu.Unlock()
		cached = out
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, max-age=60")
	json.NewEncoder(w).Encode(cached)
}
