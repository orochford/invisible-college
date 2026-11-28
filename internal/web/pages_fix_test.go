package web

// The writes of the graph split, the review, the page fixes and the annotations against a throwaway database,
// with a fake model, a fake worker and fake embeddings.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func TestFixHelpers(t *testing.T) {
	t.Setenv("DIXIE_CHUNK_SIZE", "20")
	t.Setenv("DIXIE_CHUNK_OVERLAP", "5")
	got := fxChunkText("  One two three four. Five six seven eight nine ten.  ")
	want := []string{"One two three four.", "our. Five six seven", "even eight nine ten."} // as rag.chunk_text(..., 20, 5)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("chunks %q, want %q", got, want)
	}
	note, tags := anSplitNote("interesting  claim #grusch x#no #testimony-2\n  second   line #é ")
	if note != "interesting claim x#no\nsecond line" || !reflect.DeepEqual(tags, []string{"grusch", "testimony-2", "é"}) {
		t.Errorf("split_note: %q %q", note, tags)
	}
	if got := anNormalizeTags([]string{" #Big Thing ", "big-thing", "", "X"}); !reflect.DeepEqual(got, []string{"big-thing", "x"}) {
		t.Errorf("normalize_tags: %q", got)
	}
	if why := fxUnreliable("old", strings.Repeat("The same sentence again here. ", 4)); !strings.Contains(why, "repeated 4 times") {
		t.Errorf("unreliable: %q", why)
	}
	if why := fxUnreliable("", strings.Repeat("x", 9000)); why != "" {
		t.Errorf("an empty old page is never too short: %q", why)
	}
	if !gsMentions("Seen by M. Levine.", []string{"m. levine"}) || gsMentions("Levinesque", []string{"Levine"}) ||
		gsMentions("he said", []string{"he"}) || !gsMentions("élan Levine", []string{"Levine"}) {
		t.Error("mentions")
	}
	h := int64(1)
	if p, s, e, ok := fxLocate([]fxPage{{0, "the OBJECT"}, {1, "an  object  here"}}, "object here", &h); !ok || p != 1 || s != 4 || e != 16 {
		t.Errorf("locate: %d %d %d %v", p, s, e, ok)
	}
	if n, err := fxPyInt(" 1_000 "); err != nil || n != 1000 {
		t.Errorf("int: %d %v", n, err)
	}
	if _, err := fxPyInt("abc"); err == nil || err.Error() != "invalid literal for int() with base 10: 'abc'" {
		t.Errorf("int error: %v", err)
	}
}

type fixEnv struct {
	t    *testing.T
	pool *pgxpool.Pool
	ts   *httptest.Server
	ws   string
	ocr  string
}

func (e *fixEnv) post(path string, body any, origin bool) (int, map[string]any) {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", e.ts.URL+path+"?t=tok", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if origin {
		req.Header.Set("Origin", e.ts.URL)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var v map[string]any
	json.Unmarshal(raw, &v)
	if v == nil {
		v = map[string]any{"raw": string(raw)}
	}
	return resp.StatusCode, v
}

func (e *fixEnv) val(q string, args ...any) any {
	var v any
	if err := e.pool.QueryRow(context.Background(), q, args...).Scan(&v); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return v
}

