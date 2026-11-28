package clijobs

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// skycheck: Python's command (a subprocess on a throwaway database) against the Go port on the same seed: the
// printed lines, every stored sky_checks row (utc, time basis, summary, data) and the job result. With
// DIXIE_PARITY_SOURCE (a profile database's DSN, opened read-only) the seed is ~300 real sightings across
// 1900-2025, all latitudes, times near sunrise and sunset and near Moon and Venus events; otherwise a small
// built-in seed. The data files are the shared ones in ~/.cache/dixie/sky (both sides read the same files).

func seedSky(t *testing.T, d *tdb) int {
	d.exec(t, `INSERT INTO collections(id, name, slug, kind) VALUES (1, 'Sky parity', 'sky-parity', 'records'),
		(2, 'Other', 'other', 'records')`)
	d.exec(t, `INSERT INTO documents(id, title, source, collection_id) VALUES (1, 'sample', 'a.pdf', 1), (2, 'other', 'b.pdf', 2)`)
	src := sourceDB(t)
	if src == nil {
		d.exec(t, `INSERT INTO sightings(id, document_id, date, time_of_day, lat, lon, geo_precision) VALUES
			(1, 1, '1952-07-19', '2140 EDT', 38.9, -77.03, 'place'),
			(2, 1, '1966-03-20', 'evening', 42.33, -83.88, 'place'),
			(3, 1, '1964-04-24', '5:45 p.m.', 34.06, -106.89, 'place'),
			(4, 1, '1979-03-14', 'dawn', 45.76, 4.84, 'region'),
			(5, 1, '1996-01-20', 'dusk', -22.4, -45.4, 'place'),
			(6, 1, '1980-06-21', 'dawn', 78.2, 15.6, 'place'),
			(7, 1, '2004-11-14', '1530Z', 32.7, -117.2, 'country'),
			(8, 1, '1990-10-05', '10 o''clock', -33.9, 151.2, 'place'),
			(9, 1, '2000-09-31', '21:00', 40.0, -100.0, 'place'),
			(10, 1, '1850-01-01', NULL, 40.0, -100.0, 'place'),
			(11, 1, '2012-12-13', NULL, 51.5, -0.12, 'place'),
			(12, 1, '1977-08-12', 'around midnight', 64.8, -147.7, 'place'),
			(13, 1, '1988-04-15', '03:30 GMT', 35.0, 139.0, 'place'),
			(14, 1, '2015-03-08', '2:30 a.m.', 40.7, -74.0, 'place'),
			(15, 1, '2015-11-01', '1:30 a.m.', 40.7, -74.0, 'place'),
			(16, 1, '1957-10-04', '1928 UTC', 45.9, 63.3, 'place'),
			(17, 1, '1997-03-13', '8:15 pm MST', 33.4, -112.0, 'place'),
			(18, 1, '1965-12-09', 'late afternoon', 40.4, -79.9, 'place'),
			(19, 2, '1965-12-09', '4:45 p.m.', 40.4, -79.9, 'place'),
			(20, 1, '2026-01-01', 'night', -77.8, 166.7, 'place'),
			(21, 1, '1961-05-05', 'time unknown', 0.0, -170.0, 'place'),
			(22, 1, '1910-05-18', 'daylight', 10.0, 100.0, 'place'),
			(23, 1, '1947-06-24', '3:00 PM', 46.85, -121.76, 'place')`)
		return 23
	}
	rows, err := src.Query(context.Background(), `
		WITH base AS (
			SELECT s.id, s.date, s.time_of_day, s.lat, s.lon, s.geo_precision, k.data, md5(s.id::text) AS h
			FROM sightings s LEFT JOIN sky_checks k ON k.sighting_id = s.id
			WHERE s.lat IS NOT NULL AND s.date ~ '^\d{4}-\d{2}-\d{2}$'),
		picks AS (
			(SELECT id FROM (SELECT id, row_number() OVER (PARTITION BY substr(date, 1, 3) ORDER BY h) n FROM base
				WHERE date >= '1900' AND date < '2026') x WHERE n <= 15)
			UNION (SELECT id FROM base WHERE abs(lat) > 60 ORDER BY h LIMIT 25)
			UNION (SELECT id FROM base WHERE lat < -10 ORDER BY h LIMIT 30)
			UNION (SELECT id FROM base WHERE (data->>'sun_alt')::float BETWEEN -7 AND 1 ORDER BY h LIMIT 30)
			UNION (SELECT id FROM base WHERE time_of_day ~* 'dawn|dusk|sunset|sunrise|twilight|daybreak' ORDER BY h LIMIT 15)
			UNION (SELECT id FROM base WHERE abs((data->'moon'->>'alt')::float) < 2 ORDER BY h LIMIT 15)
			UNION (SELECT id FROM base WHERE EXISTS (SELECT 1 FROM jsonb_array_elements(data->'bodies') b
				WHERE b->>'name' = 'Venus' AND (b->>'alt')::float < 3) ORDER BY h LIMIT 15)
			UNION (SELECT id FROM base WHERE date >= '1988-05' AND time_of_day ~ '\d' ORDER BY h LIMIT 20)
			UNION (SELECT id FROM base WHERE data IS NULL ORDER BY h LIMIT 4))
		SELECT id, date, time_of_day, lat, lon, geo_precision FROM base WHERE id IN (SELECT id FROM picks) ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id int64
		var date, tod, prec *string
		var lat, lon *float32
		if err := rows.Scan(&id, &date, &tod, &lat, &lon, &prec); err != nil {
			t.Fatal(err)
		}
		d.exec(t, `INSERT INTO sightings(id, document_id, date, time_of_day, lat, lon, geo_precision) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			id, 1+int(id%5/4), date, tod, lat, lon, prec)
		n++
	}
	return n
}

