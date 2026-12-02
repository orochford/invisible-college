package clijobs

// Parity of the import pipeline (import, --graph, OCR local and hosted, vision, transcription, chunking and
// embedding) and of what runs after it (process: graph, sightings, places, sky checks, families, events) between
// the Python CLI and Go, on throwaway databases. Real library files are imported through symlinks (no copies of
// large media), read-only; models are canned (the fake model server for Go, litellm replaced for Python), the
// embedder and local OCR are a fake worker (Python's local OCR is replaced by the same canned text), and the
// transcript is canned (whisper.cpp and faster-whisper differ by design).
//
// DIXIE_IMPORT_FILES=a,b,c picks other files; the default set needs the library at ~/dixie-workspace.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dixie/internal/asr"
	"dixie/internal/llm"
)

// fakeWorker is the worker's /embed (a vector from the text's hash, 1024 dims) and /ocr (canned text, one per
// call in order).
type fakeWorker struct {
	srv   *httptest.Server
	mu    sync.Mutex
	ocrN  int
	embed int
}

func fakeVector(text string) []float32 {
	h := sha256.Sum256([]byte(text))
	v := make([]float32, 1024)
	var norm float64
	for i := range v {
		x := binary.LittleEndian.Uint32(append(h[(i*4)%32:], h[:4]...)[:4]) ^ uint32(i*2654435761)
		v[i] = float32(int32(x%2001)-1000) / 1000
		norm += float64(v[i]) * float64(v[i])
	}
	for i := range v {
		v[i] = float32(math.Round(float64(v[i])/math.Sqrt(norm)*1e4) / 1e4)
	}
	return v
}

// cannedOCR is the n-th page's OCR text (n from 1).
func cannedOCR(n int) string {
	return fmt.Sprintf("MEMORANDUM FOR THE RECORD %d\nSUBJECT: Unidentified flying objects observed over Budapest\n"+
		"On 12 May 1962 two witnesses saw a bright disc hover over the river for ten minutes before it climbed away.", n)
}