func newFixEnv(t *testing.T) *fixEnv {
	ctx := context.Background()
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/test")
	env := &fixEnv{t: t, ws: t.TempDir()}
	files := t.TempDir()
	os.WriteFile(filepath.Join(files, "r.pdf"), []byte("%PDF-1.4"), 0o644)
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	env.pool = pool
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		answer := env.ocr
		if bytes.Contains(raw, []byte("Sort its numbered names")) {
			answer = `{"keep": [1], "groups": [{"name": "Mike Levine", "type": "person", "ids": [2]}], "drop": []}`
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": answer}}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5}})
	}))
	t.Cleanup(model.Close)
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		img := image.NewRGBA(image.Rect(0, 0, 1700, 2200))
		for i := range img.Pix {
			img.Pix[i] = 200
		}
		img.Set(5, 5, color.Black)
		jpeg.Encode(w, img, nil)
	}))
	t.Cleanup(worker.Close)
	for _, q := range []string{
		"INSERT INTO settings(key, value) VALUES('web_token', 'tok')",
		"INSERT INTO model_aliases(alias, model, api_base) VALUES('small', 'openai/m', '" + model.URL + "/v1'), ('vision', 'openai/v', '" + model.URL + "/v1')",
		`INSERT INTO documents(id, title, source, kind, meta) VALUES(1, 'R', 'mem://1', 'pdf', '{"original_path": "` + files + `/r.pdf"}')`,
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES(1, 0, '1', 'The object hovered over the field.')",
		"INSERT INTO chunks(document_id, idx, content, page_idx) VALUES(1, 0, 'old chunk', 0)",
		"INSERT INTO annotations(id, document_id, page_idx, start_offset, end_offset, quote) VALUES(1, 1, 0, 4, 10, 'object')",
		"INSERT INTO sightings(id, document_id, page_idx, location, lat, lon, quote, quote_located) VALUES(1, 1, 0, 'Exeter', 1.5, 2.5, 'nowhere', false)",
		"INSERT INTO entities(id, name, type, aliases) VALUES(10, 'John Smith', 'person', '{J. Smith,Mike Levine}')",
		"INSERT INTO entities(id, name, type) VALUES(12, 'Exeter', 'place')",
		"INSERT INTO relations(id, src_id, rel, dst_id) VALUES(20, 10, 'saw', 12)",
		"INSERT INTO evidence(relation_id, quote) VALUES(20, 'Mike Levine saw Exeter')",
		"SELECT setval(pg_get_serial_sequence('annotations','id'), 1)",
		"SELECT setval(pg_get_serial_sequence('entities','id'), 12)",
		"SELECT setval(pg_get_serial_sequence('relations','id'), 20)",
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s := New(pool, "Test", "test", worker.URL)
	s.Profile = ProfileInfo{Workspace: env.ws}
	s.SetChat(ChatOptions{Models: fxEmbedFake{}})
	env.ts = httptest.NewServer(s)
	t.Cleanup(env.ts.Close)
	return env
}

