package web

// Parity of the Go writes of the graph split, the review, the page fixes and the annotations with Python's
// (web_graph.py, web_review.py + sightings.review_sighting, pagefix.py, web_annotations.py). Each side gets its
// own throwaway database, seeded the same; the same requests go to both, in the same order, and the test
// compares every answer (status and JSON) and, after each part, the rows they leave (sightings, pages, chunks,
// document meta, annotations, entities, relations, evidence, llm_usage). Model calls go to a fake
// OpenAI-compatible server that answers from the prompt, and both sides' requests to it are compared too.
// Embeddings are a deterministic fake on both sides (Python: llm._embed patched; Go: ChatOptions.Models).
// Python renders PDF pages itself; Go asks a real worker (dixie.worker_api, started here with HOME in a
// temporary directory so its page cache stays there).
//
// It needs the Python environment, so it only runs with DIXIE_FIX_PARITY=1:
//
//	DIXIE_FIX_PARITY=1 go test ./internal/web -run TestFixParityWithPython -v

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

const fxParityPy = `
import asyncio, os, sys
from pathlib import Path
import dixie.config as config
for k in list(os.environ):
    if k.endswith(("_API_KEY", "_TOKEN")) or k in ("HF_TOKEN", "ANTHROPIC_BASE_URL", "OPENAI_BASE_URL"):
        os.environ.pop(k, None)
config.settings.dixie_fallback_model = ""
config.settings.dixie_rerank_model = ""
config.settings.dixie_embedding_model = "fastembed/parity"
import dixie.llm as L
async def fake_embed(model, texts):
    out = []
    for t in texts:
        if "FAILEMBED" in t:
            raise RuntimeError("embedding service down")
        out.append([(len(t) % 100) / 100.0] + [0.25] * 1023)
    return out
L._embed = fake_embed
from dixie.webui import WebUI
from dixie.profile import Profile
dsn, port, ws = sys.argv[1], int(sys.argv[2]), sys.argv[3]
w = WebUI(dsn, "tok", port=port, title="Test College", profile=Profile(workspace=Path(ws)))
w.start()
print("ready", flush=True)
sys.stdin.read()
w.stop()
`

const fxWorkerPy = `
import sys, uvicorn
from dixie.worker_api import build_app
print("ready", flush=True)
uvicorn.run(build_app(None), host="127.0.0.1", port=int(sys.argv[1]), log_level="error")
`

const fxFilesPy = `
import sys, pymupdf
from PIL import Image
d = sys.argv[1]
doc = pymupdf.open()
for text in ("The object hovered over the field near Exeter.", "Short page."):
    p = doc.new_page(width=612, height=792)
    p.insert_text((72, 72), text, fontsize=14)
doc.save(d + "/report.pdf")
im = Image.new("RGBA", (2400, 1200), (10, 20, 30, 0))
im.save(d + "/photo.png")
Image.new("RGB", (900, 2700), (200, 100, 50)).save(d + "/scan.tif")
open(d + "/notes.txt", "w").write("plain notes")
`

// fxEmbedFake is the Go side of the Python fake_embed above.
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

// fxLLM is the fake model server: vision prompts get the current OCR/description answers, the graph prompt a
// sorting of the numbered names.
type fxLLM struct {
	*httptest.Server
	mu   sync.Mutex
	side string
	ocr  string
	desc string
	fail bool
	reqs map[string][]any
}

var fxNameLine = regexp.MustCompile(`(?m)^(\d+)\. (.*)$`)

