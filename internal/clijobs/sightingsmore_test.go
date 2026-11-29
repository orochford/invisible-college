package clijobs

// Parity of `sightings --stats`, `--export` and `--reprocess` (incl. --reread through internal/web's page fix)
// against the Python command, on throwaway databases with canned model replies and a fake worker.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"dixie/internal/llm"
	"dixie/internal/web"
)

// runPyCapped runs Python code (after pyGuard) under the memory cap, with extra environment; it returns stdout.
func runPyCapped(t *testing.T, d *tdb, code string, env ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cmd := pyCmd(ctx, t, d, code)
	cmd.Env = append(cmd.Env, env...)
	capPython(cmd)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v\n%s\n%s", err, out.String(), errb.String())
	}
	return out.String()
}

func sgPageText(word string) string {
	return fmt.Sprintf("%s. Report of the duty officer. On the night in question the tower logged a contact that did not "+
		"answer on any frequency. The officer filed this memorandum the next morning with the radar plots attached. ", word)
}

func sgSeed(t *testing.T, d *tdb, scan string) {
	d.exec(t, `INSERT INTO collections(id, name, slug, kind, description, settings) VALUES (1, 'Case files', 'case-files', 'records', '', '{}'),
		(2, 'Other', 'other', 'records', '', '{}')`)
	d.exec(t, `INSERT INTO documents(id, title, source, tags, kind, meta, collection_id) VALUES
		(1, 'Memo A', 'memo-a', '{}', 'pdf', '{}', 1),
		(2, 'Scan B', 'scan-b', '{}', 'image', $1::jsonb, 1),
		(3, 'Other, "quoted"', 'other-c', '{}', 'pdf', '{}', 2)`,
		fmt.Sprintf(`{"original_path": %q, "ocr_pages": [1]}`, scan))
	for i, w := range []string{"ALPHA", "BRAVO", "CHARLIE", "DELTA"} {
		d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES (1, $1, $2, $3)`, i, fmt.Sprint(i+1), sgPageText(w))
	}
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES (2, 0, '1', $1)`, sgPageText("ECHO garbled scan txet"))
	d.exec(t, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES (3, 0, '1', $1)`, sgPageText("FOXTROT"))
	d.exec(t, `INSERT INTO sightings(id, document_id, page_idx, case_ref, date, year, location, country, sensors, summary, quote,
		quote_located, model, review, reviewed_at, shape, outcome, object_count) VALUES
		(1, 1, 1, NULL, '1957-11-02', 1957, 'Fort Worth, Texas', 'United States', '{visual,radar}', 'Bright light over the base', 'tower logged a contact', false, 'm', 'ok', '2025-01-02T03:04:05Z', 'Light', 'unresolved', '1'),
		(2, 1, 3, 'C-12', '1947-07', 1947, 'Roswell', 'United States', '{}', 'Disc seen, "very fast",
 moving', ' leading space, and "quotes"', true, 'm', NULL, NULL, 'disc', 'resolved', NULL),
		(3, 1, NULL, NULL, NULL, NULL, 'Lakenheath', 'United Kingdom', '{radar}', 'Radar contact over the field', 'x', false, 'm', NULL, NULL, NULL, NULL, NULL),
		(4, 2, 0, NULL, '1990', 1990, 'Ghent', 'Belgium', '{photo}', 'Triangle photographed', 'garbled', false, 'm', NULL, NULL, 'triangle', NULL, '3'),
		(5, 1, 2, NULL, '1999', 1999, 'Nowhere', 'France', '{}', 'Dropped row', '', false, 'm', 'dropped', '2025-01-02T03:04:05Z', NULL, NULL, NULL),
		(6, 3, 0, NULL, '2001-05-06', 2001, 'Café Ümlaut', 'Germany', '{visual}', 'Orb über the café', 'q', true, 'm', NULL, NULL, 'Orb', NULL, NULL)`)
	d.exec(t, `SELECT setval('sightings_id_seq', 100)`)
}

func sgReply(page, date, location, country, summary, quote string) string {
	b, _ := json.Marshal(map[string]any{"sightings": []any{map[string]any{"date": date, "location": location, "country": country,
		"summary": summary, "page": page, "quote": quote, "sensors": []string{"visual", "radar"}, "outcome": "unresolved",
		"witnesses": "the duty officer", "witness_kind": "military ground"}}})
	return string(b)
}

func sgReplies() []canned {
	return []canned{
		{Needle: "You are cataloguing an image", Reply: "TEXT: none\nDESCRIPTION: A photo of a glowing ECHO triangle over a " +
			"field at dusk, three lights at its corners, taken from a car park on the edge of town."},
		{Needle: "ALPHA", Reply: sgReply("2", "1957-11-02", "Fort Worth, Texas", "United States", "Bright light over the base at night",
			"the tower logged a contact that did not answer on any frequency")},
		{Needle: "DELTA", Reply: sgReply("4", "1952-07-19", "Washington", "United States", "Radar returns over the capital",
			"radar plots attached")},
		{Needle: "CHARLIE", Reply: `{"sightings": []}`},
		{Needle: "glowing ECHO", Reply: sgReply("1", "1990-03-30", "Ghent", "Belgium", "Triangle photographed at dusk",
			"three lights at its corners")},
		{Needle: "ECHO", Reply: `{"sightings": []}`},
	}
}

func writePNG(t *testing.T, path string) {
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for x := 0; x < 64; x++ {
		for y := 0; y < 48; y++ {
			img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 5), 120, 255})
		}
	}
	var b bytes.Buffer
	png.Encode(&b, img)
	os.WriteFile(path, b.Bytes(), 0o644)
}

var isoAtRe = regexp.MustCompile(`"(at|reviewed_at)": ?"[^"]*"`)

func TestSightingsModesParity(t *testing.T) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	scan := filepath.Join(t.TempDir(), "scan.png")
	writePNG(t, scan)
	sgSeed(t, py, scan)
	sgSeed(t, gd, scan)
	replies := sgReplies()
	newFakeModel(t, py, replies, "small", "vision")
	fm := newFakeModel(t, gd, replies, "small", "vision")
	fw := newFakeWorker(t)
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	pyEnv := []string{"DIXIE_WORKER_URL=" + fw.srv.URL, "DIXIE_EMBEDDING_MODEL=fastembed/BAAI/bge-m3",
		"DIXIE_CHUNK_SIZE=1200", "DIXIE_CHUNK_OVERLAP=150"}
	t.Setenv("DIXIE_CHUNK_SIZE", "1200")
	t.Setenv("DIXIE_CHUNK_OVERLAP", "150")

	steps := [][]string{
		{"sightings", "--stats", "country"},
		{"sightings", "--stats", "sensor", "-c", "case files"},
		{"sightings", "--stats", "decade"},
		{"sightings", "--stats", "document"},
		{"sightings", "--export", "EXPORT1"},
		{"sightings", "--export", "EXPORT2", "-c", "Case files"},
		{"sightings", "--reprocess", "1,99", "--model", "small"},
		{"sightings", "--reprocess", "unlocated", "-c", "Case files", "--model", "small", "--reread"},
		{"sightings", "--reprocess", "unpaged", "--model", "small"},
		{"sightings", "--reprocess", "doc:2", "--model", "small"},
		{"sightings", "--reprocess", "12345"},
		{"sightings", "--export", "EXPORT3"},
	}
	withPaths := func(d *tdb) [][]string {
		var out [][]string
		for _, s := range steps {
			c := append([]string{}, s...)
			for i, x := range c {
				if strings.HasPrefix(x, "EXPORT") {
					c[i] = filepath.Join(d.WS, "out", strings.ToLower(x)+".csv")
				}
			}
			out = append(out, c)
		}
		return out
	}
	// Python: every step in one process (the fakes installed once), each step's lines and result as a JSON line
	js, _ := json.Marshal(withPaths(py))
	pyOut := runPyCapped(t, py, pyFakeModel(replies)+fmt.Sprintf(`
import asyncio, json as _j
from dixie import cli
async def _main():
    db, repo, rag, ws = await cli._env(None)
    try:
        for argv in _j.loads(%q):
            a = cli._finish(cli.build_parser().parse_args(argv))
            lines = []
            async def prog(m):
                lines.append(str(m))
            try:
                res = await cli.JOBS[a.cmd](repo, rag, ws, a, progress=prog)
            except Exception as exc:
                res = {"error": f"{type(exc).__name__}: {exc}"}
            print(_j.dumps({"lines": lines, "result": _j.loads(_j.dumps(res, default=str))}))
    finally:
        await db.close()
asyncio.run(_main())
`, js), pyEnv...)
	var pySteps []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(pyOut), "\n") {
		if strings.HasPrefix(l, "{") {
			var m map[string]any
			json.Unmarshal([]byte(l), &m)
			pySteps = append(pySteps, m)
		}
	}
	if len(pySteps) != len(steps) {
		t.Fatalf("python: %d steps of %d:\n%s", len(pySteps), len(steps), pyOut)
	}
	var lines []string
	env := fm.env(gd, &lines)
	env.WorkerURL = fw.srv.URL
	env.Graph = web.NewGraphFix(gd.Pool, env.LLM.(*llm.Client))
	norm := func(d *tdb, s string) string { return strings.ReplaceAll(s, d.WS, "<ws>") }
	for i, argv := range withPaths(gd) {
		lines = nil
		res, err := Run(context.Background(), env, argv)
		var result any
		if err != nil {
			result = map[string]any{"error": pyExc(err)}
		} else {
			result = goJobResult(t, gd, res)["result"]
		}
		pyLines := []string{}
		for _, l := range pySteps[i]["lines"].([]any) {
			pyLines = append(pyLines, l.(string))
		}
		sameLines(t, fmt.Sprint(steps[i]), norm(py, strings.Join(pyLines, "\n")), norm(gd, strings.Join(lines, "\n")))
		t.Logf("%v:\n%s", steps[i], strings.Join(lines, "\n"))
		pr, _ := json.Marshal(pySteps[i]["result"])
		gr, _ := json.Marshal(result)
		if string(pr) != string(gr) {
			t.Errorf("%v: result\n py: %s\n go: %s", steps[i], pr, gr)
		}
	}
	for _, f := range []string{"export1", "export2", "export3"} {
		a, err1 := os.ReadFile(filepath.Join(py.WS, "out", f+".csv"))
		b, err2 := os.ReadFile(filepath.Join(gd.WS, "out", f+".csv"))
		if err1 != nil || err2 != nil {
			t.Fatalf("%s: %v %v", f, err1, err2)
		}
		if !bytes.Equal(a, b) {
			t.Errorf("%s differs:\n py: %q\n go: %q", f, a, b)
		} else {
			t.Logf("%s: %d bytes identical", f, len(a))
		}
	}
	q := `SELECT document_id, page_idx, case_ref, date, year, time_of_day, location, region, country, duration, object_count,
		shape, color, witnesses, witness_kind, sensors, behavior, outcome, explanation, summary, quote, quote_located, model,
		review, reviewed_at FROM sightings`
	key := func(r map[string]any) string {
		return fmt.Sprint(r["document_id"], "/", r["page_idx"], "/", r["summary"])
	}
	sameRows(t, "sightings", rows(t, py, q), rows(t, gd, q), key)
	metaNorm := func(d *tdb, rs []map[string]any) []map[string]any {
		for _, r := range rs {
			b, _ := json.Marshal(r["meta"])
			r["meta"] = isoAtRe.ReplaceAllString(strings.ReplaceAll(string(b), d.WS, "<ws>"), `"$1":"T"`)
		}
		return rs
	}
	q = "SELECT id, meta FROM documents"
	sameRows(t, "documents", metaNorm(py, rows(t, py, q)), metaNorm(gd, rows(t, gd, q)), func(r map[string]any) string { return fmt.Sprint(r["id"]) })
	q = "SELECT document_id, idx, label, text FROM doc_pages"
	sameRows(t, "doc_pages", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["document_id"], "/", r["idx"]) })
	q = "SELECT document_id, idx, content, page_idx, md5(embedding::text) AS vec FROM chunks"
	sameRows(t, "chunks", rows(t, py, q), rows(t, gd, q), func(r map[string]any) string { return fmt.Sprint(r["document_id"], "/", r["idx"]) })
	sameRows(t, "llm_usage", usageRows(t, py), usageRows(t, gd), usageKey)
}
