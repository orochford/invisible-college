package clijobs

// Parity of the case catalogues (geipan, catalog bluebook|geipan|nuforc, --verdicts, --dates) with Python on
// throwaway databases: the same command lines run by cli.JOBS in one Python process (fakes installed: the model,
// archive.org and GitHub rewritten to local servers, the worker's /embed) and by Go, then printed lines, results,
// stored rows and cached files compared. Nothing leaves the machine.

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

type catStep struct {
	Lines  []string
	Result any
}

// catPyRun runs the steps with cli.JOBS in one Python process, after the prelude (fakes).
func catPyRun(t *testing.T, d *tdb, prelude string, steps [][]string, env ...string) []catStep {
	t.Helper()
	js, _ := json.Marshal(steps)
	out := runPyCapped(t, d, prelude+fmt.Sprintf(`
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
            print("STEP " + _j.dumps({"lines": lines, "result": _j.loads(_j.dumps(res, default=str))}))
    finally:
        await db.close()
asyncio.run(_main())
`, js), env...)
	var res []catStep
	for _, l := range strings.Split(out, "\n") {
		if s, ok := strings.CutPrefix(l, "STEP "); ok {
			var st catStep
			if err := json.Unmarshal([]byte(s), &st); err != nil {
				t.Fatal(err)
			}
			res = append(res, st)
		}
	}
	if len(res) != len(steps) {
		t.Fatalf("python: %d steps of %d:\n%s", len(res), len(steps), out)
	}
	return res
}

func catGoRun(t *testing.T, d *tdb, env *Env, lines *[]string, steps [][]string) []catStep {
	t.Helper()
	var out []catStep
	for _, argv := range steps {
		*lines = nil
		res, err := Run(context.Background(), env, argv)
		var r any
		if err != nil {
			r = map[string]any{"error": pyExc(err)}
		} else {
			r = goJobResult(t, d, res)["result"]
		}
		out = append(out, catStep{Lines: append([]string{}, *lines...), Result: r})
	}
	return out
}

var catMinRe = regexp.MustCompile(`\d+\.\d min|"seconds": \d+`)

func catNorm(d *tdb, s string) string {
	return catMinRe.ReplaceAllString(strings.ReplaceAll(s, d.WS, "<ws>"), "N min")
}

func catCompare(t *testing.T, steps [][]string, py, gd *tdb, ps, gs []catStep) {
	t.Helper()
	for i := range steps {
		// Python's progress line can come twice: its semaphore covers only the download and model calls, so two
		// cases can both see the last count while writing their rows
		var pyl []string
		for j, l := range ps[i].Lines {
			if j > 0 && l == ps[i].Lines[j-1] && strings.HasPrefix(l, "  ") {
				continue
			}
			pyl = append(pyl, l)
		}
		pl := catNorm(py, strings.Join(pyl, "\n"))
		gl := catNorm(gd, strings.Join(gs[i].Lines, "\n"))
		sameLines(t, fmt.Sprint(steps[i]), pl, gl)
		if pl != gl {
			t.Logf("py lines:\n%s\ngo lines:\n%s", pl, gl)
		}
		pr, _ := json.Marshal(ps[i].Result)
		gr, _ := json.Marshal(gs[i].Result)
		var a, b any
		json.Unmarshal([]byte(catNorm(py, string(pr))), &a)
		json.Unmarshal([]byte(catNorm(gd, string(gr))), &b)
		if m, ok := a.(map[string]any); ok {
			delete(m, "seconds")
		}
		if m, ok := b.(map[string]any); ok {
			delete(m, "seconds")
		}
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%v: result differs:\n py: %s\n go: %s", steps[i], pr, gr)
		}
		t.Logf("%v: %d line(s), result %s", steps[i], len(gs[i].Lines), Trunc(string(gr), 200))
	}
}