func newFakeWorker(t *testing.T) *fakeWorker {
	f := &fakeWorker{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/embed":
			var body struct {
				Model string   `json:"model"`
				Texts []string `json:"texts"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			vs := make([][]float32, len(body.Texts))
			for i, s := range body.Texts {
				vs[i] = fakeVector(s)
			}
			f.mu.Lock()
			f.embed += len(body.Texts)
			f.mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"model": body.Model, "dim": 1024, "vectors": vs})
		case "/ocr":
			f.mu.Lock()
			f.ocrN++
			n := f.ocrN
			f.mu.Unlock()
			json.NewEncoder(w).Encode(map[string]any{"text": cannedOCR(n)})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// pyImportFakes replaces Python's local OCR and Whisper with the same canned answers (after pyGuard and the fake
// model).
func pyImportFakes(segments [][2]any) string {
	js, _ := json.Marshal(segments)
	return fmt.Sprintf(`
from dixie import media as _media
_ocr_n = [0]
def _fake_ocr(data):
    _ocr_n[0] += 1
    n = _ocr_n[0]
    return ("MEMORANDUM FOR THE RECORD %%d\nSUBJECT: Unidentified flying objects observed over Budapest\n"
            "On 12 May 1962 two witnesses saw a bright disc hover over the river for ten minutes before it climbed away." %% n)
_media.ocr_image_bytes = _fake_ocr
_SEGS = [tuple(s) for s in _json.loads(%q)]
# transcribe_local's own junk filter, kept (the Go side filters whisper.cpp's segments the same way)
_media.transcribe_local = lambda pcm, size: [s for s in _SEGS if s[1].lower() not in _media.WHISPER_JUNK]
`, string(js))
}

var cannedSegments = [][2]any{{1.5, "This is the pilot, we have a contact at two o'clock."}, {12.25, "It is not moving, no wings."},
	{20.0, "Thank you."}}

func asrCanned(ctx context.Context, pcm []byte) ([]asr.Segment, error) {
	var out []asr.Segment
	for _, s := range cannedSegments {
		out = append(out, asr.Segment{Start: s[0].(float64), Text: s[1].(string)})
	}
	return out, nil
}

func frameReply() string {
	var b strings.Builder
	for s := 1; s < 60; s += 2 {
		fmt.Fprintf(&b, "%s: a small bright object near the centre, readout %d\n", fmtTime(float64(s)), 1000+s)
	}
	return b.String()
}

func importReplies() []canned {
	return []canned{
		{Needle: "Transcribe all text in this scanned page", Reply: cannedOCR(0) + "\n(hosted)"},
		{Needle: "You are cataloguing an image", Reply: "<think>look</think>TEXT: none\nDESCRIPTION: A grey photo of " +
			"atmospheric wakes behind an aircraft, taken from above."},
		{Needle: "Frames from a video", Reply: frameReply()},
		{Needle: "Extract a knowledge graph", Reply: "```json\n" + `{"entities": [{"name": "Budapest", "type": "place",
			"aliases": ["Budapest, Hungary"], "description": "capital of Hungary"}, {"name": "Central  Intelligence Agency",
			"type": "org", "aliases": ["CIA"]}, {"name": "1.4(c)", "type": "concept"}, {"name": "bright disc", "type": "thing"}],
			"relations": [{"src": "bright disc", "rel": "located in", "dst": "Budapest", "date_from": "1962-05-12",
			"quote": "a bright   disc hover over the river"}, {"src": "CIA", "rel": "investigated", "dst": "bright disc",
			"quote": "not in the text at all"}, {"src": "Walter Elder", "rel": "works_for", "dst": "CIA", "date_from": null}]}` + "\n```"},
		{Needle: "You are building a database of UAP/UFO sightings", Reply: `{"sightings": [{"case_ref": null, "date": "1962-05-12",
			"time_of_day": "night", "location": null, "region": null, "country": null, "duration": "ten minutes",
			"object_count": 1, "shape": "disc", "color": ["bright", "white"], "witnesses": "two witnesses",
			"witness_kind": "civilian", "sensors": "eyes and radar", "behavior": "hovered, climbed away",
			"outcome": "Unresolved.", "explanation": "N/A", "summary": "Two witnesses saw a bright disc.", "page": "1",
			"quote": "two witnesses saw a bright disc hover over the river for ten minutes"},
			{"date": "1962-05-12", "summary": "Same disc again", "sensors": ["photo"], "case_ref": null,
			"quote": "two witnesses saw a bright disk hovering over the river for 10 minutes before it climbed"},
			{"summary": null, "location": null, "date": null}]}`},
	}
}

func defaultImportFiles() []string {
	ws := filepath.Join(os.Getenv("HOME"), "dixie-workspace")
	return []string{
		ws + "/collections/aaro-imagery/Case_Resolution_of_Eglin_UAP_2_508_.pdf",
		ws + "/collections/pursue-releases/release_03_documents/CIA-UAP-010_REPORT_ON_CONVERSATIONS_WITH_SOVIET_SCIENTISTS_ON_SUBJECT_OF_UNIDENTIFIED_FLYING_OBJECTS_IS_THE_USSR.pdf",
		ws + "/collections/ufo-experience-fetch/The UFO Experience - J. Allen Hynek.epub",
		ws + "/collections/aaro-imagery/DOD_108981629.mp4",
		ws + "/collections/aaro-imagery/Atmospheric_Wakes_Image.jpg",
		ws + "/catalogs/refcounts/CHRG-118shrg60390.htm",
	}
}