func newFxLLM(t *testing.T) *fxLLM {
	f := &fxLLM{reqs: map[string][]any{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		msgs, _ := body["messages"].([]any)
		m0, _ := msgs[0].(map[string]any)
		view := map[string]any{"model": body["model"], "temperature": body["temperature"],
			"max_tokens": body["max_tokens"], "n_messages": len(msgs), "role": m0["role"]}
		answer := ""
		f.mu.Lock()
		fail := f.fail
		switch c := m0["content"].(type) {
		case string:
			view["prompt"] = c
			var keep, drop, levine, collins []any
			for _, m := range fxNameLine.FindAllStringSubmatch(c, -1) {
				n, name := m[1], strings.ToLower(m[2])
				switch {
				case strings.Contains(name, "levine"):
					levine = append(levine, json.Number(n))
				case strings.Contains(name, "collins"):
					collins = append(collins, n) // as a string of digits
				case strings.HasPrefix(name, "the ") || strings.HasPrefix(name, "a "):
					drop = append(drop, json.Number(n))
				default:
					keep = append(keep, m[2]) // by name
				}
			}
			b, _ := json.Marshal(map[string]any{"keep": keep, "drop": drop, "groups": []any{
				map[string]any{"name": "Mike Levine", "type": "person", "ids": levine},
				map[string]any{"name": "Michael Collins", "type": "person", "ids": collins},
				map[string]any{"name": "", "ids": []any{json.Number("999")}}}})
			answer = "<think>sorting</think>\n```json\n" + string(b) + "\n```"
		case []any:
			var parts []any
			for _, p := range c {
				pm := p.(map[string]any)
				if pm["type"] == "text" {
					parts = append(parts, pm["text"])
					if strings.HasPrefix(pm["text"].(string), "Transcribe") {
						answer = f.ocr
					} else {
						answer = f.desc
					}
					continue
				}
				u := pm["image_url"].(map[string]any)["url"].(string)
				mime, data, _ := strings.Cut(strings.TrimPrefix(u, "data:"), ";base64,")
				img, _ := base64.StdEncoding.DecodeString(data)
				cfg, kind, err := image.DecodeConfig(bytes.NewReader(img))
				if err != nil {
					parts = append(parts, "bad image: "+err.Error())
					continue
				}
				// the size is reported, not compared (Go renders at 200 dpi, Python at 220)
				f.reqs[f.side+":sizes"] = append(f.reqs[f.side+":sizes"], fmt.Sprintf("%dx%d", cfg.Width, cfg.Height))
				parts = append(parts, mime+" "+kind)
			}
			view["prompt"] = parts
		}
		f.reqs[f.side] = append(f.reqs[f.side], view)
		f.mu.Unlock()
		if fail {
			w.WriteHeader(400)
			io.WriteString(w, `{"error": {"message": "bad request from the fake"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"id": "x", "object": "chat.completion", "created": 1, "model": "fake",
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": answer}}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120}})
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fxLLM) set(side, ocr, desc string, fail bool) {
	f.mu.Lock()
	f.side, f.ocr, f.desc, f.fail = side, ocr, desc, fail
	f.mu.Unlock()
}

func fxStartPy(t *testing.T, root string, args []string, env []string) {
	cmd := exec.Command(filepath.Join(root, ".venv/bin/python"), args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(append(os.Environ(), "PYTHONPATH="+root), env...)
	cmd.Stderr = os.Stderr
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdin.Close(); cmd.Process.Kill(); cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("python %v: %q %v", args[:1], line, err)
	}
}

func fxWaitHTTP(t *testing.T, u string) {
	for i := 0; i < 100; i++ {
		if resp, err := http.Get(u); err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s is not answering", u)
}

func fxSeed(t *testing.T, ctx context.Context, dsn, files, llmURL string) *pgxpool.Pool {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	meta := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		return strings.ReplaceAll(string(b), "'", "''")
	}
	for _, q := range []string{
		"INSERT INTO settings(key, value) VALUES('web_token', 'tok') ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value",
		"INSERT INTO model_aliases(alias, model, api_base) VALUES('small', 'openai/fake-small', '" + llmURL + "/v1'), " +
			"('vision', 'openai/fake-vision', '" + llmURL + "/v1') ON CONFLICT(alias) DO UPDATE SET model=EXCLUDED.model, api_base=EXCLUDED.api_base",
		"INSERT INTO collections(id, name, slug) VALUES(1, 'PURSUE Release 1', 'pursue')",
		`INSERT INTO documents(id, title, source, collection_id, kind, meta) VALUES
			(1, 'Report A', 'mem://1', 1, 'pdf', '` + meta(map[string]any{"original_path": files + "/report.pdf", "sha256": "parityhash1",
			"page_history": map[string]any{"1": []any{map[string]any{"at": "2026-01-01T00:00:00+00:00", "replaced_by": "glm", "text": "Earlier."}}}}) + `'),
			(2, 'Photo', 'mem://2', NULL, 'image', '` + meta(map[string]any{"original_path": files + "/photo.png"}) + `'),
			(3, 'Notes', 'mem://3', NULL, 'text', '` + meta(map[string]any{"original_path": files + "/notes.txt"}) + `'),
			(4, 'Gone', 'mem://4', NULL, 'pdf', '` + meta(map[string]any{"original_path": files + "/missing.pdf"}) + `'),
			(5, 'Scan', 'mem://5', NULL, 'image', '` + meta(map[string]any{"original_path": files + "/scan.tif"}) + `'),
			(6, 'Old import', 'mem://6', NULL, 'text', '{}')`,
		`INSERT INTO doc_pages(document_id, idx, label, text) VALUES
			(1, 0, '1', 'The object hovered over the field near Exeter.
Two officers   watched it for an hour.'), (1, 1, '2', 'Short page.'),
			(2, 0, '1', 'old image text'), (3, 0, '1', 'plain notes'), (4, 0, '1', 'gone'), (5, 0, '1', 'scan')`,
		`INSERT INTO chunks(id, document_id, idx, content, page_idx) VALUES (1, 1, 0, 'The object hovered', 0),
			(2, 1, 1, 'Short page.', 1), (3, 1, 2, 'extra', 0), (4, 6, 0, 'Chunk one of the old import.', NULL),
			(5, 6, 1, 'Exeter lights in the chunk.', NULL)`,
		`INSERT INTO annotations(id, document_id, page_idx, start_offset, end_offset, quote, note, kind, tags) VALUES
			(1, 1, 0, 4, 18, 'object hovered', '', 'highlight', '{hl-green}'),
			(2, 1, 0, NULL, NULL, '', 'page note', 'note', '{ask,todo}'),
			(3, 1, 0, 0, 3, 'not there', '', 'highlight', '{}'),
			(4, 1, 1, 0, 5, 'Short', 'q?', 'question', '{ask,hl-pink}')`,
		`INSERT INTO sightings(id, document_id, page_idx, date, year, location, region, country, lat, lon, geo_label,
			summary, quote, quote_located, shape) VALUES
			(1, 1, 0, '1965-09-03', 1965, 'Exeter', 'NH', 'US', 42.98, -70.95, 'Exeter, NH', 'Lights', 'Two officers watched it', true, 'disc'),
			(2, 1, 1, NULL, NULL, 'Exeter', NULL, 'US', NULL, NULL, NULL, 'Other', 'not on the page', false, NULL),
			(3, 6, NULL, '1966', 1966, 'Exeter', NULL, 'US', 43.1, -71.2, NULL, 'Old', 'a quote', false, NULL)`,
		`INSERT INTO entities(id, name, type, aliases, description, attrs) VALUES
			(10, 'John Smith', 'person', '{Mike Levine,M. Levine,he,the witness,Michael Collins,"Collins, Michael",J. Smith,a pilot}', 'A witness who saw many things', '{"dropped_aliases": ["him"], "x": 1}'),
			(11, 'Michael Collins', 'person', '{M. Collins}', '', '{}'),
			(12, 'Exeter', 'place', '{}', '', '{}'),
			(13, 'Nobody', 'person', '{}', '', '{}')`,
		`INSERT INTO relations(id, src_id, rel, dst_id) VALUES (20, 10, 'witnessed', 12), (21, 10, 'visited', 12),
			(23, 10, 'witnessed_with', 12), (24, 11, 'witnessed_with', 12), (25, 12, 'home_of', 10)`,
		`INSERT INTO evidence(id, entity_id, relation_id, document_id, page_idx, quote) VALUES
			(30, NULL, 20, 1, 0, 'Mike Levine saw it at Exeter'), (31, NULL, 21, 1, 0, 'John Smith visited Exeter'),
			(32, NULL, 23, 1, 0, 'Michael Collins was at Exeter'), (33, NULL, 24, 1, 0, 'Collins again'),
			(34, NULL, 25, 1, 0, 'Exeter, home of M. Levine'),
			(35, 10, NULL, 1, 0, 'Collins, Michael wrote it'), (36, 10, NULL, 1, 0, 'Smith said so'),
			(37, 10, NULL, 1, 0, 'M. Levine reported'), (38, 10, NULL, 1, 0, '')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, tb := range []string{"documents", "chunks", "annotations", "sightings", "entities", "relations", "evidence", "collections"} {
		if _, err := pool.Exec(ctx, "SELECT setval(pg_get_serial_sequence('"+tb+"','id'), (SELECT max(id) FROM "+tb+"))"); err != nil {
			t.Fatal(err)
		}
	}
	return pool
}

// fxDumps are the rows compared after each part.
var fxDumps = map[string]string{
	"sightings": "SELECT id, document_id, page_idx, date, year, time_of_day, location, region, country, lat, lon, geo_label, " +
		"geo_precision, geo_source, summary, quote, quote_located, shape, outcome, explanation, review, reviewed_at IS NOT NULL AS reviewed, review_prev FROM sightings",
	"doc_pages": "SELECT document_id * 1000 + idx AS id, label, text FROM doc_pages",
	"chunks":    "SELECT id, document_id, idx, content, page_idx, embedding::text AS embedding FROM chunks",
	"documents": "SELECT id, meta, updated_at > created_at + interval '1 second' AS touched FROM documents",
	"annotations": "SELECT id, document_id, page_idx, start_offset, end_offset, quote, note, kind, tags, created_by, " +
		"embedding::text AS embedding, updated_at > created_at AS updated FROM annotations",
	"entities":  "SELECT id, name, type, aliases, description, attrs, created_by FROM entities",
	"relations": "SELECT id, src_id, rel, dst_id FROM relations",
	"evidence":  "SELECT id, entity_id, relation_id, quote FROM evidence",
	"llm_usage": "SELECT row_number() OVER (ORDER BY id) AS id, model, kind, ok, prompt_tokens, completion_tokens, estimated FROM llm_usage WHERE kind <> 'embed'",
}

var fxStampRe = regexp.MustCompile(`websplit-\d{8}-\d{6}`)

var fxTimeRe = regexp.MustCompile(`\d{4}-\d\d-\d\d[ T]\d\d:\d\d:\d\d(\.\d+)?(\+00:00|\+00)?`)

func fxDump(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table string) any {
	var raw string
	q := "SELECT coalesce(json_agg(x ORDER BY x.id), '[]')::text FROM (" + fxDumps[table] + ") x"
	if err := pool.QueryRow(ctx, q).Scan(&raw); err != nil {
		t.Fatalf("%s: %v", table, err)
	}
	var v any
	json.Unmarshal([]byte(fxTimeRe.ReplaceAllString(raw, "<time>")), &v)
	return v
}

type fxSide struct {
	name, base, ws string
	pool           *pgxpool.Pool
}

func (s fxSide) post(t *testing.T, path string, body any, ctype, origin string) (int, any, string) {
	var rd io.Reader
	switch b := body.(type) {
	case string:
		rd = strings.NewReader(b)
	default:
		js, _ := json.Marshal(b)
		rd = bytes.NewReader(js)
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	req, _ := http.NewRequest("POST", s.base+path+sep+"t=tok", rd)
	req.Close = true // uvicorn drops the connection after a 500
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if origin == "self" {
		req.Header.Set("Origin", s.base)
	} else if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	text := strings.ReplaceAll(string(raw), s.ws, "<ws>")
	text = fxTimeRe.ReplaceAllString(text, "<time>")
	text = fxStampRe.ReplaceAllString(text, "websplit-<stamp>") // the backup's local time, to the second
	var v any
	if json.Unmarshal([]byte(text), &v) != nil {
		v = text
	}
	return resp.StatusCode, v, string(raw)
}

func TestFixParityWithPython(t *testing.T) {
	if os.Getenv("DIXIE_FIX_PARITY") == "" {
		t.Skip("set DIXIE_FIX_PARITY=1 to compare with Python's writes (needs ~/dixie/.venv)")
	}
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/parity")
	t.Setenv("DIXIE_CHUNK_SIZE", "40") // small chunks, so the page texts here make several
	t.Setenv("DIXIE_CHUNK_OVERLAP", "10")
	root, _ := filepath.Abs("../..")
	ctx := context.Background()
	files := t.TempDir()
	cmd := exec.Command(filepath.Join(root, ".venv/bin/python"), "-c", fxFilesPy, files)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make files: %v %s", err, out)
	}
	llm := newFxLLM(t)
	pyPool := fxSeed(t, ctx, testdb.New(t), files, llm.URL)
	goPool := fxSeed(t, ctx, testdb.New(t), files, llm.URL)
	pyDSN := pyPool.Config().ConnString()

	pyWS, goWS := t.TempDir(), t.TempDir()
	pyPort, wkPort := freePort(t), freePort(t)
	fxStartPy(t, root, []string{"-c", fxParityPy, pyDSN, fmt.Sprint(pyPort), pyWS},
		[]string{"DIXIE_CHUNK_SIZE=40", "DIXIE_CHUNK_OVERLAP=10"})
	fxStartPy(t, root, []string{"-c", fxWorkerPy, fmt.Sprint(wkPort)}, []string{"HOME=" + t.TempDir()})
	wkURL := fmt.Sprintf("http://127.0.0.1:%d", wkPort)
	fxWaitHTTP(t, wkURL+"/health")
	t.Setenv("DIXIE_WORKER_TOKEN", "") // the worker here runs without one

	gs := New(goPool, "Test College", nil, "test", wkURL) // no Python behind it
	gs.Profile = ProfileInfo{Conversation: "console", Workspace: goWS}
	gs.SetChat(ChatOptions{Models: fxEmbedFake{}})
	gts := httptest.NewServer(gs)
	t.Cleanup(gts.Close)
	sides := []fxSide{{"python", fmt.Sprintf("http://127.0.0.1:%d", pyPort), pyWS, pyPool}, {"go", gts.URL, goWS, goPool}}

	type req struct {
		path   string
		body   any
		ctype  string // "" = application/json
		origin string // "" = self, "-" = none
		ocr    string
		desc   string
		fail   bool
		note   string // a known difference in the answer's text (status and shape still compared)
	}
	J := "application/json"
	longOCR := "THE OBJECT hovered over the field near Exeter.\nTwo officers watched it for an hour, then it left."
	parts := []struct {
		name string
		reqs []req
	}{
		{"review", []req{
			{path: "/review/s/1/act", body: map[string]any{"action": "ok"}},
			{path: "/review/s/2/act", body: map[string]any{"action": "drop"}},
			{path: "/review/s/2/act", body: map[string]any{"action": "reopen"}},
			{path: "/review/s/1/act", body: map[string]any{"action": "fix", "fields": map[string]any{
				"date": " 3 September 1965 ", "location": "Exeter, New Hampshire", "quote": "object  HOVERED over",
				"shape": "", "bogus": "x", "summary": nil}}},
			{path: "/review/s/1/act", body: map[string]any{"action": "fix", "fields": map[string]any{"location": "Exeter, New Hampshire"}}},
			{path: "/review/s/3/act", body: map[string]any{"action": "fix", "fields": map[string]any{"quote": "Exeter lights", "page_idx": "0", "year": 1966.0}}},
			{path: "/review/s/2/act", body: map[string]any{"action": "fix", "fields": map[string]any{"page_idx": 0, "time_of_day": "night"}}},
			{path: "/review/s/2/act", body: map[string]any{"action": "fix", "fields": map[string]any{"region": "NH"}}},
			{path: "/review/s/2/act", body: map[string]any{"action": "undo"}},
			{path: "/review/s/1/act", body: map[string]any{"action": "undo"}},
			{path: "/review/s/1/act", body: map[string]any{"action": "undo"}},
			{path: "/review/s/1/act", body: map[string]any{"action": "fix", "fields": map[string]any{"year": "abc"}}},
			{path: "/review/s/1/act", body: map[string]any{"action": "fix", "fields": map[string]any{"year": []any{1}}}},
			{path: "/review/s/1/act", body: map[string]any{"action": "maybe"}},
			{path: "/review/s/1/act", body: map[string]any{}},
			{path: "/review/s/999/act", body: map[string]any{"action": "ok"}},
			{path: "/review/s/1/act", body: "not json", ctype: J},
			{path: "/review/s/1/act", body: map[string]any{"action": "ok"}, ctype: "text/plain"},
			{path: "/review/s/1/act", body: []any{1}, ctype: J},
		}},
		{"pages", []req{
			{path: "/doc/1/edit/0", body: map[string]any{"text": "  The object hovered over the field near Exeter.\n\nTwo officers watched it for an hour, then it flew off to the south.  "}},
			{path: "/doc/1/edit/0", body: map[string]any{"text": "The object hovered over the field near Exeter.\n\nTwo officers watched it for an hour, then it flew off to the south."}},
			{path: "/doc/1/edit/0", body: map[string]any{"text": "   "}},
			{path: "/doc/1/edit/0", body: map[string]any{"text": 5}},
			{path: "/doc/1/edit/9", body: map[string]any{"text": "x"}},
			{path: "/doc/99/edit/0", body: map[string]any{"text": "x"}},
			{path: "/doc/1/edit/0", body: map[string]any{"text": "x"}, ctype: "text/plain"},
			{path: "/doc/1/edit/1", body: map[string]any{"text": "FAILEMBED short page"}, note: "a failed embedding is Starlette's 500 page on both"},
			{path: "/doc/1/revert/0", body: map[string]any{}},
			{path: "/doc/1/revert/0", body: map[string]any{}},
			{path: "/doc/1/revert/1", body: map[string]any{}},
			{path: "/doc/1/revert/1", body: map[string]any{}},
			{path: "/doc/1/reread/0", body: map[string]any{}, ocr: longOCR},
			{path: "/doc/1/reread/0", body: map[string]any{}, ocr: longOCR},
			{path: "/doc/1/reread/1", body: map[string]any{}, ocr: "Short", desc: "TEXT: none\nDESCRIPTION: a blank page"},
			{path: "/doc/1/reread/1", body: map[string]any{}, ocr: "", desc: "<think>hm</think>  "},
			{path: "/doc/1/reread/0", body: map[string]any{}, ocr: strings.Repeat("It was a bright light in the sky. ", 5)},
			{path: "/doc/1/reread/0", body: map[string]any{}, ocr: "x " + strings.Repeat("abcdefghij", 700)},
			{path: "/doc/1/reread/7", body: map[string]any{}, ocr: "x"},
			{path: "/doc/2/reread/0", body: map[string]any{}, desc: "TEXT: none\nDESCRIPTION: a dark photo"},
			{path: "/doc/5/reread/0", body: map[string]any{}, desc: "TEXT: none\nDESCRIPTION: an orange scan"},
			{path: "/doc/3/reread/0", body: map[string]any{}},
			{path: "/doc/4/reread/0", body: map[string]any{}},
			{path: "/doc/6/reread/0", body: map[string]any{}},
			{path: "/doc/1/reread/0", body: map[string]any{}, fail: true, note: "a failed model call is Starlette's 500 page on both"},
		}},
		{"annotations", []req{
			{path: "/doc/1/annotations", body: map[string]any{"page": 0, "quote": "field near", "start": 26, "end": 36, "note": "", "colour": "yellow"}},
			{path: "/doc/1/annotations", body: map[string]any{"page": "0", "quote": "field near", "start": 1, "end": 2}},
			{path: "/doc/1/annotations", body: map[string]any{"page": 0, "quote": "OBJECT   hovered", "note": "Seen by  two #police #night-sky  officers\n  more  ", "colour": "green", "tags": []any{"Extra Tag", " ", 7}}},
			{path: "/doc/1/annotations", body: map[string]any{"page": 0, "quote": "nowhere on the page"}},
			{path: "/doc/1/annotations", body: map[string]any{"page": 0, "quote": "", "note": "#onlytags"}},
			{path: "/doc/1/annotations", body: map[string]any{"page": 0, "quote": "  ", "note": "whole page #p"}},
			{path: "/doc/1/annotations", body: map[string]any{"page": 0, "quote": "field", "colour": "red"}},
			{path: "/doc/1/annotations", body: map[string]any{"quote": "field"}},
			{path: "/doc/1/annotations", body: map[string]any{"page": 9, "quote": "field"}},
			{path: "/doc/1/annotations", body: map[string]any{"page": 0, "quote": "field", "note": "FAILEMBED"}},
			{path: "/doc/1/annotations", body: map[string]any{"page": 0, "quote": "field"}, origin: "-"},
			{path: "/doc/1/annotations", body: map[string]any{"page": 0, "quote": "field"}, origin: "http://evil.example"},
			{path: "/doc/1/annotations/1", body: map[string]any{"note": "now a note #new", "tags": []any{"more"}}},
			{path: "/doc/1/annotations/1", body: map[string]any{"colour": "pink"}},
			{path: "/doc/1/annotations/1", body: map[string]any{"colour": "red"}},
			{path: "/doc/1/annotations/2", body: map[string]any{"note": ""}},
			{path: "/doc/1/annotations/2", body: map[string]any{"tags": []any{"x"}}},
			{path: "/doc/1/annotations/4", body: map[string]any{"note": "answered"}},
			{path: "/doc/1/annotations/4", body: map[string]any{"note": "FAILEMBED"}},
			{path: "/doc/2/annotations/1", body: map[string]any{"note": "wrong doc"}},
			{path: "/doc/1/annotations/3/delete", body: map[string]any{}},
			{path: "/doc/1/annotations/3/delete", body: map[string]any{}},
			{path: "/doc/1/annotations/1/delete", body: map[string]any{}, origin: "-"},
		}},
		{"graph", []req{
			{path: "/graph/entity/10/split/suggest", body: map[string]any{}},
			{path: "/graph/entity/13/split/suggest", body: map[string]any{}},
			{path: "/graph/entity/10/split/suggest", body: map[string]any{}, fail: true, note: "the provider error's class name and text"},
			{path: "/graph/entity/999/split/suggest", body: map[string]any{}},
			{path: "/graph/entity/10/split/suggest", body: map[string]any{}, origin: "-"},
			{path: "/graph/entity/10/split/suggest", body: map[string]any{}, ctype: "text/plain"},
			{path: "/graph/entity/10/split/suggest", body: "{bad", ctype: J},
			{path: "/graph/entity/10/split/preview", body: map[string]any{"groups": []any{
				map[string]any{"name": " Mike   Levine ", "type": " Person ", "aliases": []any{"mike levine", "M. Levine"}},
				map[string]any{"name": "Michael Collins", "aliases": []any{"Michael Collins", "Collins, Michael"}},
				map[string]any{"name": "", "aliases": []any{}}}, "drop": []any{"he", "the witness"}}},
			{path: "/graph/entity/10/split/preview", body: map[string]any{"groups": []any{map[string]any{"name": "X", "aliases": []any{"nope"}}}}},
			{path: "/graph/entity/10/split/preview", body: map[string]any{"groups": []any{map[string]any{"name": "", "aliases": []any{"he"}}}}},
			{path: "/graph/entity/10/split/preview", body: map[string]any{"groups": []any{map[string]any{"name": "john smith", "aliases": []any{"he"}}}}},
			{path: "/graph/entity/10/split/preview", body: map[string]any{"drop": []any{"he", "HE"}}},
			{path: "/graph/entity/10/split/apply", body: map[string]any{"drop": []any{"he"}}},
			{path: "/graph/entity/10/split/apply", body: map[string]any{"confirm": true}},
			{path: "/graph/entity/10/split/apply", body: map[string]any{"confirm": true, "groups": []any{
				map[string]any{"name": "Mike Levine", "type": "person", "aliases": []any{"Mike Levine", "M. Levine"}},
				map[string]any{"name": "Michael Collins", "type": "person", "aliases": []any{"Michael Collins", "Collins, Michael"}},
				map[string]any{"name": "Exeter", "type": "place", "aliases": []any{"J. Smith"}}},
				"drop": []any{"he", "the witness"}}},
			{path: "/graph/entity/10/split/preview", body: map[string]any{"drop": []any{"a pilot"}}},
		}},
	}
	for _, part := range parts {
		for i, rq := range part.reqs {
			var got [2][3]any
			for k, sd := range sides {
				llm.set(sd.name, rq.ocr, rq.desc, rq.fail)
				ct := rq.ctype
				if ct == "" {
					ct = J
				}
				origin := "self"
				if rq.origin == "-" {
					origin = ""
				} else if rq.origin != "" {
					origin = rq.origin
				}
				code, v, raw := sd.post(t, rq.path, rq.body, ct, origin)
				got[k] = [3]any{code, v, raw}
			}
			label := fmt.Sprintf("%s #%d %s %v", part.name, i, rq.path, rq.body)
			if got[0][0] != got[1][0] {
				t.Errorf("%s: status python %v, go %v\n  python: %.300s\n  go:     %.300s", label, got[0][0], got[1][0], got[0][2], got[1][2])
				continue
			}
			if rq.note != "" {
				t.Logf("%s: %d (known difference: %s)\n  python: %.200s\n  go:     %.200s", label, got[0][0], rq.note, got[0][2], got[1][2])
				continue
			}
			if chDiff(t, label, got[0][1], got[1][1]) {
				t.Logf("%s: same (%v) %.600s", label, got[0][0], got[0][2])
			}
		}
		for table := range fxDumps {
			chDiff(t, part.name+": rows of "+table, fxDump(t, ctx, pyPool, table), fxDump(t, ctx, goPool, table))
		}
		llm.mu.Lock()
		chDiff(t, part.name+": model requests", llm.reqs["python"], llm.reqs["go"])
		t.Logf("%s: image sizes sent: python %v, go %v", part.name, llm.reqs["python:sizes"], llm.reqs["go:sizes"])
		llm.reqs = map[string][]any{}
		llm.mu.Unlock()
	}
	// the backups taken before the split: same tables, same rows
	var counts [2]map[string]int
	for k, sd := range sides {
		matches, _ := filepath.Glob(filepath.Join(sd.ws, "graph", "backup-before-websplit-*.json.gz"))
		if len(matches) != 1 {
			t.Fatalf("%s: backups %v", sd.name, matches)
		}
		f, _ := os.Open(matches[0])
		zr, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		var data map[string][]map[string]any
		if err := json.NewDecoder(zr).Decode(&data); err != nil {
			t.Fatalf("%s backup: %v", sd.name, err)
		}
		f.Close()
		counts[k] = map[string]int{}
		for tb, rows := range data {
			counts[k][tb] = len(rows)
		}
	}
	chDiff(t, "backup row counts", counts[0], counts[1])
	t.Logf("backup rows: %v", counts[1])
	// each side's backup restored by Python's backup.restore_graph gives back the same graph
	for _, sd := range sides {
		matches, _ := filepath.Glob(filepath.Join(sd.ws, "graph", "backup-before-websplit-*.json.gz"))
		cmd := exec.Command(filepath.Join(root, ".venv/bin/python"), "-c", fxRestorePy, sd.pool.Config().ConnString(), sd.ws, matches[0])
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "PYTHONPATH="+root)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: restore: %v %s", sd.name, err, out)
		}
	}
	for _, table := range []string{"entities", "relations", "evidence"} {
		chDiff(t, "restored "+table, fxDump(t, ctx, pyPool, table), fxDump(t, ctx, goPool, table))
	}
	if n := fxDump(t, ctx, goPool, "entities").([]any); len(n) != 4 {
		t.Errorf("restored entities: %d, want the 4 from before the split", len(n))
	}
}

const fxRestorePy = `
import asyncio, sys
from pathlib import Path
from dixie.db import Database
from dixie.repo import Repo
from dixie import backup
async def main():
    db = Database(sys.argv[1])
    await db.connect()
    print(await backup.restore_graph(Repo(db), Path(sys.argv[2]), Path(sys.argv[3])))
    await db.close()
asyncio.run(main())
`