// catTables compares what the catalogues write.
func catTables(t *testing.T, py, gd *tdb) {
	t.Helper()
	q := map[string]string{
		"collections": "SELECT name, slug, kind, description, source_url FROM collections",
		"documents": "SELECT d.title, d.source, d.tags, d.created_by, d.kind, d.published, d.url, d.meta, c.name AS coll " +
			"FROM documents d LEFT JOIN collections c ON c.id = d.collection_id",
		"doc_pages": "SELECT d.source, p.idx, p.label, p.text FROM doc_pages p JOIN documents d ON d.id = p.document_id",
		"sightings": "SELECT d.source, s.page_idx, s.case_ref, s.date, s.year, s.time_of_day, s.location, s.region, s.country, " +
			"s.lat, s.lon, s.duration, s.shape, s.witnesses, s.outcome, s.explanation, s.summary, s.quote, s.quote_located, " +
			"s.model, s.source_class, s.geo_label, s.geo_precision, s.geo_source FROM sightings s JOIN documents d ON d.id = s.document_id",
		"chunks": "SELECT d.source, k.idx, k.page_idx, k.content, md5(k.embedding::text) AS emb FROM chunks k JOIN documents d ON d.id = k.document_id",
		"usage":  "SELECT model, kind, count(*) AS n FROM llm_usage GROUP BY 1, 2",
	}
	keys := map[string]func(map[string]any) string{
		"collections": func(r map[string]any) string { return fmt.Sprint(r["slug"]) },
		"documents":   func(r map[string]any) string { return fmt.Sprint(r["source"]) },
		"doc_pages":   func(r map[string]any) string { return fmt.Sprint(r["source"], "#", r["idx"]) },
		"sightings":   func(r map[string]any) string { return fmt.Sprint(r["source"], "#", r["case_ref"], "#", r["summary"]) },
		"chunks":      func(r map[string]any) string { return fmt.Sprint(r["source"], "#", r["idx"]) },
		"usage":       func(r map[string]any) string { return fmt.Sprint(r["model"], "#", r["kind"]) },
	}
	for _, n := range []string{"collections", "documents", "doc_pages", "sightings", "chunks", "usage"} {
		a, b := rows(t, py, q[n]), rows(t, gd, q[n])
		sameRows(t, n, a, b, keys[n])
		t.Logf("%s: %d row(s)", n, len(b))
	}
}

func catEnvs(t *testing.T, replies []canned) (*tdb, *tdb, *Env, *[]string, *fakeWorker, []string) {
	py, gd := newDB(t), newDB(t)
	venvPython(t)
	newFakeModel(t, py, replies, "small", "vision")
	fm := newFakeModel(t, gd, replies, "small", "vision")
	fw := newFakeWorker(t)
	t.Setenv("DIXIE_EMBEDDING_MODEL", "fastembed/BAAI/bge-m3")
	t.Setenv("DIXIE_CHUNK_SIZE", "1200")
	t.Setenv("DIXIE_CHUNK_OVERLAP", "150")
	lines := &[]string{}
	env := fm.env(gd, lines)
	env.WorkerURL = fw.srv.URL
	pyEnv := []string{"DIXIE_WORKER_URL=" + fw.srv.URL, "DIXIE_EMBEDDING_MODEL=fastembed/BAAI/bge-m3",
		"DIXIE_CHUNK_SIZE=1200", "DIXIE_CHUNK_OVERLAP=150"}
	return py, gd, env, lines, fw, pyEnv
}

// ── pure functions ─────────────────────────────────────────────────────────────────────────────────────────

var catNames = []string{"1940s/1947-06-9668874-Boise-Idaho.pdf", "1940s/1947-06-9668857-LasCruces-N-M.pdf",
	"1940s/1947-07-9669361-Chengtu-China.pdf", "1940s/1949-xx-6792134-[Illegible]-[Blank]-.pdf",
	"1950s/1953-08-6979324-RapidCity-Blackhawk-SoughDakotaArea.pdf",
	"1940s/1945-11-7276022-TomsRiver-NewJersey-2853-.pdf", "1940s/1947-06-9668874-Boise-Idaho.pdf",
	"1940s/notes.txt", "1950s/1952-07-1111-PacificOcean.pdf", "1950s/1954-Summer-2222-Okinawa.pdf",
	"1960s/1965-03-3333-30MilesNWLakeMeade-Nev.pdf", "1960s/1966-12-4444-NEWZEALAND.pdf",
	"19XXs/19XX-XX-5555-Somewhere.pdf", "1960s/1961-10-6666-SanJuan-PuertoRico.pdf", "1960s/1962-01-7777-40-W.pdf",
	"1960s/1963-02-8888-Paris-France-12-3-.pdf", "1950s/1955-05-9999-Mt.Vernon-Wash.pdf", "1950s/1956-13-1234-X-Y.PDF",
	"1960s/1964-04-4321-KoreaArea.pdf", "1960s/1967-09-5678-LongIsland-N-Y-State.pdf"}

var catVerdicts = []string{"Unknown", "Unidentified", "Insufficient Data for Evaluation", "Insuff Info", "Probably Balloon",
	"Astro (METEOR)", "Possibly Aircraft", "Other (HOAX)", "Satellite", "", "SAH", "Prob HC", "identified",
	"JAH Balloon", "A/C", "see case 123", "Other: kite on a string", "Was Birds", "Poss. searchlight on a cloud",
	"Radar inversion", "a very long description of something that nobody could classify as anything at all really",
	"Fireball", "Prob Meteor", "Light", "N/A", "Duplicate"}

var catDates = []string{"15 April 66", "3 February, 1950", "April 15 1966", "4/15/66", "31 Feb 52", "", "27 Jul 52",
	"12th Sept. 1957", "13/45/66", "Jan 5 53"}