// importDrop makes a folder of symlinks to the files (with a subfolder, for folder tags, and an unsupported file).
func importDrop(t *testing.T, files []string) string {
	dir := filepath.Join(t.TempDir(), "drop")
	os.MkdirAll(filepath.Join(dir, "scans"), 0o755)
	for i, f := range files {
		if _, err := os.Stat(f); err != nil {
			t.Skipf("library file missing: %s", f)
		}
		into := dir
		if i == 1 {
			into = filepath.Join(dir, "scans")
		}
		if err := os.Symlink(f, filepath.Join(into, filepath.Base(f))); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, "old.doc"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(dir, ".hidden.txt"), []byte("hidden"), 0o644)
	return dir
}

func importFFmpeg(t *testing.T) string {
	if p := os.Getenv("DIXIE_FFMPEG"); p != "" {
		return p
	}
	out, err := exec.Command(venvPython(t), "-I", "-c", "import imageio_ffmpeg; print(imageio_ffmpeg.get_ffmpeg_exe())").Output()
	if err != nil {
		t.Skip("no ffmpeg")
	}
	return strings.TrimSpace(string(out))
}

// runPyImport runs a command line in Python with the fakes and the worker; it returns stdout.
func runPyImport(t *testing.T, d *tdb, replies []canned, worker string, argv ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	code := pyFakeModel(replies) + pyImportFakes(cannedSegments) + pyCLI(argv...)
	cmd := pyCmd(ctx, t, d, code)
	cmd.Env = append(cmd.Env, "DIXIE_WORKER_URL="+worker, "DIXIE_EMBEDDING_MODEL=fastembed/BAAI/bge-m3",
		"DIXIE_ASR_MODEL=faster-whisper/small", "DIXIE_CHUNK_SIZE=1200", "DIXIE_CHUNK_OVERLAP=150")
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python %v: %v\n%s\n%s", argv, err, out.String(), errb.String())
	}
	if errb.Len() > 0 {
		t.Logf("python stderr: %s", Trunc(errb.String(), 2000))
	}
	return out.String()
}

// redirect sends calls for raw model strings (process asks huggingface/baseten/... directly) to the fake.
type redirect struct {
	inner Completer
	base  string
}

func (r redirect) Complete(ctx context.Context, ref llm.ModelRef, m []llm.Message, o llm.Options) (llm.Result, error) {
	if ref.APIBase == "" {
		ref = llm.ModelRef{Model: "openai/fake-raw", APIBase: r.base}
	}
	return r.inner.Complete(ctx, ref, m, o)
}

func importEnv(t *testing.T, d *tdb, fm *fakeModel, fw *fakeWorker, lines *[]string) *Env {
	env := fm.env(d, lines)
	env.WorkerURL = fw.srv.URL
	env.ASR = asrCanned
	env.LLM = redirect{env.LLM, fm.srv.URL + "/v1"}
	return env
}

var (
	minRe    = regexp.MustCompile(`\d+\.\d min`)
	secRe    = regexp.MustCompile(`"seconds": [\d.]+`)
	importTS = regexp.MustCompile(`\d{8}-\d{6}\.jsonl`)
)

// ocrProgressRe matches the OCR progress lines, which Go words differently from Python (it counts the pages to
// check, not the whole document); the parity tests compare everything else.
var ocrProgressRe = regexp.MustCompile(`(?m)^.*(: OCR page \d+/\d+|pages have little or no text and may be scans; checking them|by OCR \(\d+ of \d+ pages to check\)|computing search vectors: passages \d+ to \d+ of \d+)\n`)

func normImport(s string, d *tdb) string {
	s = ocrProgressRe.ReplaceAllString(s, "")
	s = pyImportWording(s)
	s = strings.ReplaceAll(s, d.WS, "<ws>")
	s = minRe.ReplaceAllString(s, "N min")
	s = secRe.ReplaceAllString(s, `"seconds": N`)
	return importTS.ReplaceAllString(s, "STAMP.jsonl")
}

