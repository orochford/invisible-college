package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

// readerFixture: a workspace with a PDF, an image, a video with two keyframes, a file outside the workspace and
// a symlink out of it; documents for each plus a text-only one; pages, sightings (two joined into an incident
// across documents), a family, entities with evidence, annotations and a sky check. HOME is a temp folder, so
// the page cache is too. The worker is a fake that records its calls.
type readerEnv struct {
	home, ws string
	url      string // the test server
	pool     *pgxpool.Pool
	get      func(path string) (int, http.Header, string)
	calls    func() []string
	worker   map[string]http.HandlerFunc
}

func readerFixture(t *testing.T) readerEnv {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DIXIE_FILE_ROOTS", "")
	ws := filepath.Join(home, "ws")
	outside := filepath.Join(home, "elsewhere")
	for _, d := range []string{ws, outside, filepath.Join(ws, "media")} {
		os.MkdirAll(d, 0o755)
	}
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(ws, "book.pdf"), "%PDF-1.4 not really")
	write(filepath.Join(ws, "photo.PNG"), "png bytes")
	write(filepath.Join(ws, "clip.mp4"), "0123456789video")
	write(filepath.Join(ws, "media", "f1.jpg"), "frame one")
	write(filepath.Join(ws, "media", "f2.jpg"), "frame two")
	write(filepath.Join(outside, "secret.png"), "not yours")
	os.Symlink(filepath.Join(outside, "secret.png"), filepath.Join(ws, "link.png"))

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
	meta := func(m map[string]any) string { b, _ := json.Marshal(m); return string(b) }
	for _, q := range []string{
		"INSERT INTO settings(key, value) VALUES('web_token', 'tok')",
		"INSERT INTO collections(id, name, slug) VALUES(1, 'Books', 'books')",
		`INSERT INTO documents(id, title, source, collection_id, kind, author, published, tags, meta) VALUES
			(1, 'The Book __T__', 'mem://1', 1, 'pdf', 'Vallée', '1969', '{book}', '` + meta(map[string]any{
			"original_path": filepath.Join(ws, "book.pdf"), "sha256": "abc123", "ocr_pages": []int{1}, "ocr": "tesseract",
			"page_history": map[string]any{"2": []any{map[string]any{"replaced_by": "glm", "at": "2026-11-01T10:00:00"}}}}) + `'),
			(2, 'Photo', 'mem://2', NULL, 'image', NULL, NULL, '{}', '` + meta(map[string]any{"original_path": filepath.Join(ws, "photo.PNG")}) + `'),
			(3, 'Clip', 'mem://3', NULL, 'video', NULL, NULL, '{}', '` + meta(map[string]any{"original_path": filepath.Join(ws, "clip.mp4"),
			"frames": []string{filepath.Join(ws, "media", "f1.jpg"), filepath.Join(outside, "secret.png"), filepath.Join(ws, "media", "f2.jpg")}}) + `'),
			(4, 'Notes </script>', 'mem://4', NULL, 'text', NULL, NULL, '{}', '{"file_name": "notes.txt"}'),
			(5, 'Outside', 'mem://5', NULL, 'image', NULL, NULL, '{}', '` + meta(map[string]any{"original_path": filepath.Join(outside, "secret.png")}) + `'),
			(6, 'Linked', 'mem://6', NULL, 'image', NULL, NULL, '{}', '` + meta(map[string]any{"original_path": filepath.Join(ws, "link.png")}) + `')`,
		`INSERT INTO doc_pages(document_id, idx, label, text) VALUES
			(1, 0, 'i', 'Front matter'), (1, 1, '1', 'The  object hovered
over the field. A flying saucer, they said.'), (1, 2, '2', 'Saucer again, on page two'),
			(3, 0, '00:00:00-00:05:00', 'transcript'), (4, 0, '1', 'plain text')`,
		`INSERT INTO sightings(id, document_id, page_idx, date, location, country, quote, summary, review) VALUES
			(10, 1, 1, '1964-04-24', 'Socorro', 'US', 'object hovered over the field', 'An egg-shaped object', NULL),
			(11, 4, 0, '1964-04-25', 'Socorro', 'US', 'a second account of the landing', 'Second   account', 'ok'),
			(12, 4, 0, '1964-04-26', 'Socorro', 'US', 'dropped one', 'x', 'dropped')`,
		"INSERT INTO events(id, date, place, country, summary, n_reports, n_documents, n_collections) VALUES(1, '1964-04-24', 'Socorro', 'US', 'egg', 2, 2, 1)",
		"INSERT INTO event_sightings(event_id, sighting_id) VALUES(1, 10), (1, 11), (1, 12)",
		"INSERT INTO entities(id, name, type) VALUES(1, 'Lonnie Zamora', 'person'), (2, 'Socorro', 'place')",
		"INSERT INTO relations(id, src_id, rel, dst_id) VALUES(1, 1, 'witnessed_at', 2)",
		`INSERT INTO evidence(entity_id, relation_id, document_id, page_idx, quote) VALUES
			(1, NULL, 1, 1, 'Zamora saw it'), (NULL, 1, 1, 1, 'Zamora at Socorro, the longer quote'),
			(1, NULL, 4, 0, 'Zamora elsewhere')`,
		`INSERT INTO annotations(id, document_id, page_idx, start_offset, end_offset, quote, note, kind, tags, created_at, updated_at) VALUES
			(1, 1, 1, 4, 16, 'object hovered', '', 'highlight', '{hl-green,x}', '2026-11-01 10:00:00+00', '2026-11-01 10:00:00.5+00'),
			(2, 1, 1, 0, 3, 'OBJECT   HOVERED over', 'a note', 'note', '{}', '2026-11-01 10:00:00+00', '2026-11-01 10:00:00+00'),
			(3, 1, 2, NULL, NULL, 'not on the page', '', 'highlight', '{hl-pink,hl-blue}', '2026-11-01 10:00:00+00', '2026-11-01 10:00:00+00')`,
		"INSERT INTO sky_checks(sighting_id, time_basis, summary) VALUES(10, 'local', 'Venus was bright in the west')",
		"INSERT INTO report_family_runs(id, k, n_rows, n_clustered) VALUES(1, 2, 3, 3)",
		"INSERT INTO report_family_groups(run_id, idx, name) VALUES(1, 0, 'Lights')",
		"INSERT INTO report_families(id, run_id, idx, name, size, group_idx) VALUES(7, 1, 0, 'Egg-shaped landings', 2, 0)",
		"INSERT INTO sighting_family(sighting_id, family_id, distance, typicality) VALUES(10, 7, 0.1, 0.9), (11, 7, 0.2, 0.8)",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var mu sync.Mutex
	var calls []string
	env := readerEnv{home: home, ws: ws, pool: pool, worker: map[string]http.HandlerFunc{}}
	wk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, r.URL.Path+" "+string(b))
		h := env.worker[r.URL.Path]
		mu.Unlock()
		if h == nil {
			http.Error(w, `{"error": "nothing here"}`, 500)
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(b)))
		h(w, r)
	}))
	t.Cleanup(wk.Close)
	s := New(pool, "Test College", "test", wk.URL)
	s.Profile.Workspace = ws
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	env.url = ts.URL
	env.get = func(path string) (int, http.Header, string) {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(b)
	}
	env.calls = func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := calls
		calls = nil
		return out
	}
	return env
}