var catTimes = []string{"16/0355Z", "2130 local", "noon", "", " 0915 ", "3/1200Z extra"}

func TestCatalogPureMatchesPython(t *testing.T) {
	d := newDB(t)
	venvPython(t)
	csvDir := t.TempDir()
	writeGeipanFixtures(t, csvDir)
	js, _ := json.Marshal(map[string]any{"names": catNames, "verdicts": catVerdicts, "dates": catDates, "times": catTimes,
		"csv": []string{filepath.Join(csvDir, "header.csv"), filepath.Join(csvDir, "noheader.csv"), filepath.Join(csvDir, "utf8.csv")}})
	py := runPyCapped(t, d, fmt.Sprintf(`
import json as _j
from pathlib import Path
from dixie import catalog as cat, geipan, bluebook_verdicts as bv
inp = _j.loads(%q)
out = {"names": [cat.parse_name(n) for n in inp["names"]]}
cases, bad = cat.bluebook_cases({"1940s": [n for n in inp["names"] if n.startswith("1940s")],
    "1950s": [n for n in inp["names"] if n.startswith("1950s")], "1960s": [n for n in inp["names"] if n.startswith("1960s")],
    "19XXs": [n for n in inp["names"] if n.startswith("19XX")]})
out["describe"] = cat.describe(cases, bad)
out["lines"] = [cat._line(c) for c in cases]
out["verdicts"] = [list(bv.map_verdict(v)) for v in inp["verdicts"]]
out["same"] = [bv.same_reading(a, b) for a in inp["verdicts"][:8] for b in inp["verdicts"][:8]]
out["dates"] = [list(bv.parse_date(x, 1966, 4)) for x in inp["dates"]] + [list(bv.parse_date(x, None, None)) for x in inp["dates"]]
out["times"] = [bv.clean_time(x) for x in inp["times"]]
out["geipan"] = []
for f in inp["csv"]:
    cs, info = geipan.read_cases(Path(f))
    out["geipan"].append({"info": info, "cases": cs, "s": [geipan.to_sighting(c) for c in cs], "preview": geipan.preview(Path(f))})
print("OUT " + _j.dumps(out))
`, js))
	var want map[string]any
	for _, l := range strings.Split(py, "\n") {
		if s, ok := strings.CutPrefix(l, "OUT "); ok {
			json.Unmarshal([]byte(s), &want)
		}
	}
	if want == nil {
		t.Fatalf("no output: %s", py)
	}
	jsEq := func(what string, w, g any) {
		t.Helper()
		gb, _ := json.Marshal(g)
		var gv any
		json.Unmarshal(gb, &gv)
		if !reflect.DeepEqual(w, gv) {
			wb, _ := json.Marshal(w)
			t.Errorf("%s:\n py: %s\n go: %s", what, wb, gb)
		}
	}
	for i, n := range catNames {
		c := parseBBName(n)
		var g any
		if c != nil {
			g = map[string]any{"number": c.Number, "year": c.Year, "month": c.Month, "date": c.Date, "place": c.Place,
				"state": c.State, "country": c.Country, "path": c.Path, "raw": c.Raw, "season": c.Season}
		}
		jsEq("parse_name "+n, want["names"].([]any)[i], g)
	}
	listings := map[string][]string{}
	for _, n := range catNames {
		z := strings.SplitN(n, "/", 2)[0]
		listings[z] = append(listings[z], n)
	}
	cases, bad := bluebookCases(bluebookZips, listings)
	jsEq("describe", want["describe"], describeBB(cases, bad, 8))
	var ls []string
	for _, c := range cases {
		ls = append(ls, bbLine(c))
	}
	jsEq("lines", want["lines"], ls)
	var vs [][]any
	for _, v := range catVerdicts {
		o, e := bvMapVerdict(v)
		vs = append(vs, []any{o, e})
	}
	jsEq("map_verdict", want["verdicts"], vs)
	var same []bool
	for _, a := range catVerdicts[:8] {
		for _, b := range catVerdicts[:8] {
			same = append(same, bvSameReading(a, b))
		}
	}
	jsEq("same_reading", want["same"], same)
	var ds [][]any
	y, m := 1966, 4
	for _, x := range catDates {
		a, b := bvParseDate(x, &y, &m)
		ds = append(ds, []any{a, b})
	}
	for _, x := range catDates {
		a, b := bvParseDate(x, nil, nil)
		ds = append(ds, []any{a, b})
	}
	jsEq("parse_date", want["dates"], ds)
	var ts []any
	for _, x := range catTimes {
		ts = append(ts, bvCleanTime(x))
	}
	jsEq("clean_time", want["times"], ts)
	for i, f := range []string{"header.csv", "noheader.csv", "utf8.csv"} {
		w := want["geipan"].([]any)[i].(map[string]any)
		cs, info, err := readGeipanCases(filepath.Join(csvDir, f))
		if err != nil {
			t.Fatal(err)
		}
		jsEq(f+" info", w["info"], map[string]any{"delimiter": info.Delim, "header": info.Header, "columns": info.Columns})
		var gc []any
		var gs []any
		for _, c := range cs {
			gc = append(gc, c.json())
			s := toGeipanSighting(c)
			gs = append(gs, map[string]any{"case_ref": s.CaseRef, "date": s.Date, "year": s.Year, "lat": s.Lat, "lon": s.Lon,
				"explanation": s.Explanation, "location": s.Location, "region": s.Region, "country": s.Country,
				"summary": s.Summary, "quote": s.Quote, "outcome": s.Outcome, "source_class": s.SourceClass, "witnesses": s.Witnesses})
		}
		jsEq(f+" cases", w["cases"], gc)
		jsEq(f+" sightings", w["s"], gs)
		p, _ := geipanPreview(filepath.Join(csvDir, f), 5)
		jsEq(f+" preview", w["preview"], p)
	}
}

