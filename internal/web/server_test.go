package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func TestOwnedRoutesNeedTokenAndTheRestIs404(t *testing.T) {
	ctx := context.Background()
	dsn := testdb.New(t)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, conn.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	pool.Exec(ctx, "INSERT INTO settings(key, value) VALUES('web_token', 'tok')")

	s := New(pool, "Test", "test", "")
	s.Handle("/go-page", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "go page") }))
	s.Handle("/go-tree/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "tree "+r.URL.Path) }))
	ts := httptest.NewServer(s)
	defer ts.Close()

	get := func(path string) (int, string, http.Header) {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}
	if code, _, _ := get("/go-page"); code != 403 {
		t.Fatalf("owned route without token: %d", code)
	}
	if code, body, h := get("/go-page?t=tok"); code != 200 || body != "go page" || h.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("owned route: %d %q %v", code, body, h)
	}
	if _, body, _ := get("/go-tree/a/b?t=tok"); body != "tree /go-tree/a/b" {
		t.Fatalf("prefix route: %q", body)
	}
	// no proxy any more: unknown paths are Go's 404, with or without the token
	for _, p := range []string{"/not-ported?t=tok&q=x", "/not-ported", "/api/tools?t=tok", "/upload?t=tok"} {
		if code, _, _ := get(p); code != 404 {
			t.Errorf("%s: %d, want 404", p, code)
		}
	}
	// a method an owned route doesn't take: 405, not a proxy
	resp, err := http.Post(ts.URL+"/trends?t=tok", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 405 {
		t.Errorf("POST /trends: %d", resp.StatusCode)
	}
	// the health page no longer names a Python web UI
	if _, body, _ := get("/_go/health?t=tok"); strings.Contains(body, "python_web") || !strings.Contains(body, `"go_routes"`) {
		t.Errorf("health %s", body)
	}
}
