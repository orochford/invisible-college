package web

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func TestOwnedRoutesNeedTokenAndTheRestIsProxied(t *testing.T) {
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

	// a fake Python web UI: echoes the path and streams /chat/send in two flushed chunks
	py := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat/send" {
			w.Header().Set("Content-Type", "application/x-ndjson")
			fmt.Fprintln(w, `{"type":"text","text":"a"}`)
			w.(http.Flusher).Flush()
			time.Sleep(300 * time.Millisecond)
			fmt.Fprintln(w, `{"type":"final"}`)
			return
		}
		fmt.Fprintf(w, "python %s t=%s", r.URL.Path, r.URL.Query().Get("t"))
	}))
	defer py.Close()
	up, _ := url.Parse(py.URL)
	s := New(pool, "Test", up, "test", "")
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
	if _, body, _ := get("/not-ported?t=tok&q=x"); body != "python /not-ported t=tok" {
		t.Fatalf("proxied route: %q", body)
	}
	// streaming passes through chunk by chunk, not buffered until the end
	resp, err := http.Get(ts.URL + "/chat/send?t=tok")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	start := time.Now()
	line, _ := bufio.NewReader(resp.Body).ReadString('\n')
	if !strings.Contains(line, `"text"`) || time.Since(start) > 250*time.Millisecond {
		t.Fatalf("first chunk %q arrived after %v (buffered?)", line, time.Since(start))
	}
}