func TestReaderPage(t *testing.T) {
	e := readerFixture(t)
	if code, _, _ := e.get("/doc/1"); code != 403 {
		t.Errorf("without token: %d", code)
	}
	code, h, body := e.get("/doc/1?t=tok")
	if code != 200 || !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("%d %v", code, h)
	}
	wantAll(t, "pdf", body, "<title>The Book tok · Test College</title>", // __T__ in a title becomes the token, as in Python
		`"id": 1, "title": "The Book __T__", "kind": "pdf", "author": "Vallée", "published": "1969", "url": null, `+
			`"collection": "Books", "tags": ["book"], "view": "pdf", "file": "book.pdf", "missing_file": false, "frames": 0, `+
			`"pages": [{"idx": 0, "label": "i"}, {"idx": 1, "label": "1"}, {"idx": 2, "label": "2"}]`,
		`START = 0, HL = {"q": ""}`, `<a class="back" href="/library?t=tok"`, `const T = "tok"`)

	_, _, body = e.get("/doc/1?t=tok&s=10&hq=a+passage")
	wantAll(t, "sighting", body, `START = 1, HL = {"q": "", "quote": "object hovered over the field", "s": 10}`)
	_, _, body = e.get("/doc/1?t=tok&s=10&p=2&q=saucer")
	wantAll(t, "p wins", body, `START = 2, HL = {"q": "saucer", "s": 10, "quote": "object hovered over the field"}`)
	_, _, body = e.get("/doc/1?t=tok&s=11&label=2")
	wantAll(t, "label; a sighting of another document is ignored", body, `START = 2, HL = {"q": ""}`)
	_, _, body = e.get("/doc/1?t=tok&p=abc")
	wantAll(t, "bad p", body, `START = 0,`)

	_, _, body = e.get("/doc/4?t=tok")
	wantAll(t, "text only", body, `"title": "Notes <\/script>"`, `"view": "text", "file": "notes.txt", "missing_file": false`)
	_, _, body = e.get("/doc/3?t=tok")
	wantAll(t, "video", body, `"view": "video", "file": "clip.mp4", "missing_file": false, "frames": 2`)
	for _, id := range []string{"5", "6"} { // outside the workspace, directly or through a symlink
		_, _, body = e.get("/doc/" + id + "?t=tok")
		wantAll(t, "outside "+id, body, `"view": "text", "file": null, "missing_file": true`)
	}
	if code, _, body := e.get("/doc/99?t=tok"); code != 404 || body != "no document 99" {
		t.Errorf("missing doc: %d %q", code, body)
	}
}