// writeGeipanFixtures writes three GEIPAN files: an old-style header file (';', cp1252, quoted fields with
// newlines), a no-header '|' file (15 columns) and a UTF-8 file with a BOM.
func writeGeipanFixtures(t *testing.T, dir string) {
	header := "Id étude;Nom dossier;Date d'observation;Code département;Région;Département;Commune;Résumé;Classification;Identification;Latitude;Longitude;Nb_temoin\r\n" +
		"1;LYON (69) 12.03.1977;1977-03-12;69;Rhône-Alpes;Rhône;Lyon;\"Lumière orange\r\nsilencieuse, puis disparaît.\";D;;45,76;4,83;2\r\n" +
		"2;[AERO] DE PARIS VERS NICE;1990-00-00;FR.1;;;;Boule lumineuse;B;Avion;;;\r\n" +
		"3;NANTES (44) 1980;;44;Pays de la Loire;Loire-Atlantique;;Disque \"\"métallique\"\";C - manque de données;;0;0;\r\n" +
		"4;BREST (29);15/06/2001;29;Bretagne;Finistère;;Triangle;A;Ballon sonde;48.39;-4.48;1\r\n" +
		";;;;;;;;;;;;\r\n" +
		"5;TOULON;2003-07;83;PACA;Var;Toulon;  ;D2;;91;200;\r\n"
	var cp []byte
	for _, r := range header {
		if r < 256 {
			cp = append(cp, byte(r))
		} else {
			cp = append(cp, '?')
		}
	}
	os.WriteFile(filepath.Join(dir, "header.csv"), cp, 0o644)
	nh := "10|METZ (57)|2010-05-03|57|Lorraine|Moselle|x|Metz|Deux lumières|obs|T|c|D1|2011|e\n" +
		"11|PAU|3.4.1999|64|Aquitaine|Pyrénées|x||| | |B|2000|e|extra\n" +
		"12|ORLY|1999|94|IDF|Val-de-Marne|x|Orly|Point brillant|o|t|c|Z|x|e\n"
	os.WriteFile(filepath.Join(dir, "noheader.csv"), []byte(nh), 0o644)
	u := "\ufeffcas_id,cas_nom,cas_AAAA,cas_MM,cas_JJ,cas_zone_nom,cas_resume_web,cas_classification,cas_date_maj\n" +
		"20,ROUEN,1975,8,0,Seine-Maritime,\"Objet, très lumineux\",D,2001\n21,CAEN,1976,0,0,Calvados,Rien,A,2002\n" +
		"22,LILLE,1977,12,25,Nord,Sphère rouge,C,2003\n"
	os.WriteFile(filepath.Join(dir, "utf8.csv"), []byte(u), 0o644)
}

// ── GEIPAN ─────────────────────────────────────────────────────────────────────────────────────────────────

func TestGeipanParity(t *testing.T) {
	py, gd, env, lines, _, pyEnv := catEnvs(t, nil)
	stepsFor := func(d *tdb) [][]string {
		dir := filepath.Join(d.WS, "in")
		os.MkdirAll(dir, 0o755)
		writeGeipanFixtures(t, dir)
		f := func(n string) string { return filepath.Join(dir, n) }
		return [][]string{{"geipan", f("header.csv")}, {"geipan", f("nope.csv")}, {"geipan", f("header.csv"), "--apply"},
			{"geipan", f("noheader.csv"), "--apply", "-c", "GEIPAN cases"}, {"catalog", "geipan"},
			{"catalog", "geipan", f("utf8.csv"), "--dry-run"}, {"catalog", "geipan", f("utf8.csv")},
			{"catalog", "geipan", f("header.csv")}, {"catalog", "geipan", f("missing.csv")}}
	}
	ps := catPyRun(t, py, "", stepsFor(py), pyEnv...)
	gs := catGoRun(t, gd, env, lines, stepsFor(gd))
	catCompare(t, stepsFor(gd), py, gd, ps, gs)
	catTables(t, py, gd)
}