func skyRows(t *testing.T, d *tdb) []map[string]any {
	return rows(t, d, "SELECT sighting_id, utc, time_basis, summary, data FROM sky_checks ORDER BY sighting_id")
}

// skyDiff compares two stored data objects; it returns the differing paths and the largest difference in a
// position (alt/az) value.
func skyDiff(path string, a, b any, out *[]string, maxPos *float64) {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			*out = append(*out, path)
			return
		}
		keys := map[string]bool{}
		for k := range x {
			keys[k] = true
		}
		for k := range y {
			keys[k] = true
		}
		for k := range keys {
			skyDiff(path+"."+k, x[k], y[k], out, maxPos)
		}
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			*out = append(*out, path)
			return
		}
		for i := range x {
			skyDiff(fmt.Sprintf("%s[%d]", path, i), x[i], y[i], out, maxPos)
		}
	case float64:
		y, ok := b.(float64)
		if strings.HasSuffix(path, ".alt") || strings.HasSuffix(path, ".az") || strings.HasSuffix(path, "sun_alt") {
			if ok {
				*maxPos = math.Max(*maxPos, math.Abs(x-y))
			}
		}
		if !ok || x != y {
			*out = append(*out, path)
		}
	default:
		if !reflect.DeepEqual(a, b) {
			*out = append(*out, path)
		}
	}
}