func TestReaderJSON(t *testing.T) {
	e := readerFixture(t)
	js := func(path string) any {
		t.Helper()
		code, _, body := e.get(path)
		if code != 200 {
			t.Fatalf("%s: %d %s", path, code, body)
		}
		var v any
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatalf("%s: %v %s", path, err, body)
		}
		return v
	}
	same := func(what string, got any, want string) {
		t.Helper()
		var w any
		json.Unmarshal([]byte(want), &w)
		g, _ := json.Marshal(got)
		ww, _ := json.Marshal(w)
		if string(g) != string(ww) {
			t.Errorf("%s:\n got %s\nwant %s", what, g, ww)
		}
	}
	same("text", js("/doc/1/text/1?t=tok"), `{"idx": 1, "label": "1", "text": "The  object hovered\nover the field. A flying saucer, they said.",
		"source": "OCR (tesseract)", "history": 0,
		"sightings": [{"id": 10, "date": "1964-04-24", "place": "Socorro", "quote": "object hovered over the field", "review": null}],
		"notes": [{"kind": "note", "quote": "OBJECT   HOVERED over", "note": "a note"}, {"kind": "highlight", "quote": "object hovered", "note": ""}]}`)
	if v := js("/doc/1/text/2?t=tok").(map[string]any); v["source"] != "re-read (glm, 2026-11-01)" || v["history"] != 1.0 {
		t.Errorf("re-read source: %v", v)
	}
	if v := js("/doc/1/text/0?t=tok").(map[string]any); v["source"] != "the PDF's own text layer" {
		t.Errorf("text layer source: %v", v)
	}
	if code, _, body := e.get("/doc/1/text/9?t=tok"); code != 404 || body != "not found" {
		t.Errorf("missing page: %d %q", code, body)
	}

	same("find", js("/doc/1/find?t=tok&q=saucer"), `[{"idx": 1, "label": "1", "snippet": "The object hovered over the field. A flying saucer, they said."},
		{"idx": 2, "label": "2", "snippet": "Saucer again, on page two"}]`)
	same("find nothing", js("/doc/1/find?t=tok&q=+"), `[]`)

	same("annotations", js("/doc/1/annotations?t=tok"), `[
		{"id": 2, "page": 1, "label": "1", "quote": "OBJECT   HOVERED over", "note": "a note", "kind": "note", "tags": [], "colour": "yellow",
		 "by": "you", "at": [5, 24], "created": "2026-11-01T10:00:00+00:00", "updated": "2026-11-01T10:00:00+00:00"},
		{"id": 1, "page": 1, "label": "1", "quote": "object hovered", "note": "", "kind": "highlight", "tags": ["x"], "colour": "green",
		 "by": "you", "at": [5, 19], "created": "2026-11-01T10:00:00+00:00", "updated": "2026-11-01T10:00:00.500000+00:00"},
		{"id": 3, "page": 2, "label": "2", "quote": "not on the page", "note": "", "kind": "highlight", "tags": [], "colour": "pink",
		 "by": "you", "at": null, "created": "2026-11-01T10:00:00+00:00", "updated": "2026-11-01T10:00:00+00:00"}]`)

	same("entities", js("/doc/1/entities/1?t=tok"), `{"total": 2, "entities": [
		{"id": 1, "name": "Lonnie Zamora", "type": "person", "cites": 2, "relations": 1, "quote": "Zamora at Socorro, the longer quote"},
		{"id": 2, "name": "Socorro", "type": "place", "cites": 1, "relations": 1, "quote": "Zamora at Socorro, the longer quote"}]}`)
	same("sky", js("/atlas/sky/10?t=tok"), `{"sky": "Venus was bright in the west"}`)
	same("no sky", js("/atlas/sky/11?t=tok"), `{"sky": null}`)

	// cross-references: the incident (the dropped report left out), entities elsewhere, and the family from the worker
	e.worker["/family-neighbours"] = func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"similar": {"10": [11, 999]}}`))
	}
	same("xref", js("/doc/1/xref/1?t=tok"), `{"incidents": [{"event": 1, "date": "1964-04-24", "place": "Socorro", "documents": 2,
		"reports": [{"sighting": 11, "doc": 4, "title": "Notes </script>", "idx": 0, "label": "1", "date": "1964-04-25", "place": "Socorro",
		             "quote": "a second account of the landing"}]}],
		"entities": [{"id": 1, "name": "Lonnie Zamora", "type": "person", "cites": 2, "quote": "Zamora at Socorro, the longer quote",
		              "documents": 1, "in": [{"doc": 4, "title": "Notes </script>", "idx": 0, "label": "1", "cites": 1, "quote": "Zamora elsewhere"}]},
		             {"id": 2, "name": "Socorro", "type": "place", "cites": 1, "quote": "Zamora at Socorro, the longer quote", "documents": 0, "in": []}],
		"similar": [],
		"families": [{"sighting": 10, "family_id": 7, "family": "Egg-shaped landings", "kind": "Lights",
		              "similar": [{"sighting": 11, "doc": 4, "idx": 0, "title": "Notes </script>", "date": "1964-04-25", "place": "Socorro, US", "quote": "Second account"}]}]}`)
	calls := e.calls()
	if len(calls) != 1 || !strings.HasPrefix(calls[0], `/family-neighbours {"db":"`) ||
		!strings.Contains(calls[0], `"run":1,"rows":[{"id":10,"summary":"An egg-shaped object"`) ||
		!strings.HasSuffix(calls[0], `"families":{"10":0},"n":3}`) {
		t.Errorf("worker call: %v", calls)
	}
	js("/doc/1/xref/1?t=tok") // cached: the worker isn't asked again
	if c := e.calls(); len(c) != 0 {
		t.Errorf("not cached: %v", c)
	}
}