// ── Blue Book index ────────────────────────────────────────────────────────────────────────────────────────

// rangeServer serves files (path → bytes) with HEAD and Range support, counting requests.
func rangeServer(t *testing.T, files map[string][]byte) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func zipOf(t *testing.T, names []string, body func(string) []byte) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, n := range names {
		w, err := z.CreateHeader(&zip.FileHeader{Name: n, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		w.Write(body(n))
	}
	z.Close()
	return b.Bytes()
}

func bbListingNames(zipName string, n int) []string {
	var out []string
	places := []string{"Boise-Idaho", "LasCruces-N-M", "Chengtu-China", "TomsRiver-NewJersey-2853-", "PacificOcean", "Okinawa",
		"[Illegible]-[Blank]-", "SanJuan-PuertoRico", "Mt.Vernon-Wash", "30MilesNWLakeMeade-Nev"}
	for i := 0; i < n; i++ {
		y := map[string]int{"1940s": 1947, "1950s": 1952, "1960s": 1965, "19XXs": 0}[zipName] + i%3
		ys := fmt.Sprint(y)
		if y == 0 {
			ys = "19XX"
		}
		mo := []string{"06", "07", "XX", "Summer", "11"}[i%5]
		out = append(out, fmt.Sprintf("%s/%s-%s-%d%03d-%s.pdf", zipName, ys, mo, 9000+len(zipName)*10+i%7, i, places[i%len(places)]))
	}
	out = append(out, zipName+"/readme.txt")
	return out
}

func TestBluebookCatalogParity(t *testing.T) {
	py, gd, env, lines, _, pyEnv := catEnvs(t, nil)
	files := map[string][]byte{}
	for _, z := range bluebookZips {
		n := 40
		if z == "19XXs" {
			n = 3
		}
		files["/download/bluebook/"+z+".zip"] = zipOf(t, bbListingNames(z, n), func(s string) []byte { return []byte("%PDF-1.4 " + s) })
	}
	srv := rangeServer(t, files)
	old := archiveBase
	archiveBase = srv.URL
	t.Cleanup(func() { archiveBase = old })
	prelude := fmt.Sprintf(`
from dixie import catalog as _cat
_orig_zip = _cat._zip_names
_cat._zip_names = lambda url, timeout: _orig_zip(url.replace("https://archive.org", %q), timeout)
`, srv.URL)
	steps := [][]string{{"catalog", "bluebook", "--dry-run"}, {"catalog", "bluebook"}, {"catalog", "bluebook", "--no-embed"},
		{"catalog", "bluebook"}}
	ps := catPyRun(t, py, prelude, steps, pyEnv...)
	gs := catGoRun(t, gd, env, lines, steps)
	catCompare(t, steps, py, gd, ps, gs)
	catTables(t, py, gd)
	for _, z := range bluebookZips {
		a, _ := os.ReadFile(filepath.Join(py.WS, "catalogs", "bluebook", z+".html"))
		b, _ := os.ReadFile(filepath.Join(gd.WS, "catalogs", "bluebook", z+".html"))
		if !bytes.Equal(a, b) || len(a) == 0 {
			t.Errorf("%s.html differs (%d / %d bytes)", z, len(a), len(b))
		}
	}
	// the zip listing is unreachable: the step stops with nothing imported (archive.org refuses ranges)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(200)
		if r.Method != http.MethodHead {
			w.Write(make([]byte, 100))
		}
	}))
	defer srv2.Close()
	archiveBase = srv2.URL
	os.RemoveAll(filepath.Join(gd.WS, "catalogs"))
	*lines = nil
	if _, err := Run(context.Background(), env, []string{"catalog", "bluebook", "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(*lines, "\n"); !strings.Contains(got, "ranged request refused (HTTP 200); stopping, nothing imported") {
		t.Errorf("refused ranges: %q", got)
	}
}

// ── NUFORC ─────────────────────────────────────────────────────────────────────────────────────────────────

const nfSightingsCSV = `reported_date_time,reported_date_time_utc,posted_date,city,state,country_code,shape,reported_duration,duration_seconds,summary,has_images,day_part
1999-07-04T21:30:00Z,x,1999-07-10,Phoenix,AZ,US,Light,5 minutes,300,"Orange lights, three, in a line.",No,night
1999-07-05T00:00:00Z,x,1999-07-10,Phoenix,AZ,US,DISK,an hour,3600,Disk hovering,No,
2016-01-02T03:04:00Z,x,NA,Leeds,ENG,GB,NA,NA,NA,"Bright ""star"" moving
fast",No,night
2016-02-02T03:04:00Z,x,2016-02-03,Nowhere,XX,ZZ,orb,30 s,30,Orb,No,dusk
NA,x,NA,,,,,,,,No,
2020-12-31T23:59:00Z,x,2021-01-01,Seattle,WA,US,triangle,10 minutes,600,Big triangle,Yes,night
1925-05-01T12:00:00Z,x,1970-01-01,Toronto,ON,CA,cigar,1 minute,60,Old report,No,afternoon
`

