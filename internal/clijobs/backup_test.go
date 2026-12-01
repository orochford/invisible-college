package clijobs

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func seedGraph(t *testing.T, d *tdb) {
	seedLibrary(t, d)
	d.exec(t, `INSERT INTO entities(id, name, type, aliases, description, attrs, wikidata_id, created_by, created_at) VALUES
		(1, 'J. Allen Hynek', 'person', '{"Hynek","Dr. Hynek"}', 'astronomer (1910–1986)', '{"born": "1910", "died": "1986", "q": [1, 2.5, null]}', 'Q123', 'import', '2024-03-01 10:00:00.123456+00'),
		(2, 'Project Blue Book', 'program', '{}', 'USAF study, "the" project', '{}', NULL, 'you', '2024-03-01 10:00:00+00'),
		(3, 'Société d''études 🛸', 'org', '{"SÉ"}', E'tab\there\nnewline \\ back', '{"note": "é é ✓"}', NULL, 'you', '2025-01-02 03:04:05.5+00')`)
	d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id, note, confidence, date_from, date_to, created_at) VALUES
		(1, 1, 'works_for', 2, 'consultant', 0.8, '1952', '1969', '2024-03-01 10:00:00+00'),
		(2, 3, 'investigated', 2, '', NULL, NULL, NULL, '2024-03-01 10:00:00+00'),
		(3, 1, 'member_of', 3, 'x', 1, NULL, NULL, '2024-03-01 10:00:00+00')`)
	d.exec(t, `INSERT INTO evidence(id, entity_id, relation_id, document_id, page_idx, quote, url, created_at) VALUES
		(1, NULL, 1, 1, 3, 'Dr. Hynek, consultant to Blue Book since 1952', NULL, '2024-03-01 10:00:00+00'),
		(2, 3, NULL, NULL, NULL, '', 'https://example.org/é', '2024-03-01 10:00:00+00')`)
}

func gunzip(t *testing.T, path string) []byte {
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r)
	return b
}

var rePath = regexp.MustCompile(`graph-[0-9_-]+\.json\.gz`)

func TestBackupParity(t *testing.T) {
	d := newDB(t)
	seedGraph(t, d)
	pyOut := runPython(t, d, "backup")
	time.Sleep(1100 * time.Millisecond) // a different file name
	goOut, res := runGo(t, d, "backup")
	files := listBackups(d.WS)
	if len(files) != 2 {
		t.Fatalf("backups: %v", files)
	}
	py, gol := gunzip(t, files[0]), gunzip(t, files[1])
	if !bytes.Equal(py, gol) {
		t.Errorf("backup files differ:\n py %s\n go %s", py, gol)
	}
	sameLines(t, "backup", rePath.ReplaceAllString(pyOut, "F"), rePath.ReplaceAllString(goOut, "F"))
	// --list on the same folder
	pyList := runPython(t, d, "backup", "--list")
	goList, _ := runGo(t, d, "backup", "--list")
	sameLines(t, "backup --list", pyList, goList)
	// --keep 1 removes the older ones
	_, res = runGo(t, d, "backup", "--keep", "1")
	r := res["result"].(map[string]any)
	if rm := r["removed"].([]any); len(rm) != 2 || len(listBackups(d.WS)) != 1 {
		t.Errorf("keep 1: removed %v, left %v", rm, listBackups(d.WS))
	}
	if res["summary"] != "backup: 8 rows in "+r["path"].(string)+"; removed 2 older" {
		t.Errorf("summary %q", res["summary"])
	}
	if !Route([]string{"backup", "--list"}) {
		t.Error("routing: --list runs in Go")
	}
}

func TestBackupGraphJob(t *testing.T) {
	d := newDB(t)
	seedGraph(t, d)
	h := BackupGraphJob(Setup{Pool: d.Pool, Workspace: d.WS})
	res, err := h(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["summary"] != "graph backed up (8 rows)" || m["rows"] != 8 || !strings.HasPrefix(m["path"].(string), filepath.Join(d.WS, "graph", "backups")) {
		t.Errorf("first run: %v", m)
	}
	res, _ = h(context.Background(), json.RawMessage(`{}`))
	if res.(map[string]any)["summary"] != "skipped: the newest backup is less than a day old" {
		t.Errorf("second run: %v", res)
	}
	time.Sleep(1100 * time.Millisecond)
	res, _ = h(context.Background(), json.RawMessage(`{"force": true}`))
	if !strings.HasPrefix(res.(map[string]any)["summary"].(string), "graph backed up") {
		t.Errorf("forced: %v", res)
	}
}

func TestRefcountsParity(t *testing.T) {
	d := newDB(t)
	pyOut := runPython(t, d, "refcounts")
	py := rows(t, d, "SELECT * FROM reference_counts")
	pyRes := pyJobResult(t, d, "refcounts", "--list")
	d.exec(t, "DELETE FROM reference_counts")
	goOut, _ := runGo(t, d, "refcounts")
	gol := rows(t, d, "SELECT * FROM reference_counts")
	key := func(r map[string]any) string {
		b, _ := json.Marshal([]any{r["source"], r["year"], r["kind"], r["scope"]})
		return string(b)
	}
	if len(py) < 30 {
		t.Fatalf("only %d figures loaded", len(py))
	}
	sameRows(t, "reference_counts", py, gol, key)
	// the first line names where the list came from (a path for Python, the built-in list for Go)
	sameLines(t, "refcounts", dropFirstLine(pyOut), dropFirstLine(goOut))
	pyList := runPython(t, d, "refcounts", "--list")
	goList, res := runGo(t, d, "refcounts", "--list")
	sameLines(t, "refcounts --list", pyList, goList)
	if g := goJobResult(t, d, res); !jsonEqual(pyRes, g) {
		t.Errorf("job result differs:\n py %v\n go %v", pyRes, g)
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// TestBackupRestoreParity: `backup --restore FILE --yes` in Python and in Go from the same backup over the same
// changed graph: the restored tables, the news watch's entities, the rebuilt news links, the lines and results.
func TestBackupRestoreParity(t *testing.T) {
	d := newDB(t)
	seedGraph(t, d)
	d.exec(t, `INSERT INTO evidence(id, entity_id, relation_id, document_id, page_idx, quote, created_at) VALUES
		(3, 1, NULL, 1, 4, 'Hynek again', '2024-03-01 10:00:00+00')`)
	d.exec(t, `INSERT INTO rss_feeds(id, url, title) VALUES (1, 'https://example.org/feed', 'Feed')`)
	d.exec(t, `INSERT INTO rss_items(id, feed_id, guid, title, summary) VALUES
		(1, 1, 'a', 'J. Allen Hynek remembered', 'The astronomer Hynek and the Project Blue Book files'),
		(2, 1, 'b', 'Nothing here', 'weather')`)
	d.exec(t, `INSERT INTO news_watch(id, term, entity_id) VALUES (1, 'Hynek', 1), (2, 'Blue Book', 2)`)
	_, res := runGo(t, d, "backup")
	file := res["result"].(map[string]any)["path"].(string)
	change := func() {
		d.exec(t, "DELETE FROM entities WHERE id IN (2, 3)")
		d.exec(t, "INSERT INTO entities(id, name, type) VALUES (9, 'Someone new', 'person')")
		d.exec(t, "INSERT INTO rss_item_entities(item_id, entity_id) VALUES (2, 9)")
	}
	snap := func() map[string][]map[string]any {
		return map[string][]map[string]any{
			"entities":  rows(t, d, "SELECT * FROM entities"),
			"relations": rows(t, d, "SELECT * FROM relations"),
			"evidence":  rows(t, d, "SELECT * FROM evidence"),
			"watch":     rows(t, d, "SELECT id, term, entity_id FROM news_watch"),
			"links":     rows(t, d, "SELECT item_id, entity_id FROM rss_item_entities"),
			"seq":       rows(t, d, "SELECT (SELECT last_value FROM entities_id_seq) e, (SELECT last_value FROM relations_id_seq) r"),
		}
	}
	change()
	// without --yes: nothing happens (relative name resolved in the backup folder)
	pyNo := runPython(t, d, "backup", "--restore", filepath.Base(file))
	goNo, _ := runGo(t, d, "backup", "--restore", filepath.Base(file))
	sameLines(t, "restore without --yes", pyNo, goNo)
	if !strings.Contains(goNo, "Run again with --yes") || !strings.Contains(goNo, file) {
		t.Errorf("no --yes: %q", goNo)
	}
	safety := regexp.MustCompile(`backup-before-restore-\d{8}-\d{6}\.json\.gz`)
	pyOut := runPython(t, d, "backup", "--restore", file, "--yes")
	py := snap()
	change()
	time.Sleep(1100 * time.Millisecond)
	goOut, goRes := runGo(t, d, "backup", "--restore", file, "--yes")
	gol := snap()
	sameLines(t, "restore", safety.ReplaceAllString(pyOut, "S"), safety.ReplaceAllString(goOut, "S"))
	for _, k := range []string{"entities", "relations", "evidence", "watch", "links", "seq"} {
		key := func(r map[string]any) string { b, _ := json.Marshal(r); return string(b) }
		sameRows(t, k, py[k], gol[k], key)
	}
	if len(gol["links"]) == 0 || len(gol["entities"]) != 3 {
		t.Errorf("restored %d entities, %d news links", len(gol["entities"]), len(gol["links"]))
	}
	r := goJobResult(t, d, goRes)["result"].(map[string]any)
	if b, _ := json.Marshal(r["restored"]); string(b) != `{"entities":3,"evidence":3,"relations":3}` || r["news_links"].(float64) < 1 ||
		!safety.MatchString(r["safety_backup"].(string)) {
		t.Errorf("result %v", r)
	}
	if !Route([]string{"backup", "--restore", "x.json.gz"}) {
		t.Error("routing: --restore runs in Go")
	}
	// not a graph backup
	bad := filepath.Join(d.WS, "bad.json.gz")
	f, _ := os.Create(bad)
	zw := gzip.NewWriter(f)
	zw.Write([]byte(`{"entities": []}`))
	zw.Close()
	f.Close()
	var lines []string
	env := &Env{Pool: d.Pool, Workspace: d.WS, say: func(s string) { lines = append(lines, s) }}
	if _, err := Run(context.Background(), env, []string{"backup", "--restore", bad, "--yes"}); err == nil ||
		err.Error() != "ValueError: "+bad+" is not a graph backup (missing relations, evidence)" {
		t.Errorf("bad file: %v", err)
	}
}

func dropFirstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return ""
}
