package clijobs

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Python and Go export the same database (export only reads it); the files must hold the same data.
func TestExportParity(t *testing.T) {
	d := newDB(t)
	py := venvPython(t)
	seedSightings(t, d)
	d.exec(t, `INSERT INTO entities(id, name, type, aliases, attrs, description) VALUES
		(1, 'Józef Ünal', 'person', '{"J. Ünal","Joe \"quote\""}', '{"born": 1950, "tags": ["a", "ö"]}', 'line1
line2, with comma'), (2, 'AARO', 'org', '{}', '{}', '')`)
	d.exec(t, `INSERT INTO relations(id, src_id, rel, dst_id, confidence) VALUES (1, 1, 'worked_for', 2, 0.1)`)
	d.exec(t, `INSERT INTO rss_feeds(id, url, title) VALUES (1, 'https://f.example/rss', 'Feed')`)
	d.exec(t, `INSERT INTO rss_items(id, feed_id, guid, title, published, relevance, starred) VALUES
		(1, 1, 'g', 'Item', '2026-11-20T10:00:00.123456Z', 2, true)`)
	d.exec(t, `INSERT INTO reference_counts(source, scope, year, kind, count, retrieved_at) VALUES ('AARO', 'US', 2024, 'reports', 757, '2024-11-14')`)
	pdir, gdir := filepath.Join(d.WS, "py"), filepath.Join(d.WS, "go")
	pout := runPython(t, d, "export", "--out", pdir, "--chat")
	gout, res := runGo(t, d, "export", "--out", gdir, "--chat")
	sameLines(t, "export", strings.ReplaceAll(pout, pdir, "DIR"), strings.ReplaceAll(gout, gdir, "DIR"))
	if !strings.Contains(gout, "via pg_dump") {
		t.Errorf("no dump: %s", gout)
	}
	// result JSON as the job stores it (the Python one through run_cli)
	pres := pyJobResult(t, d, "export", "--out", pdir+"2", "--no-dump")
	_, gres := runGo(t, d, "export", "--out", gdir+"2", "--no-dump")
	pres["summary"] = strings.ReplaceAll(pres["summary"].(string), pdir, "DIR")
	pres["result"].(map[string]any)["path"] = "DIR"
	gr := goJobResult(t, d, gres)
	gr["summary"] = strings.ReplaceAll(gr["summary"].(string), gdir, "DIR")
	gr["result"].(map[string]any)["path"] = "DIR"
	pres["command"], gr["command"] = nil, nil
	if pj, gj := mustJSON(t, pres), mustJSON(t, gr); pj != gj {
		t.Errorf("job result:\n py %s\n go %s", pj, gj)
	}
	_ = res
	// file contents: CSVs (gunzipped), schema.json, README (but the minute it was written), the SQLite tables
	// with each value's SQLite type, and its indexes
	cmd := exec.Command(py, "-c", `
import sys, gzip, glob, os, sqlite3, re, json
def show(d):
    out = []
    for f in sorted(glob.glob(d + "/csv/*.csv.gz")):
        out.append(os.path.basename(f) + "\n" + gzip.open(f).read().decode())
    out.append(open(d + "/schema.json").read())
    out.append(re.sub(r"Exported .*\.", "Exported X.", open(d + "/README.md").read()))
    c = sqlite3.connect(d + "/library.sqlite")
    for (name, sql) in c.execute("SELECT name, sql FROM sqlite_master ORDER BY type, name"):
        out.append(f"{name}: {sql}")
        if sql and sql.startswith("CREATE TABLE"):
            cols = [r[1] for r in c.execute(f'PRAGMA table_info("{name}")')]
            q = ", ".join(f'"{x}", typeof("{x}")' for x in cols)
            for r in c.execute(f'SELECT {q} FROM "{name}" ORDER BY rowid'):
                out.append(repr(r))
    return "\n".join(out)
print(show(sys.argv[1]) == show(sys.argv[2]))
a, b = show(sys.argv[1]).splitlines(), show(sys.argv[2]).splitlines()
for x, y in zip(a, b):
    if x != y:
        print("py:", x); print("go:", y); break
print(len(a), len(b))
`, pdir, gdir)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "True") {
		t.Errorf("files differ: %v\n%s", err, out)
	}
	t.Logf("%s", out)
	if _, err := os.Stat(filepath.Join(gdir, "dixie.pgdump")); err != nil {
		t.Error(err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, _ := json.Marshal(v)
	return string(b)
}