const nfPlacesCSV = `city,alternate_city_names,state,country,country_code,latitude,longitude,timezone,population,elevation_m
Phoenix,x,AZ,USA,US,33.448,-112.074,America/Phoenix,1,1
Leeds,x,ENG,United Kingdom,GB,53.8,-1.55,Europe/London,1,1
Seattle,x,WA,USA,US,47.6,-122.3,America/Los_Angeles,1,1
Toronto,x,ON,Canada,CA,NA,NA,America/Toronto,1,1
`

func TestNuforcParity(t *testing.T) {
	py, gd, env, lines, _, pyEnv := catEnvs(t, nil)
	big := strings.Repeat("A long account of lights over the hills, seen by the whole family for a while. ", 40)
	sightings := nfSightingsCSV + "2021-06-01T22:00:00Z,x,2021-06-02,Seattle,WA,US,light,1 hour,3600,\"" + big + "\",No,night\n"
	srv := rangeServer(t, map[string][]byte{"/data/ufo_sightings.csv": []byte(sightings), "/data/places.csv": []byte(nfPlacesCSV)})
	old := nuforcBase
	nuforcBase = srv.URL + "/data/"
	t.Cleanup(func() { nuforcBase = old })
	prelude := fmt.Sprintf("from dixie import catalog_nuforc as _nf\n_nf.BASE = %q\n", srv.URL+"/data/")
	steps := [][]string{{"catalog", "nuforc", "--dry-run"}, {"catalog", "nuforc", "--no-embed"},
		{"catalog", "nuforc", "--embed-missing"}, {"catalog", "nuforc", "--embed-missing"}, {"catalog", "nuforc"}}
	ps := catPyRun(t, py, prelude, steps, pyEnv...)
	gs := catGoRun(t, gd, env, lines, steps)
	catCompare(t, steps, py, gd, ps, gs)
	catTables(t, py, gd)
}

// ── Blue Book verdicts ─────────────────────────────────────────────────────────────────────────────────────

func cardJPEG(w, h int, shade uint8) []byte {
	img := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := shade + uint8((x*7+y*3)%60)
			if (x/20+y/20)%2 == 0 {
				v = 230
			}
			img.SetGray(x, y, color.Gray{v})
		}
	}
	var b bytes.Buffer
	jpeg.Encode(&b, img, &jpeg.Options{Quality: 80})
	return b.Bytes()
}