func compareSky(t *testing.T, what string, py, gol []map[string]any) {
	t.Helper()
	if len(py) != len(gol) {
		t.Errorf("%s: %d rows from Python, %d from Go", what, len(py), len(gol))
	}
	byID := map[float64]map[string]any{}
	for _, r := range gol {
		byID[r["sighting_id"].(float64)] = r
	}
	var maxPos float64
	bad, verdicts, zones := 0, 0, 0
	for _, p := range py {
		g, ok := byID[p["sighting_id"].(float64)]
		if !ok {
			t.Errorf("%s: sighting %v only from Python", what, p["sighting_id"])
			continue
		}
		var diffs []string
		skyDiff("data", p["data"], g["data"], &diffs, &maxPos)
		for _, k := range []string{"utc", "time_basis", "summary"} {
			if p[k] != g[k] {
				diffs = append(diffs, k)
			}
		}
		pd, gd := p["data"].(map[string]any), g["data"].(map[string]any)
		if pd["light"] == gd["light"] && p["summary"] == g["summary"] {
			verdicts++
		}
		if p["time_basis"] == g["time_basis"] && p["utc"] == g["utc"] {
			zones++
		}
		if len(diffs) > 0 {
			sort.Strings(diffs)
			bad++
			if bad <= 10 {
				pj, _ := json.Marshal(p)
				gj, _ := json.Marshal(g)
				t.Errorf("%s: sighting %v differs at %v\n py: %s\n go: %s", what, p["sighting_id"], diffs, pj, gj)
			}
		}
	}
	t.Logf("%s: %d rows; %d identical; verdicts (light + summary) agree on %d; time basis and UTC agree on %d; "+
		"largest stored alt/az difference %g°", what, len(py), len(py)-bad, verdicts, zones, maxPos)
}

// describeSample logs what the seed covers.
func describeSample(t *testing.T, d *tdb) {
	r := rows(t, d, `SELECT count(*) AS n, min(substr(s.date, 1, 4)) AS y0, max(substr(s.date, 1, 4)) AS y1,
		count(*) FILTER (WHERE abs(s.lat) > 60) AS high, count(*) FILTER (WHERE s.lat < 0) AS south,
		count(*) FILTER (WHERE k.time_basis ~ 'sunrise|sunset') AS sun_event,
		count(*) FILTER (WHERE (k.data->>'sun_alt')::float BETWEEN -7 AND 1) AS near_horizon_sun,
		count(*) FILTER (WHERE abs((k.data->'moon'->>'alt')::float) < 2) AS moon_on_horizon,
		count(*) FILTER (WHERE EXISTS (SELECT 1 FROM jsonb_array_elements(k.data->'bodies') b WHERE b->>'name' = 'Venus'
			AND (b->>'alt')::float < 3)) AS venus_low,
		count(*) FILTER (WHERE k.time_basis ~ '\[[A-Z][a-z]+/') AS iana_zone,
		count(*) FILTER (WHERE k.time_basis ~ '\[Etc/') AS sea_zone,
		count(*) FILTER (WHERE k.time_basis ~ '\[UTC') AS stated_offset,
		count(*) FILTER (WHERE k.time_basis ~ 'date only') AS date_only
		FROM sky_checks k JOIN sightings s ON s.id = k.sighting_id`)
	b, _ := json.Marshal(r[0])
	t.Logf("sample: %s", b)
}

func TestSkycheckParity(t *testing.T) {
	venvPython(t)
	d := newDB(t)
	n := seedSky(t, d)
	t.Logf("seed: %d sightings", n)

	pyOut := runPython(t, d, "skycheck")
	pyRows := skyRows(t, d)
	d.exec(t, "DELETE FROM sky_checks")
	goOut, _ := runGo(t, d, "skycheck")
	goRows := skyRows(t, d)
	sameLines(t, "skycheck", pyOut, goOut)
	compareSky(t, "skycheck", pyRows, goRows)
	describeSample(t, d)
	if testing.Verbose() {
		t.Logf("python printed:\n%s", pyOut)
	}

	// a context-only redo through the job runner: the result JSON, then the rows again
	d.exec(t, "UPDATE sky_checks SET data = data - 'fireballs' - 'radiosondes'")
	saved := skyRows(t, d)
	pyRes := pyJobResult(t, d, "skycheck", "--only", "fireball,balloon", "--redo", "-c", "sky parity")
	pyRows = skyRows(t, d)
	d.exec(t, "DELETE FROM sky_checks")
	for _, r := range saved {
		js, _ := json.Marshal(r["data"])
		d.exec(t, "INSERT INTO sky_checks(sighting_id, utc, time_basis, summary, data) VALUES ($1, $2, $3, $4, $5)",
			int64(r["sighting_id"].(float64)), r["utc"], r["time_basis"], r["summary"], string(js))
	}
	_, res := runGo(t, d, "skycheck", "--only", "fireball,balloon", "--redo", "-c", "sky parity")
	goRows = skyRows(t, d)
	compareSky(t, "skycheck --only fireball,balloon --redo", pyRows, goRows)
	if g := goJobResult(t, d, res); !reflect.DeepEqual(pyRes, g) {
		t.Errorf("job result differs:\n py: %v\n go: %v", pyRes, g)
	}

	// bad --only
	pyOut = runPython(t, d, "skycheck", "--only", "fireball,ufo")
	goOut, _ = runGo(t, d, "skycheck", "--only", "fireball,ufo")
	sameLines(t, "skycheck --only fireball,ufo", pyOut, goOut)
}