var (
	// a status line, alone on its line or inside a JSON string (a job's kept log)
	pyStatusRe = regexp.MustCompile(`(\[\d+/\d+\] [^"\n]*?: imported as doc \d+), (\d+) page\(s\)(?:; ([^"\n]*?))?((?:; graph [^"\n]*)?)(["\n]|$)`)
	pyLogRe    = regexp.MustCompile(`(?m)^(\{.*"status": "imported", .*"pages": (\d+), .*"message": ")(.*?)(", "graph": .*)$`)
	pyOCRRe    = regexp.MustCompile(`OCR (\d+) page\(s\)`)
	goMsgRe    = regexp.MustCompile(`^\d+ pages?\b`)
)

// pyImportWording turns the Python importer's wording into the Go importer's, which says the total page count
// ("imported as doc 3; 214 pages, OCR on 2 of 214"). Go's own output is left as it is.
func pyImportWording(s string) string {
	msg := func(pages, m string) string {
		n, _ := strconv.Atoi(pages)
		out := pagesText(n)
		if m != "" {
			out += ", " + pyOCRRe.ReplaceAllString(m, "OCR on $1 of "+pages)
		}
		return out
	}
	s = pyStatusRe.ReplaceAllStringFunc(s, func(l string) string {
		g := pyStatusRe.FindStringSubmatch(l)
		rest := g[3]
		if strings.HasPrefix(rest, "graph ") { // no message: the "; graph" part was taken as one
			return g[1] + "; " + msg(g[2], "") + "; " + rest + g[4] + g[5]
		}
		return g[1] + "; " + msg(g[2], rest) + g[4] + g[5]
	})
	return pyLogRe.ReplaceAllStringFunc(s, func(l string) string {
		g := pyLogRe.FindStringSubmatch(l)
		if goMsgRe.MatchString(g[3]) {
			return l
		}
		return g[1] + msg(g[2], g[3]) + g[4]
	})
}

func importLog(t *testing.T, d *tdb) string {
	logs, _ := filepath.Glob(filepath.Join(d.WS, "imports", "*.jsonl"))
	out := ""
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		out += normImport(string(b), d)
	}
	return out
}

