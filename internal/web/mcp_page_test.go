package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dixie/internal/mcp"
)

// The OAuth callback answers without the web token (checked by its one-time state instead); anything else
// passes through to the site, which still wants the token.
func TestMCPCallbackRoute(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) })
	h := MCPCallback(next)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", mcp.CallbackPath+"?code=x&state=unknown", nil))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "no login is waiting") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/system/mcp", nil))
	if rec.Code != 299 {
		t.Fatalf("passthrough: %d", rec.Code)
	}
	r := httptest.NewRequest("GET", "/system/mcp/login", nil)
	r.Host = "localhost:8766"
	if got := mcpRedirect(r); got != "http://localhost:8766"+mcp.CallbackPath {
		t.Fatal(got)
	}
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Host = "dixie.example"
	if got := mcpRedirect(r); got != "https://dixie.example"+mcp.CallbackPath {
		t.Fatal(got)
	}
}