func TestReaderFamiliesWithoutWorker(t *testing.T) {
	e := readerFixture(t) // the fake worker answers 500 on every path
	code, _, body := e.get("/doc/1/xref/1?t=tok")
	if code != 200 || !strings.Contains(body, `"families":[]`) {
		t.Errorf("%d %s", code, body)
	}
	e.get("/doc/1/xref/1?t=tok") // a failed answer is not cached
	if c := e.calls(); len(c) != 2 {
		t.Errorf("calls: %v", c)
	}
}

func TestReaderImagesAndFiles(t *testing.T) {
	e := readerFixture(t)
	pdf := filepath.Join(e.ws, "book.pdf")
	cache := filepath.Join(e.home, ".cache", "dixie", "pages", "abc123")
	os.MkdirAll(cache, 0o755)
	os.WriteFile(filepath.Join(cache, "1-144.jpg"), []byte("cached jpeg"), 0o644)

	// a cached page is served without the worker; dpi snaps to 96/144/200/300 (ties to the lower)
	code, h, body := e.get("/doc/1/page/1.jpg?t=tok&dpi=150")
	if code != 200 || body != "cached jpeg" || h.Get("Content-Type") != "image/jpeg" || h.Get("Cache-Control") != "private, max-age=86400" {
		t.Errorf("cached: %d %q %v", code, body, h)
	}
	if c := e.calls(); len(c) != 0 {
		t.Errorf("worker asked for a cached page: %v", c)
	}
	// not cached: the worker renders into the cache, Go serves the file
	e.worker["/render"] = func(w http.ResponseWriter, r *http.Request) {
		var d struct {
			Path string
			Page int
			Dpi  int
			Key  string
		}
		json.NewDecoder(r.Body).Decode(&d)
		if d.Page == 7 {
			w.WriteHeader(404)
			w.Write([]byte(`{"error": "page 8 of 3"}`))
			return
		}
		out := filepath.Join(cache, "0-96.jpg")
		os.WriteFile(out, []byte("rendered"), 0o644)
		json.NewEncoder(w).Encode(map[string]any{"path": out, "dpi": d.Dpi})
	}
	code, _, body = e.get("/doc/1/page/0.jpg?t=tok&dpi=120")
	if code != 200 || body != "rendered" {
		t.Errorf("rendered: %d %q", code, body)
	}
	if c := e.calls(); len(c) != 1 || c[0] != `/render {"dpi":96,"key":"abc123","page":0,"path":"`+pdf+`"}` {
		t.Errorf("render call: %v", c)
	}
	if code, _, body := e.get("/doc/1/page/7.jpg?t=tok"); code != 404 || body != "page 8 of 3" {
		t.Errorf("out of range: %d %q", code, body)
	}
	if code, _, body := e.get("/doc/2/page/0.jpg?t=tok"); code != 404 || body != "no PDF on disk for this document" {
		t.Errorf("not a pdf: %d %q", code, body)
	}

	e.calls()
	// boxes: from the worker for a PDF, [] without asking for anything else
	e.worker["/boxes"] = func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`[[0.1, 0.2, 0.3, 0.4]]`)) }
	if _, _, body := e.get("/doc/1/boxes/1?t=tok&q=hovered"); body != `[[0.1, 0.2, 0.3, 0.4]]` {
		t.Errorf("boxes: %s", body)
	}
	for _, p := range []string{"/doc/1/boxes/1?t=tok&q=+", "/doc/2/boxes/0?t=tok&q=a", "/doc/99/boxes/0?t=tok&q=a"} {
		if _, _, body := e.get(p); body != "[]" {
			t.Errorf("%s: %s", p, body)
		}
	}
	if c := e.calls(); len(c) != 1 || c[0] != `/boxes {"page":1,"path":"`+pdf+`","q":"hovered"}` {
		t.Errorf("boxes calls: %v", c)
	}

	// files: images and videos whole (with Range), only from the workspace; keyframes by number
	if code, h, body := e.get("/doc/2/file?t=tok"); code != 200 || body != "png bytes" || h.Get("Content-Type") != "image/png" {
		t.Errorf("image: %d %q %v", code, body, h)
	}
	for path, want := range map[string]string{
		"/doc/1/file?t=tok":    "only images and videos are served whole",
		"/doc/4/file?t=tok":    "the source file is not on disk",
		"/doc/5/file?t=tok":    "the source file is not on disk",
		"/doc/6/file?t=tok":    "the source file is not on disk",
		"/doc/3/frame/2?t=tok": "no such keyframe",
		"/doc/4/frame/0?t=tok": "no such keyframe",
	} {
		if code, _, body := e.get(path); code != 404 || body != want {
			t.Errorf("%s: %d %q", path, code, body)
		}
	}
	if _, _, body := e.get("/doc/3/frame/1?t=tok"); body != "frame two" { // the frame outside the workspace is skipped
		t.Errorf("frame: %q", body)
	}
	if code, h, body := e.get("/doc/3/file?t=tok"); code != 200 || body != "0123456789video" || h.Get("Accept-Ranges") != "bytes" {
		t.Errorf("video: %d %q %v", code, body, h)
	}
}

