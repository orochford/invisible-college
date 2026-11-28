// Package web is the browser-facing server. During the port it owns some routes and reverse-proxies the rest
// to the Python web UI, so every page keeps working while routes move to Go one at a time.
package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Headers every page gets, as the Python web UI sends them.
var pageHeaders = map[string]string{
	"Cache-Control":   "no-store",
	"Referrer-Policy": "no-referrer",
	"X-Frame-Options": "DENY",
}

type Server struct {
	Pool     *pgxpool.Pool
	Title    string
	Upstream *url.URL // the Python web UI (e.g. http://127.0.0.1:8767); nil = no proxy
	Version  string
	Worker   string // worker base URL for health, e.g. http://127.0.0.1:8770
	Profile  ProfileInfo

	mu       sync.RWMutex
	token    string
	tokenAt  time.Time
	handlers map[string]http.Handler // path prefix -> Go handler (exact path when no trailing slash)
	nav      map[string]int64
	off      []string
	offAt    time.Time
	navAt    time.Time
	proxy    *httputil.ReverseProxy
}

func New(pool *pgxpool.Pool, title string, upstream *url.URL, version, worker string) *Server {
	s := &Server{Pool: pool, Title: title, Upstream: upstream, Version: version, Worker: worker,
		handlers: map[string]http.Handler{}}
	if upstream != nil {
		s.proxy = &httputil.ReverseProxy{
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(upstream)
				r.SetXForwarded()
				r.Out.Host = r.In.Host
			},
			FlushInterval: -1, // stream chat NDJSON and upload progress as it arrives
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				log.Printf("proxy %s: %v", r.URL.Path, err)
				http.Error(w, "the Python web UI is not answering ("+upstream.String()+"): "+err.Error(),
					http.StatusBadGateway)
			},
		}
	}
	s.Handle("/_go/health", http.HandlerFunc(s.health))
	s.Handle("/_go/nav", http.HandlerFunc(s.navCounts))
	s.registerSystem()
	s.registerHome()
	s.registerFamilies()
	s.registerFlaps()
	s.registerResemblance()
	s.registerClaims()
	s.registerDisputes()
	s.registerRetellings()
	s.registerDossier()
	s.registerGraph()
	s.registerReader()
	s.registerNews()
	s.registerReview()
	s.registerAdd()
	s.registerTrends()
	s.registerAtlas()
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

// Routes listed in the setting go_routes_off (comma-separated paths or prefixes ending in "/") go back to
// the Python web UI without a rebuild: an instant rollback for a route just moved to Go.
func (s *Server) routesOff(ctx context.Context) []string {
	s.mu.RLock()
	off, at := s.off, s.offAt
	s.mu.RUnlock()
	if time.Since(at) < 15*time.Second {
		return off
	}
	var v string
	s.Pool.QueryRow(ctx, "SELECT value FROM settings WHERE key='go_routes_off'").Scan(&v)
	off = nil
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			off = append(off, p)
		}
	}
	s.mu.Lock()
	s.off, s.offAt = off, time.Now()
	s.mu.Unlock()
	return off
}

func (s *Server) match(path string) http.Handler {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if h, ok := s.handlers[path]; ok {
		return h
	}
	best, bestLen := http.Handler(nil), -1
	for p, h := range s.handlers {
		if p != "/" && strings.HasSuffix(p, "/") && strings.HasPrefix(path, p) && len(p) > bestLen { // "/" is exact only
			best, bestLen = h, len(p)
		}
	}
	return best
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := s.match(r.URL.Path)
	if h != nil && s.proxy != nil && !strings.HasPrefix(r.URL.Path, "/_go/") {
		for _, p := range s.routesOff(r.Context()) {
			if r.URL.Path == p || (strings.HasSuffix(p, "/") && strings.HasPrefix(r.URL.Path, p)) {
				h = nil
				break
			}
		}
	}
	if h != nil {
		if !s.Authorized(r) {
			http.Error(w, "forbidden: this page needs the link's token (?t=...)", http.StatusForbidden)
			return
		}
		for k, v := range pageHeaders {
			w.Header().Set(k, v)
		}
		h.ServeHTTP(w, r)
		return
	}
	if s.proxy == nil {
		http.NotFound(w, r)
		return
	}
	s.proxy.ServeHTTP(w, r) // the Python side checks its own token
}

// Token is settings.web_token, re-read at most every 30 s so `/web newtoken` takes effect.
func (s *Server) Token(ctx context.Context) string {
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
	if s.Upstream != nil {
		out["python_web"] = s.Upstream.String()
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