// parse_time on every distinct time text of the source database (or a built-in list), against Python's.
func TestParseTimeParity(t *testing.T) {
	venvPython(t)
	d := newDB(t)
	texts := []string{"", "2130", "10:30 p.m.", "1500 MST", "evening", "1530Z", "0930 zulu", "21h30", "9 o'clock",
		"3 o'clock in the morning", "dawn", "just after sunset", "midnight", "lunchtime", "early morning",
		"late afternoon", "small hours", "after dark", "daytime", "about 8:15 pm Eastern Standard Time",
		"2:56–2:58 p.m. (MDT)", "around 5:38-5:42½ a.m", "9:23–11:50 p.m. (Japan time UTC+9)", "noon CET", "24:10",
		"1250 BST", "23.45", "approx. 7:05", "12 a.m.", "12:30 pm", "between 1 and 2", "  ", "Night of the 5th"}
	if src := sourceDB(t); src != nil {
		rs, err := src.Query(context.Background(), "SELECT DISTINCT time_of_day FROM sightings WHERE time_of_day IS NOT NULL")
		if err != nil {
			t.Fatal(err)
		}
		for rs.Next() {
			var s string
			rs.Scan(&s)
			texts = append(texts, s)
		}
		rs.Close()
	}
	js, _ := json.Marshal(texts)
	code := fmt.Sprintf(`
import json
from dixie.skycheck import parse_time
for s in json.loads(%q):
    h, off, basis = parse_time(s)
    print(json.dumps([h, off, basis]))
`, string(js))
	cmd := pyCmd(context.Background(), t, d, code)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) != len(texts) {
		t.Fatalf("python answered %d of %d", len(lines), len(texts))
	}
	bad := 0
	for i, s := range texts {
		r := parseTime(&s)
		var h, off any
		if r.hours != nil {
			h = *r.hours
		}
		if r.offset != nil {
			off = float64(*r.offset)
		}
		var want []any
		json.Unmarshal([]byte(lines[i]), &want)
		if !reflect.DeepEqual([]any{h, off, r.basis}, want) {
			bad++
			if bad <= 20 {
				t.Errorf("%q: go %v %v %q, python %v", s, h, off, r.basis, want)
			}
		}
	}
	t.Logf("%d time texts, %d differ", len(texts), bad)
}