func compareLibrary(t *testing.T, py, gd *tdb) {
	t.Helper()
	norm := func(d *tdb, rs []map[string]any) []map[string]any {
		for _, r := range rs {
			for k, v := range r {
				if s, ok := v.(string); ok {
					r[k] = strings.ReplaceAll(s, d.WS, "<ws>")
				}
				if m, ok := v.(map[string]any); ok {
					delete(m, "imported_at")
					if g, ok := m["graph"].(map[string]any); ok {
						delete(g, "at")
					}
					if s, ok := m["sightings"].(map[string]any); ok {
						delete(s, "at")
					}
					b, _ := json.Marshal(m)
					r[k] = strings.ReplaceAll(string(b), d.WS, "<ws>")
				}
			}
		}
		return rs
	}
	src := func(r map[string]any) string { return fmt.Sprint(r["source"], "#", r["idx"]) }
	// PDF text layers: PDFium (internal/pdf) and MuPDF space words differently in places (MuPDF writes two
	// spaces in some wide gaps, PDFium one; line breaks inside a line of OCR'd text layers). Those pages and
	// their chunks are compared with whitespace squeezed; exact differences are counted in the log.
	loose := func(d *tdb, rs []map[string]any, col string) []map[string]any {
		for _, r := range rs {
			if r["textlayer"] == true {
				if s, ok := r[col].(string); ok {
					r[col] = strings.Join(strings.Fields(s), " ")
				}
				if col == "content" { // chunk starts shift with the spacing: checked by chunkCrossCheck instead
					r[col] = "(text layer)"
				}
				delete(r, "vec")
			}
			delete(r, "textlayer")
		}
		return rs
	}
	const textLayer = `(d.kind = 'pdf' AND NOT coalesce(d.meta->'ocr_pages', '[]'::jsonb) @> to_jsonb(p.idx + 1)) AS textlayer`
	q := `SELECT d.source, d.title, d.tags, d.created_by, d.kind, d.author, d.published, d.url, d.meta, c.name AS coll
		FROM documents d LEFT JOIN collections c ON c.id=d.collection_id`
	sameRows(t, "documents", norm(py, rows(t, py, q)), norm(gd, rows(t, gd, q)), src)
	q = "SELECT d.source, p.idx, p.label, p.text, " + textLayer + " FROM doc_pages p JOIN documents d ON d.id=p.document_id"
	pp, gp := rows(t, py, q), rows(t, gd, q)
	exact := 0
	for i := range pp {
		if i < len(gp) && pp[i]["textlayer"] == true && fmt.Sprint(pp[i]) != fmt.Sprint(gp[i]) {
			exact++
		}
	}
	t.Logf("PDF text-layer pages differing only in whitespace: %d", exact)
	sameRows(t, "doc_pages", loose(py, pp, "text"), loose(gd, gp, "text"), src)
	q = "SELECT d.source, ch.idx, ch.content, ch.page_idx, md5(ch.embedding::text) AS vec, " + textLayer +
		" FROM chunks ch JOIN documents d ON d.id=ch.document_id LEFT JOIN doc_pages p ON p.document_id=d.id AND p.idx=ch.page_idx"
	sameRows(t, "chunks", loose(py, rows(t, py, q), "content"), loose(gd, rows(t, gd, q), "content"), src)
	chunkCrossCheck(t, py)
	chunkCrossCheck(t, gd)
	q = "SELECT name, type, aliases, description, created_by FROM entities"
	sameRows(t, "entities", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["name"], r["type"]) })
	q = `SELECT s.name AS src, r.rel, t.name AS dst, r.date_from, r.date_to, r.created_by FROM relations r
		JOIN entities s ON s.id=r.src_id JOIN entities t ON t.id=r.dst_id`
	sameRows(t, "relations", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["src"], r["rel"], r["dst"]) })
	q = `SELECT coalesce(en.name, s.name || ' ' || r.rel || ' ' || t.name) AS what, d.source, ev.page_idx, ev.quote, ev.created_by
		FROM evidence ev LEFT JOIN entities en ON en.id=ev.entity_id LEFT JOIN relations r ON r.id=ev.relation_id
		LEFT JOIN entities s ON s.id=r.src_id LEFT JOIN entities t ON t.id=r.dst_id JOIN documents d ON d.id=ev.document_id`
	sameRows(t, "evidence", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string {
		return fmt.Sprint(r["what"], r["source"], r["page_idx"], r["quote"])
	})
	q = `SELECT d.source, s.page_idx, s.case_ref, s.date, s.year, s.time_of_day, s.location, s.region, s.country, s.duration,
		s.object_count, s.shape, s.color, s.witnesses, s.witness_kind, s.sensors, s.behavior, s.outcome, s.explanation,
		s.summary, s.quote, s.quote_located, s.model, s.geo_precision, coalesce(s.quote_check->>'stage', '') AS qstage
		FROM sightings s JOIN documents d ON d.id=s.document_id`
	key := func(r map[string]any) string { return fmt.Sprint(r["source"], r["page_idx"], r["summary"]) }
	pyRows, goRows := rows(t, py, q), rows(t, gd, q)
	// A deliberate difference: Python replaced a loosely matched quote with the page's words; Go keeps the quote as
	// the model wrote it (internal/quoteloc) and records the match in quote_check, which Python leaves empty.
	looseQ := map[string]bool{}
	for _, r := range goRows {
		if st := r["qstage"]; st != "" && st != "exact" && st != "normalised" && st != "none" {
			looseQ[key(r)] = true
		}
		delete(r, "qstage")
	}
	for _, rs := range [][]map[string]any{pyRows, goRows} {
		for _, r := range rs {
			delete(r, "qstage")
			if looseQ[key(r)] {
				r["quote"] = "(loosely matched)"
			}
		}
	}
	sameRows(t, "sightings", pyRows, goRows, key)
}