// casePDF writes a PDF with a nested page tree, an image per page (filter as given), page 2's resources an
// indirect object, and pad bytes of a dummy object first (so later objects need their own ranged request).
func casePDF(imgs [][]byte, filter string, w, h, pad int) []byte {
	var b bytes.Buffer
	offs := map[int]int{}
	b.WriteString("%PDF-1.4\n")
	add := func(n int, body string, stream []byte) {
		offs[n] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s", n, body)
		if stream != nil {
			b.WriteString("\nstream\n")
			b.Write(stream)
			b.WriteString("\nendstream")
		}
		b.WriteString("\nendobj\n")
	}
	add(9, "<< /Length 0 >>", bytes.Repeat([]byte("%"), pad))
	add(1, "<< /Type /Catalog /Pages 2 0 R >>", nil)
	add(2, "<< /Type /Pages /Kids [3 0 R] /Count 2 >>", nil)
	add(3, "<< /Type /Pages /Parent 2 0 R /Kids [4 0 R 6 0 R] /Count 2 >>", nil)
	add(4, fmt.Sprintf("<< /Type /Page /Parent 3 0 R /MediaBox [0 0 %d %d] /Resources << /XObject << /Im1 5 0 R >> >> >>", w, h), nil)
	add(5, fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /%s /Length %d >>", w, h, filter, len(imgs[0])), imgs[0])
	add(6, fmt.Sprintf("<< /Type /Page /Parent 3 0 R /MediaBox [0 0 %d %d] /Resources 7 0 R >>", w, h), nil)
	add(7, "<< /XObject << /Im2 8 0 R >> >>", nil)
	add(8, fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /%s /Length %d >>", w, h, filter, len(imgs[1])), imgs[1])
	x := b.Len()
	b.WriteString("xref\n0 10\n0000000000 65535 f \n")
	for i := 1; i <= 9; i++ {
		fmt.Fprintf(&b, "%010d 00000 n \n", offs[i])
	}
	fmt.Fprintf(&b, "trailer\n<< /Size 10 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", x)
	return b.Bytes()
}

// jpxImage asks Pillow for a JPEG 2000 image of the JPEG's pixels.
func jpxImage(t *testing.T, jpg []byte) []byte {
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in.jpg"), filepath.Join(dir, "out.jp2")
	os.WriteFile(in, jpg, 0o644)
	cmd := exec.Command(venvPython(t), "-I", "-c", "import sys\nfrom PIL import Image\nImage.open(sys.argv[1]).save(sys.argv[2], 'JPEG2000')", in, out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("jpx: %v %s", err, b)
	}
	b, _ := os.ReadFile(out)
	return b
}

type bbFixture struct {
	zipData []byte
	entries []map[string]any
	names   []string
}

func bbVerdictFixture(t *testing.T) bbFixture {
	j1, j2 := cardJPEG(300, 200, 40), cardJPEG(300, 200, 90)
	pdfs := map[string][]byte{
		"1950s/1952-07-7480923-Redondo-Washington.pdf": casePDF([][]byte{j1, j2}, "DCTDecode", 300, 200, 30000),
		"1950s/1953-07-7480924-Seattle-Washington.pdf": casePDF([][]byte{j2, j1}, "DCTDecode", 300, 200, 10),
		"1950s/1952-08-7480925-Tacoma-Washington.pdf":  casePDF([][]byte{jpxImage(t, j1), jpxImage(t, j2)}, "JPXDecode", 300, 200, 100),
		"1950s/1952-09-7480926-Olympia-Washington.pdf": []byte("not a pdf at all, just some bytes"),
	}
	names := []string{"1950s/1952-07-7480923-Redondo-Washington.pdf", "1950s/1953-07-7480924-Seattle-Washington.pdf",
		"1950s/1952-08-7480925-Tacoma-Washington.pdf", "1950s/1952-09-7480926-Olympia-Washington.pdf"}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, n := range names {
		w, _ := z.CreateHeader(&zip.FileHeader{Name: n, Method: zip.Store})
		w.Write(pdfs[n])
	}
	z.Close()
	data := b.Bytes()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var entries []map[string]any
	for _, f := range zr.File {
		do, _ := f.DataOffset()
		off := bytes.LastIndex(data[:do], []byte("PK\x03\x04"))
		entries = append(entries, map[string]any{"name": f.Name, "offset": off, "csize": f.CompressedSize64,
			"size": f.UncompressedSize64, "method": 0})
	}
	return bbFixture{data, entries, names}
}

func bbVerdictSetup(t *testing.T, d *tdb, fx bbFixture, url string) {
	base := filepath.Join(d.WS, "catalogs", "bluebook")
	os.MkdirAll(base, 0o755)
	for _, z := range bluebookZips {
		files := []map[string]any{}
		if z == "1950s" {
			files = fx.entries
		}
		js, _ := json.Marshal(map[string]any{"url": url, "files": files})
		os.WriteFile(filepath.Join(base, z+".json"), js, 0o644)
		// saved listing (> 1000 bytes), so the import reads no zip
		var sb strings.Builder
		sb.WriteString("<table>")
		if z == "1950s" {
			for _, n := range fx.names {
				sb.WriteString(`<a href="">` + n + `</a>`)
			}
		}
		sb.WriteString(strings.Repeat(" ", 1100) + "</table>")
		os.WriteFile(filepath.Join(base, z+".html"), []byte(sb.String()), 0o644)
	}
}

var bvReplies = []canned{
	{Needle: "two enlarged parts", Reply: `{"note": "Balloon", "confidence": "high"}`},
	{Needle: "Read the sighting's date and time exactly", Reply: `{"date": "27 July 1952", "time": "2130 local"}`},
	{Needle: "Identify the form and read", Reply: `{"form": "ATIC 329", "box_verdict": "", "box_confidence": "low", ` +
		`"handwritten": "Balloon", "handwritten_confidence": "high", "date": "27 Jul 52", "time": "27/2130Z", "note": ""}`},
}

func TestBluebookVerdictsParity(t *testing.T) {
	py, gd, env, lines, _, pyEnv := catEnvs(t, bvReplies)
	old := bvSleepScale
	bvSleepScale = 0
	t.Cleanup(func() { bvSleepScale = old })
	fx := bbVerdictFixture(t)
	srv := rangeServer(t, map[string][]byte{"/download/bluebook/1950s.zip": fx.zipData})
	url := srv.URL + "/download/bluebook/1950s.zip"
	bbVerdictSetup(t, py, fx, url)
	bbVerdictSetup(t, gd, fx, url)
	steps := [][]string{{"catalog", "bluebook", "--no-embed"}, {"catalog", "bluebook", "--verdicts", "--concurrency", "1"},
		{"catalog", "bluebook", "--verdicts", "--concurrency", "1"}}
	ps := catPyRun(t, py, "", steps, pyEnv...)
	gs := catGoRun(t, gd, env, lines, steps)
	catCompare(t, steps, py, gd, ps, gs)
	catTables(t, py, gd)
	compareCache(t, py, gd)
	// second round: drop the dates from the cached answers and change one outcome, so --dates reads them again
	// and --verdicts (nothing to fetch) remaps the changed one
	for _, d := range []*tdb{py, gd} {
		cache := filepath.Join(d.WS, "catalogs", "bluebook", "verdicts")
		for _, f := range cachedRecs(cache) {
			rec, _ := readRec(f)
			var keep jdict
			for _, kv := range rec {
				if !strings.HasPrefix(kv.K, "date_") && kv.K != "time_read" && kv.K != "time_printed" {
					keep = append(keep, kv)
				}
			}
			if strings.HasSuffix(f, "7480924.json") {
				keep = keep.set("outcome", "unresolved")
			}
			os.WriteFile(f, []byte(pyJSONText(keep)), 0o644)
		}
	}
	steps2 := [][]string{{"catalog", "bluebook", "--dates", "--concurrency", "1"}, {"catalog", "bluebook", "--dates"},
		{"catalog", "bluebook", "--verdicts", "--limit", "1"}}
	ps = catPyRun(t, py, pyFakeModel(bvReplies), steps2, pyEnv...)
	gs = catGoRun(t, gd, env, lines, steps2)
	catCompare(t, steps2, py, gd, ps, gs)
	catTables(t, py, gd)
	compareCache(t, py, gd)
}

func compareCache(t *testing.T, py, gd *tdb) {
	t.Helper()
	pc := filepath.Join(py.WS, "catalogs", "bluebook", "verdicts")
	gc := filepath.Join(gd.WS, "catalogs", "bluebook", "verdicts")
	pf, _ := filepath.Glob(filepath.Join(pc, "*"))
	gf, _ := filepath.Glob(filepath.Join(gc, "*"))
	var pn, gn []string
	for _, f := range pf {
		pn = append(pn, filepath.Base(f))
	}
	for _, f := range gf {
		gn = append(gn, filepath.Base(f))
	}
	if !reflect.DeepEqual(pn, gn) {
		t.Errorf("cache files: py %v, go %v", pn, gn)
	}
	for _, n := range pn {
		if !strings.HasSuffix(n, ".json") {
			continue
		}
		a, _ := os.ReadFile(filepath.Join(pc, n))
		b, _ := os.ReadFile(filepath.Join(gc, n))
		if !bytes.Equal(a, b) {
			t.Errorf("%s differs:\n py: %s\n go: %s", n, a, b)
		}
	}
	t.Logf("cache: %v", gn)
}

// TestBluebookVerdictsScenarios: a 10073 conclusion box (page 2 not read), a handwritten note the zoomed read
// doesn't confirm, and a page with nothing on it.
func TestBluebookVerdictsScenarios(t *testing.T) {
	old := bvSleepScale
	bvSleepScale = 0
	t.Cleanup(func() { bvSleepScale = old })
	fx := bbVerdictFixture(t)
	srv := rangeServer(t, map[string][]byte{"/download/bluebook/1950s.zip": fx.zipData})
	url := srv.URL + "/download/bluebook/1950s.zip"
	for name, page := range map[string]string{
		"box":         `{"form": "10073", "box_verdict": "Probably Aircraft", "box_confidence": "", "handwritten": "", "date": "3 August, 1952", "time": "0915"}`,
		"unconfirmed": `{"form": "other", "handwritten": "Prob Meteor", "handwritten_confidence": "high", "date": 12, "note": true}`,
		"nothing":     `{"form": "other", "box_verdict": null}`,
	} {
		t.Run(name, func(t *testing.T) {
			replies := []canned{{Needle: "two enlarged parts", Reply: `{"note": "Hoax", "confidence": "high"}`},
				{Needle: "Identify the form and read", Reply: page}}
			py, gd, env, lines, _, pyEnv := catEnvs(t, replies)
			bbVerdictSetup(t, py, fx, url)
			bbVerdictSetup(t, gd, fx, url)
			steps := [][]string{{"catalog", "bluebook", "--no-embed"}, {"catalog", "bluebook", "--verdicts", "--concurrency", "1", "--in-order", "--limit", "3"}}
			ps := catPyRun(t, py, pyFakeModel(replies), steps, pyEnv...)
			gs := catGoRun(t, gd, env, lines, steps)
			catCompare(t, steps, py, gd, ps, gs)
			catTables(t, py, gd)
			compareCache(t, py, gd)
		})
	}
}