func TestReaderPlaceQuote(t *testing.T) {
	text := "Héllo  wörld,\nthe Object\t hovered."
	p := func(q string, s, e *int64) []int64 { return rdPlace(text, &q, s, e) }
	i := func(n int64) *int64 { return &n }
	cases := []struct {
		got, want []int64
	}{
		{p("wörld", nil, nil), []int64{7, 12}},               // code points, not bytes
		{p("wörld", i(7), i(12)), []int64{7, 12}},            // offsets that still hold
		{p("wörld", i(0), i(5)), []int64{7, 12}},             // stale offsets: found again
		{p("object hovered", nil, nil), []int64{18, 33}},     // case and whitespace ignored
		{p("  OBJECT HOVERED. ", nil, nil), []int64{18, 34}}, // stripped first
		{p("missing", nil, nil), nil},
		{p("", nil, nil), nil},
		{p("   ", nil, nil), nil},
	}
	for k, c := range cases {
		if !equalInts(c.got, c.want) {
			t.Errorf("case %d: %v, want %v", k, c.got, c.want)
		}
	}
	if got := rdShort(strPtr("one two three"), 8); got != "one…" {
		t.Errorf("short: %q", got)
	}
	if got := rdShort(strPtr("abcdefghij"), 5); got != "abcd…" {
		t.Errorf("short, no space: %q", got)
	}
	if p, dpi := rdCachePath("/a b/c.pdf", 3, 250, ""); dpi != 200 || !strings.HasSuffix(p, "/.cache/dixie/pages/_a_b_c_pdf/3-200.jpg") {
		t.Errorf("cache path: %s %d", p, dpi)
	}
}