// sameUsage compares llm_usage; the embedding calls' estimated tokens are left out where the PDF text layers'
// spacing differs (chars/4 of the chunks), and logged.
func sameUsage(t *testing.T, py, gd *tdb) {
	t.Helper()
	// embedding usage is compared as "there was some": Go embeds a long document in batches of 64 passages (to
	// show progress), so it writes more, smaller rows than Python's single call
	strip := func(rs []map[string]any) []map[string]any {
		var out []map[string]any
		embeds := 0
		for _, r := range rs {
			if r["kind"] == "embed" {
				embeds++
				continue
			}
			out = append(out, r)
		}
		if embeds > 0 {
			out = append(out, map[string]any{"kind": "embed", "model": "any", "n": "any", "ok": true})
		}
		return out
	}
	key := func(r map[string]any) string { return fmt.Sprint(r["model"], r["kind"], r["prompt_tokens"], r["n"], r["ok"]) }
	sameRows(t, "llm_usage", strip(usageRows(t, py)), strip(usageRows(t, gd)), key)
}

// chunkCrossCheck: every stored page's chunks are what chunkText makes of the page's text (so with Python's
// pages, Go's chunker gives Python's chunks, boundaries and all).
func chunkCrossCheck(t *testing.T, d *tdb) {
	t.Helper()
	pages := rows(t, d, "SELECT document_id, idx, text FROM doc_pages ORDER BY document_id, idx")
	chunks := rows(t, d, "SELECT document_id, page_idx, content FROM chunks ORDER BY document_id, idx")
	got := map[string][]string{}
	for _, c := range chunks {
		k := fmt.Sprint(c["document_id"], "/", c["page_idx"])
		got[k] = append(got[k], c["content"].(string))
	}
	bad := 0
	for _, p := range pages {
		k := fmt.Sprint(p["document_id"], "/", p["idx"])
		want := chunkText(p["text"].(string))
		if fmt.Sprint(want) != fmt.Sprint(got[k]) {
			bad++
			if bad < 3 {
				t.Errorf("page %s: chunkText gives %d chunk(s), stored %d", k, len(want), len(got[k]))
			}
		}
	}
	if len(pages) == 0 {
		t.Error("no pages")
	}
}

func importFiles(t *testing.T) []string {
	if f := os.Getenv("DIXIE_IMPORT_FILES"); f != "" {
		return strings.Split(f, ",")
	}
	return defaultImportFiles()
}