// Every stored sky check of the source database recomputed in Go (read-only; DIXIE_PARITY_SOURCE and
// DIXIE_PARITY_FULL=1): the sky part (time basis, UTC, Sun, Moon, planets, stars, showers) against what Python
// stored, and the rows a live `skycheck --redo` would change. Launches and the context checks depend on data
// files refreshed since, so they are counted separately.
func TestSkycheckStoredRows(t *testing.T) {
	src := sourceDB(t)
	if src == nil || os.Getenv("DIXIE_PARITY_FULL") == "" {
		t.Skip("needs DIXIE_PARITY_SOURCE and DIXIE_PARITY_FULL=1")
	}
	rs, err := src.Query(context.Background(), `SELECT s.id, s.date, s.time_of_day, s.lat, s.lon, s.geo_precision,
		k.utc, k.time_basis, k.summary, k.data::text FROM sightings s JOIN sky_checks k ON k.sighting_id = s.id
		ORDER BY s.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	n, same, skyDiffs, launchDiffs, summaryDiffs, gone := 0, 0, 0, 0, 0, 0
	keys := map[string]int{}
	ctxDiffs, ctxKeys := 0, map[string]int{}
	for rs.Next() {
		var r skyRow
		var utc *time.Time
		var basis, summary, data string
		if err := rs.Scan(&r.id, &r.date, &r.timeOfDay, &r.lat, &r.lon, &r.geoPrec, &utc, &basis, &summary, &data); err != nil {
			t.Fatal(err)
		}
		n++
		res, err := skyCheck(r)
		if err != nil || res == nil {
			gone++
			if gone <= 5 {
				t.Logf("sighting %d: stored, but Go gives %v %v", r.id, res, err)
			}
			continue
		}
		stored := map[string]any{}
		json.Unmarshal([]byte(data), &stored)
		js, _ := json.Marshal(res.data)
		mine := map[string]any{}
		json.Unmarshal(js, &mine)
		var diffs []string
		var maxPos float64
		for _, k := range []string{"utc", "sun_alt", "light", "moon", "bodies", "showers", "basis", "precision"} {
			skyDiff(k, stored[k], mine[k], &diffs, &maxPos)
		}
		if utc == nil || !utc.Equal(res.utc) {
			diffs = append(diffs, "utc column")
		}
		if basis != res.basis {
			diffs = append(diffs, "time_basis")
		}
		var ld []string
		skyDiff("launches", stored["launches"], mine["launches"], &ld, &maxPos)
		if len(ld) > 0 {
			launchDiffs++
		}
		pyData, err := decodePyJSON([]byte(data))
		if err != nil {
			t.Fatal(err)
		}
		base, _ := summarizeSky(pyData)
		extra, _ := summarizeContext(pyData)
		if extra != "" {
			base += " " + extra + "."
		}
		if summary != base {
			summaryDiffs++
			if summaryDiffs <= 5 {
				t.Logf("sighting %d summary:\n stored: %s\n go:     %s", r.id, summary, base)
			}
		}
		if os.Getenv("DIXIE_PARITY_CONTEXT") != "" {
			c := skyContext(utc.UTC(), float64(*r.lat), float64(*r.lon), basis, contextChecks)
			cj, _ := json.Marshal(c)
			mc := map[string]any{}
			json.Unmarshal(cj, &mc)
			var cd []string
			for k := range mc {
				skyDiff(k, stored[k], mc[k], &cd, &maxPos)
			}
			if len(cd) > 0 {
				ctxDiffs++
				for _, d := range cd {
					ctxKeys[strings.SplitN(d, "[", 2)[0]]++
				}
				if ctxDiffs <= 5 {
					t.Logf("sighting %d context differs at %v", r.id, cd)
				}
			}
		}
		if len(diffs) == 0 {
			same++
		} else {
			skyDiffs++
			for _, d := range diffs {
				keys[strings.SplitN(d, "[", 2)[0]]++
			}
			if skyDiffs <= 10 {
				t.Logf("sighting %d differs at %v (stored basis %q, utc %v; go %q, %v)", r.id, diffs, basis, utc,
					res.basis, res.utc)
			}
		}
	}
	t.Logf("%d stored rows: sky part identical on %d, different on %d (%v), no longer checkable %d; launches "+
		"differ on %d; stored summary different from the one Go writes for the stored data on %d; context checks "+
		"differ on %d (%v)", n, same, skyDiffs, keys, gone, launchDiffs, summaryDiffs, ctxDiffs, ctxKeys)
}

func TestSkycheckRoute(t *testing.T) {
	for _, argv := range [][]string{{"skycheck"}, {"skycheck", "--redo", "-c", "Blue Book"}, {"skycheck", "--only", "weather"},
		{"skycheck", "--bogus"}} {
		if !Route(argv) {
			t.Errorf("Route(%v) = false", argv)
		}
	}
}