func equalInts(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func strPtr(s string) *string { return &s }

// With DIXIE_FAMILIES_GO=1 the neighbours come from the Go model file (FamilyNeighbours), not the worker: same rows
// in, same panel out; no model file is the worker's 404 (no families).
func TestReaderFamiliesGo(t *testing.T) {
	e := readerFixture(t)
	t.Setenv("DIXIE_FAMILIES_GO", "1")
	var got struct {
		ws, db string
		run    int64
		rows   []map[string]any
		idx    map[int64]int
		n      int
	}
	missing := false
	old := FamilyNeighbours
	t.Cleanup(func() { FamilyNeighbours = old })
	FamilyNeighbours = func(ws, db string, run int64, rows []map[string]any, idx map[int64]int, n int) (map[int64][]int64, error) {
		got.ws, got.db, got.run, got.rows, got.idx, got.n = ws, db, run, rows, idx, n
		if missing {
			return nil, &os.PathError{Op: "open", Path: "x", Err: os.ErrNotExist}
		}
		return map[int64][]int64{10: {11, 999}}, nil
	}
	code, _, body := e.get("/doc/1/xref/1?t=tok")
	if code != 200 || !strings.Contains(body, `"families":[{"sighting":10,"family_id":7,"family":"Egg-shaped landings","kind":"Lights",`+
		`"similar":[{"sighting":11,"doc":4,"idx":0,"title":"Notes </script>","date":"1964-04-25","place":"Socorro, US","quote":"Second account"}]}]`) {
		t.Errorf("%d %s", code, body)
	}
	if c := e.calls(); len(c) != 0 {
		t.Errorf("the worker was asked: %v", c)
	}
	if got.run != 1 || got.n != 3 || got.idx[10] != 0 || len(got.rows) == 0 || got.rows[0]["summary"] != "An egg-shaped object" ||
		got.ws == "" || got.db == "" {
		t.Errorf("arguments: %+v", got)
	}
	// no model file: no families, and the answer is cached like the worker's 404
	missing = true
	e2 := readerFixture(t)
	if code, _, body := e2.get("/doc/1/xref/1?t=tok"); code != 200 || !strings.Contains(body, `"families":[]`) {
		t.Errorf("no model: %d %s", code, body)
	}
}

// TestReaderMissingFile: a document whose file is not here (the starter pack's videos: only library_path, no
// original_path, frames or file) says so instead of passing as a text document, names where to get it, and the
// file can be linked again (checked against the import's sha256); a Windows-recorded path and a video saved
// without an extension are handled.
func TestReaderMissingFile(t *testing.T) {
	e := readerFixture(t)
	t.Setenv("DIXIE_LIBRARY", e.ws)
	ctx := context.Background()
	video := "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom" + strings.Repeat("v", 600)
	sum := sha256.Sum256([]byte(video))
	os.WriteFile(filepath.Join(e.ws, "noext"), []byte(video), 0o644)
	meta := func(m map[string]any) string { b, _ := json.Marshal(m); return string(b) }
	for _, q := range []string{
		"INSERT INTO collections(id, name, slug, source_url) VALUES(2, 'PURSUE releases', 'pursue-releases', 'https://www.war.gov/ufo/')",
		`INSERT INTO documents(id, title, source, collection_id, kind, meta) VALUES
			(20, 'DOD 1', 'file:x', 2, 'video', '` + meta(map[string]any{"library_path": "collections/pursue-releases/vids/DOD_1.mp4",
			"file_name": "DOD_1.mp4", "sha256": hex.EncodeToString(sum[:])}) + `'),
			(21, 'Windows clip', 'file:y', NULL, 'video', '` + meta(map[string]any{"original_path": `C:\Users\me\Videos\Clip.MP4`}) + `'),
			(22, 'No extension', 'file:z', NULL, 'video', '` + meta(map[string]any{"original_path": filepath.Join(e.ws, "noext")}) + `')`,
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES (20, 0, '00:00:00-00:00:13', 'the transcript')",
	} {
		if _, err := e.pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	target := filepath.Join(e.ws, "collections", "pursue-releases", "vids", "DOD_1.mp4")
	tj, _ := json.Marshal(target)
	_, _, body := e.get("/doc/20?t=tok")
	wantAll(t, "starter video", body, `"view": "text", "file": "DOD_1.mp4", "missing_file": true, "frames": 0`,
		`"expect": "video", "expect_name": "DOD_1.mp4", "source_url": "https://www.war.gov/ufo/", "save_to": `+string(tj)+`, "checked": true`)
	_, _, body = e.get("/doc/21?t=tok")
	wantAll(t, "windows path", body, `"missing_file": true`, `"expect": "video", "expect_name": "Clip.MP4", "source_url": "", `+
		`"save_to": "`+filepath.Join(e.ws, "relinked", "21", "Clip.MP4")+`", "checked": false`)
	_, _, body = e.get("/doc/22?t=tok")
	wantAll(t, "no extension", body, `"view": "video", "file": "noext", "missing_file": false`)
	if strings.Contains(body, `"expect"`) {
		t.Error("a found file needs no missing-file notice")
	}
	if code, h, b := e.get("/doc/22/file?t=tok"); code != 200 || h.Get("Content-Type") != "video/mp4" || b != video {
		t.Errorf("no-extension video: %d %v", code, h)
	}

	upload := func(id int, name, content string, auth bool) (int, string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", name)
		fw.Write([]byte(content))
		mw.Close()
		u := fmt.Sprintf("%s/doc/%d/relink", e.url, id)
		if auth {
			u += "?t=tok"
		}
		req, _ := http.NewRequest("POST", u, &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Origin", e.url)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := upload(20, "DOD_1.mp4", video, false); code != 403 {
		t.Errorf("relink without the token: %d", code)
	}
	if code, b := upload(20, "DOD_1.mov", video, true); code != 400 || !strings.Contains(b, "Choose a .mp4 file") {
		t.Errorf("wrong extension: %d %s", code, b)
	}
	if code, b := upload(20, "DOD_1.mp4", video+"x", true); code != 422 || !strings.Contains(b, "not the same file") {
		t.Errorf("wrong content: %d %s", code, b)
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("a refused upload left a file")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".relink-*")); len(left) > 0 {
		t.Errorf("temp files left: %v", left)
	}
	if code, b := upload(20, "dod_1.MP4", video, true); code != 200 || !strings.Contains(b, `"ok": true`) {
		t.Fatalf("relink: %d %s", code, b)
	}
	if got, _ := os.ReadFile(target); string(got) != video {
		t.Error("relinked file not at its library place")
	}
	_, _, body = e.get("/doc/20?t=tok")
	wantAll(t, "relinked", body, `"view": "video", "file": "DOD_1.mp4", "missing_file": false`)
	req, _ := http.NewRequest("GET", e.url+"/doc/20/file?t=tok", nil)
	req.Header.Set("Range", "bytes=0-3")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 206 || resp.Header.Get("Content-Type") != "video/mp4" {
		t.Errorf("range on the relinked video: %v %v", err, resp)
	} else {
		resp.Body.Close()
	}
	if code, _ := upload(20, "DOD_1.mp4", video, true); code != 409 {
		t.Errorf("relink when the file is there: %d", code)
	}
	// a Windows-recorded document without a library place goes to a folder of its own, and records it
	if code, b := upload(21, "clip.mp4", video, true); code != 200 {
		t.Fatalf("relink windows: %d %s", code, b)
	}
	var lp string
	e.pool.QueryRow(ctx, "SELECT meta->>'library_path' FROM documents WHERE id=21").Scan(&lp)
	if lp != "relinked/21/Clip.MP4" {
		t.Errorf("library_path after relink: %q", lp)
	}
	_, _, body = e.get("/doc/21?t=tok")
	wantAll(t, "windows relinked", body, `"view": "video", "file": "Clip.MP4", "missing_file": false`)
}

func TestReaderPathHelpers(t *testing.T) {
	for in, want := range map[string]string{`C:\Users\me\a.b\clip.MP4`: "clip.MP4", "/home/me/x.mp4": "x.mp4", "x.mp4": "x.mp4",
		`collections/p/v.webm`: "v.webm", "": ""} {
		if got := rdBase(in); got != want {
			t.Errorf("rdBase(%q) = %q", in, got)
		}
	}
	m := rdParseMeta([]byte(`{"original_path": "C:\\x.y\\noext", "file_name": "noext"}`))
	if v := rdExpectView(m, "video"); v != "video" {
		t.Errorf("expect by kind: %s", v)
	}
	if v := rdExpectView(rdParseMeta([]byte(`{"file_name": "notes.txt"}`)), "text"); v != "text" {
		t.Errorf("text: %s", v)
	}
}