func TestFixRoutes(t *testing.T) {
	e := newFixEnv(t)
	// review: a fix keeps the old values and clears the map position; undo puts them back
	code, res := e.post("/review/s/1/act", map[string]any{"action": "fix", "fields": map[string]any{"location": "Exeter, NH", "quote": "OBJECT hovered"}}, false)
	if code != 200 || !reflect.DeepEqual(res["changed"], []any{"location", "quote"}) || !reflect.DeepEqual(res["rerun"], []any{"geocode", "skycheck", "events"}) {
		t.Fatalf("fix: %d %v", code, res)
	}
	if sg := res["sighting"].(map[string]any); sg["quote_located"] != true || sg["lat"] != nil || sg["review"] != "fixed" {
		t.Errorf("fixed sighting: %v", sg)
	}
	if code, res = e.post("/review/s/1/act", map[string]any{"action": "undo"}, false); code != 200 {
		t.Fatalf("undo: %d %v", code, res)
	}
	if sg := res["sighting"].(map[string]any); sg["location"] != "Exeter" || sg["lat"] != 1.5 || sg["review"] != nil || sg["review_prev"] != nil {
		t.Errorf("undone sighting: %v", sg)
	}
	if code, res = e.post("/review/s/1/act", map[string]any{"action": "nope"}, false); code != 400 {
		t.Errorf("bad action: %d %v", code, res)
	}

	// page edit: new chunks with vectors, history kept, the highlight re-anchored; revert undoes it
	code, res = e.post("/doc/1/edit/0", map[string]any{"text": "Then the object hovered over the field again."}, false)
	if code != 200 || res["changed"] != true || res["annotations_moved"] != 1.0 {
		t.Fatalf("edit: %d %v", code, res)
	}
	if n := e.val("SELECT count(*) FROM chunks WHERE document_id=1 AND embedding IS NOT NULL"); n != int64(1) {
		t.Errorf("chunks with vectors: %v", n)
	}
	if v := e.val("SELECT start_offset FROM annotations WHERE id=1"); v != int32(9) {
		t.Errorf("re-anchored: %v", v)
	}
	if v := e.val("SELECT meta->'page_history'->'0'->0->>'replaced_by' FROM documents WHERE id=1"); v != "hand edit (web)" {
		t.Errorf("history: %v", v)
	}
	if code, res = e.post("/doc/1/revert/0", map[string]any{}, false); code != 200 || res["undid"] != "hand edit (web)" {
		t.Errorf("revert: %d %v", code, res)
	}
	if v := e.val("SELECT text FROM doc_pages WHERE document_id=1 AND idx=0"); v != "The object hovered over the field." {
		t.Errorf("reverted text: %v", v)
	}
	if code, res = e.post("/doc/1/revert/0", map[string]any{}, false); code != 409 {
		t.Errorf("nothing to revert: %d %v", code, res)
	}

	// re-read: the worker renders, the model transcribes
	e.ocr = "<think>x</think>The object hovered over the field, said the officer on duty."
	if code, res = e.post("/doc/1/reread/0", map[string]any{}, false); code != 200 || res["method"] != "vision OCR" || res["changed"] != true {
		t.Errorf("reread: %d %v", code, res)
	}
	if n := e.val("SELECT count(*) FROM llm_usage WHERE kind='vision' AND ok"); n != int64(1) {
		t.Errorf("vision usage rows: %v", n)
	}

	// annotations: create (the colour as a tag), a failed embedding, update, delete; the origin is checked
	code, res = e.post("/doc/1/annotations", map[string]any{"page": 0, "quote": "OFFICER on", "note": "who? #police", "colour": "blue"}, true)
	if code != 200 || res["embedded"] != true {
		t.Fatalf("create: %d %v", code, res)
	}
	a := res["annotation"].(map[string]any)
	if a["quote"] != "officer on" || a["colour"] != "blue" || !reflect.DeepEqual(a["tags"], []any{"police"}) || a["kind"] != "note" {
		t.Errorf("created: %v", a)
	}
	aid := int64(a["id"].(float64))
	if code, res = e.post("/doc/1/annotations", map[string]any{"page": 0, "quote": "field", "note": "FAILEMBED"}, true); code != 200 ||
		res["embedded"] != false || res["warning"] == nil {
		t.Errorf("create without embedding: %d %v", code, res)
	}
	if code, _ = e.post("/doc/1/annotations", map[string]any{"page": 0, "quote": "field"}, false); code != 403 {
		t.Errorf("no origin: %d", code)
	}
	path := "/doc/1/annotations/" + jsonNum(aid)
	if code, res = e.post(path, map[string]any{"colour": "yellow"}, true); code != 200 || res["embedded"] != nil {
		t.Errorf("update colour: %d %v", code, res)
	}
	if v := e.val("SELECT array_to_string(tags, ',') FROM annotations WHERE id=$1", aid); v != "police" {
		t.Errorf("tags after colour: %v", v)
	}
	if code, res = e.post(path+"/delete", map[string]any{}, true); code != 200 {
		t.Errorf("delete: %d %v", code, res)
	}

	// graph split: suggest, then apply with a backup
	if code, res = e.post("/graph/entity/10/split/suggest", map[string]any{}, true); code != 200 ||
		!reflect.DeepEqual(res["keep"], []any{"J. Smith"}) || len(res["groups"].([]any)) != 1 {
		t.Fatalf("suggest: %d %v", code, res)
	}
	plan := map[string]any{"groups": res["groups"], "drop": []any{}, "confirm": true}
	if code, res = e.post("/graph/entity/10/split/preview", plan, true); code != 200 {
		t.Fatalf("preview: %d %v", code, res)
	}
	if g := res["groups"].([]any)[0].(map[string]any); g["relations"] != 1.0 || g["joins"] != nil {
		t.Errorf("preview group: %v", g)
	}
	if code, res = e.post("/graph/entity/10/split/apply", plan, true); code != 200 {
		t.Fatalf("apply: %d %v", code, res)
	}
	if r := res["result"].(map[string]any); r["split"] != 1.0 || r["relations_moved"] != 1.0 {
		t.Errorf("apply result: %v", r)
	}
	if v := e.val("SELECT src_id FROM relations WHERE id=20"); v != int32(13) {
		t.Errorf("relation moved to: %v", v)
	}
	f, err := os.Open(res["backup"].(string))
	if err != nil || !strings.HasPrefix(res["backup"].(string), filepath.Join(e.ws, "graph")+"/backup-before-websplit-") {
		t.Fatalf("backup %v: %v", res["backup"], err)
	}
	defer f.Close()
	zr, _ := gzip.NewReader(f)
	var data map[string][]map[string]any
	if err := json.NewDecoder(zr).Decode(&data); err != nil || len(data["entities"]) != 2 || len(data["relations"]) != 1 || len(data["evidence"]) != 1 {
		t.Errorf("backup: %v %v", err, data)
	}
}

func jsonNum(n int64) string { b, _ := json.Marshal(n); return string(b) }

// fxEmbedFake: deterministic embeddings (a FAILEMBED text fails), no reranking.
type fxEmbedFake struct{}

func (fxEmbedFake) Embed(_ context.Context, _ string, texts []string) ([][]float32, error) {
	var out [][]float32
	for _, t := range texts {
		if strings.Contains(t, "FAILEMBED") {
			return nil, fmt.Errorf("embedding service down")
		}
		v := make([]float32, 1024)
		v[0] = float32(float64(len([]rune(t))%100) / 100.0)
		for i := 1; i < len(v); i++ {
			v[i] = 0.25
		}
		out = append(out, v)
	}
	return out, nil
}

func (fxEmbedFake) Rerank(_ context.Context, _, _ string, p []string) ([]float64, error) {
	return make([]float64, len(p)), nil
}