func TestImportParity(t *testing.T) {
	venvPython(t)
	t.Setenv("DIXIE_FFMPEG", importFFmpeg(t))
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	t.Setenv("DIXIE_ASR_MODEL", "faster-whisper/small")
	t.Setenv("DIXIE_CHUNK_SIZE", "1200")
	t.Setenv("DIXIE_CHUNK_OVERLAP", "150")
	drop := importDrop(t, importFiles(t))
	py, gd := newDB(t), newDB(t)
	replies := importReplies()
	newFakeModel(t, py, replies, "small", "vision")
	fm := newFakeModel(t, gd, replies, "small", "vision")
	pyWorker, goWorker := newFakeWorker(t), newFakeWorker(t)
	argv := []string{"import", drop, "--collection", "UAP test drop", "--tag", "Test Tag", "-t", "#second", "--graph",
		"--graph-pages", "6"}

	pout := normImport(runPyImport(t, py, replies, pyWorker.srv.URL, argv...), py)
	var lines []string
	env := importEnv(t, gd, fm, goWorker, &lines)
	res, err := Run(t.Context(), env, argv)
	if err != nil {
		t.Fatal(err)
	}
	gout := normImport(strings.Join(lines, "\n")+"\n", gd)
	sameLines(t, "import", pout, gout)
	if a, b := importLog(t, py), importLog(t, gd); a != b {
		sameLines(t, "import log", a, b)
	}
	compareLibrary(t, py, gd)
	sameUsage(t, py, gd)
	if goWorker.ocrN != 2 { // the two scanned pages; Python's in-process OCR is replaced by the same canned text
		t.Errorf("local OCR calls: %d, want 2", goWorker.ocrN)
	}
	t.Logf("go output:\n%s", gout)
	if rs, _ := res["result"].([]any); len(rs) < len(importFiles(t)) {
		t.Errorf("result: %v", res["result"])
	}

	// a second run finds every file already imported
	lines = nil
	pout = normImport(runPyImport(t, py, replies, pyWorker.srv.URL, argv...), py)
	if _, err := Run(t.Context(), env, argv); err != nil {
		t.Fatal(err)
	}
	sameLines(t, "import again", pout, normImport(strings.Join(lines, "\n")+"\n", gd))

	// the chain after the import: graph (already done), sightings, places, sky checks, families, events
	lines = nil
	pout = normImport(runPyImport(t, py, replies, pyWorker.srv.URL, "process", "-c", "UAP test drop"), py)
	if _, err := Run(t.Context(), env, []string{"process", "-c", "UAP test drop"}); err != nil {
		t.Fatal(err)
	}
	gout = normImport(strings.Join(lines, "\n")+"\n", gd)
	sameLines(t, "process", sortedOutput(pout), sortedOutput(gout))
	compareLibrary(t, py, gd)
	t.Logf("process output:\n%s", gout)

	// the graph command redoing the collection, three pages a document, pieces in parallel across documents
	lines = nil
	argv = []string{"graph", "-c", "UAP test drop", "--redo", "--max-pages", "3", "--parallel-pages", "--concurrency", "2"}
	pout = normImport(runPyImport(t, py, replies, pyWorker.srv.URL, argv...), py)
	if _, err := Run(t.Context(), env, argv); err != nil {
		t.Fatal(err)
	}
	gout = normImport(strings.Join(lines, "\n")+"\n", gd)
	sameLines(t, "graph --redo", sortedOutput(pout), sortedOutput(gout))
	compareLibrary(t, py, gd)
	t.Logf("graph output:\n%s", gout)
}

// sortedOutput sorts the lines (documents run concurrently, so their lines come in any order).
func sortedOutput(s string) string {
	ls := strings.Split(strings.TrimSpace(s), "\n")
	for i := range ls {
		ls[i] = regexp.MustCompile(`^\[\d+/`).ReplaceAllString(ls[i], "[n/")
	}
	sortStrings(ls)
	return strings.Join(ls, "\n") + "\n"
}

func sortStrings(xs []string) {
	for i := 1; i < len(xs); i++ {
		for j := i; j > 0 && xs[j] < xs[j-1]; j-- {
			xs[j], xs[j-1] = xs[j-1], xs[j]
		}
	}
}

// TestImportHostedOCRParity: the scanned PDF with --ocr hosted (the 'vision' alias transcribes the pages).
func TestImportHostedOCRParity(t *testing.T) {
	venvPython(t)
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	files := importFiles(t)
	drop := importDrop(t, files[:2])
	py, gd := newDB(t), newDB(t)
	replies := importReplies()
	newFakeModel(t, py, replies, "small", "vision")
	fm := newFakeModel(t, gd, replies, "small", "vision")
	pyWorker, goWorker := newFakeWorker(t), newFakeWorker(t)
	argv := []string{"import", drop, "--ocr", "hosted", "--no-folder-tags"}
	pout := normImport(runPyImport(t, py, replies, pyWorker.srv.URL, argv...), py)
	var lines []string
	if _, err := Run(t.Context(), importEnv(t, gd, fm, goWorker, &lines), argv); err != nil {
		t.Fatal(err)
	}
	gout := normImport(strings.Join(lines, "\n")+"\n", gd)
	sameLines(t, "import --ocr hosted", pout, gout)
	compareLibrary(t, py, gd)
	sameUsage(t, py, gd)
	if goWorker.ocrN != 0 || !strings.Contains(gout, "OCR on 2 of ") {
		t.Errorf("hosted OCR: worker OCR calls %d\n%s", goWorker.ocrN, gout)
	}
	t.Logf("%s", gout)
}
