package clijobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// seedLibrary adds two record collections and a book shelf with documents.
func seedLibrary(t *testing.T, d *tdb) {
	d.exec(t, `INSERT INTO collections(id, name, slug, kind) VALUES (1, 'Blue Book', 'blue-book', 'records'),
		(2, 'GEIPAN', 'geipan', 'records'), (3, 'Shelf', 'shelf', 'books')`)
	d.exec(t, `INSERT INTO documents(id, title, source, collection_id, published) VALUES
		(1, 'BB 1952 file', 'a.pdf', 1, '2001-05-01'), (2, 'GEIPAN cases', 'b.csv', 2, '2020'),
		(3, 'Flying Saucers (Keyhoe)', 'c.pdf', 3, 'Henry Holt, 1953'), (4, 'Later book', 'd.pdf', 3, '1974'),
		(5, 'No collection memo', 'e.pdf', NULL, NULL), (6, 'BB 1966 file', 'f.pdf', 1, '2001-05-01')`)
	d.exec(t, "SELECT setval('collections_id_seq', 10), setval('documents_id_seq', 10)")
}

func seedSightings(t *testing.T, d *tdb) {
	seedLibrary(t, d)
	d.exec(t, `INSERT INTO sightings(id, document_id, case_ref, date, year, location, region, country, lat, lon,
		geo_precision, summary, outcome, review) VALUES
		(1, 1, 'GEIPAN 1979-03-12345', '1979-03-14', 1979, 'Lyon', 'Rhône', 'France', 45.76, 4.84, 'place', 'light over Lyon', 'unexplained', NULL),
		(2, 2, 'geipan 1979 03 12345', '1979-03-14', 1979, 'near Lyon (the bridge)', NULL, 'France', NULL, NULL, NULL, 'a long summary of the light seen over the city', 'D', NULL),
		(3, 1, 'Incident 4', '1952-07-19', 1952, 'Washington, D.C.', 'District of Columbia', 'United States', 38.9, -77.03, 'place', 'radar returns', 'radar', NULL),
		(4, 6, 'Incident 4', '1952-07-19', 1952, 'Andrews AFB', 'Maryland', 'United States', 38.81, -76.87, 'place', 'radar returns at Andrews', 'unexplained', NULL),
		(5, 3, NULL, '1952-07-19', 1952, '5 miles north of Washington', NULL, 'United States', NULL, NULL, 'region', 'Keyhoe retells the radar case', 'unexplained', NULL),
		(6, 4, NULL, '1952-07-19', 1952, 'over Washington', NULL, 'United States', 39.0, -77.0, 'region', 'later retelling', NULL, NULL),
		(7, 1, '4AF-1208-I', '1966-03-20', 1966, 'Dexter, Michigan', 'Michigan', 'United States', 42.33, -83.88, 'place', 'swamp gas', 'swamp gas', NULL),
		(8, 6, '4AF 1208 I', '1966-03-21', 1966, 'Hillsdale', 'Michigan', 'United States', 41.92, -84.63, 'place', 'college dorm', 'swamp gas', NULL),
		(9, 6, '4AF-1208-I', '1966', 1966, 'Michigan', 'Michigan', 'United States', NULL, NULL, 'region', 'file cover', NULL, NULL),
		(10, 2, 'GEIPAN 1980-01-00777', '1980-01', 1980, 'Brest', NULL, 'France', NULL, NULL, NULL, 'vague', NULL, NULL),
		(11, 1, 'GEIPAN 1980-01-00777', NULL, NULL, 'Brest', NULL, 'France', NULL, NULL, NULL, 'no date', NULL, NULL),
		(12, 5, NULL, '1964-04-24', 1964, 'Socorro, New Mexico', 'New Mexico', 'USA', 34.06, -106.89, 'place', 'Zamora', 'unexplained', NULL),
		(13, 3, NULL, '1964-04-24', 1964, 'Socorro', 'New Mexico', 'USA', 34.2, -106.5, 'region', 'Zamora retold', NULL, NULL),
		(14, 4, NULL, '1964-04-24', 1964, 'the area of Socorro', NULL, 'USA', NULL, NULL, NULL, 'another', 'hoax', NULL),
		(15, 2, NULL, '1964-04-24', 1964, 'Socorro', NULL, 'USA', NULL, NULL, NULL, 'dropped row', NULL, 'dropped'),
		(16, 1, NULL, '1957-11-02', 1957, 'Levelland, Texas', 'Texas', 'United States', 33.58, -102.38, 'place', 'engines stalled', NULL, NULL),
		(17, 6, NULL, '1957-11-02', 1957, 'Lubbock, Texas', 'Texas', 'United States', 33.58, -101.85, 'place', 'lights near Lubbock', NULL, NULL),
		(18, 5, NULL, '1957-11-02', 1957, 'Texas', 'Texas', 'United States', 31.0, -100.0, 'region', 'state only', NULL, NULL),
		(19, 2, NULL, '1990-02-30', 1990, 'Nowhere', NULL, NULL, NULL, NULL, NULL, 'bad date', NULL, NULL),
		(20, 1, NULL, ' 1947-07-04 ', 1947, 'Portland, Oregon', 'Oregon', 'United States', 45.5, -122.6, 'place', 'discs', NULL, NULL),
		(21, 6, NULL, '1947-07-04', 1947, 'Vancouver', 'Washington', 'United States', 45.6, -122.7, 'place', 'discs seen', NULL, NULL),
		(22, 3, NULL, '1947-07-04', 0, 'Portland', NULL, 'United States', NULL, NULL, NULL, 'Keyhoe on Portland', NULL, NULL),
		(23, 4, NULL, '2004-11-14', 2004, 'off San Diego (USS Nimitz)', NULL, 'United States', NULL, NULL, 'none', 'tic tac', NULL, NULL),
		(24, 5, NULL, '2004-11-14', 2004, 'San Diego', NULL, 'United States', NULL, NULL, NULL, 'Nimitz memo', NULL, NULL),
		(25, 2, NULL, '1954-10-02', 1954, 'Marseille', NULL, 'France', 43.3, 5.37, 'place', 'one', NULL, NULL),
		(26, 2, NULL, '1954-10-02', 1954, 'Toulon', NULL, 'France', 43.12, 5.93, 'place', 'two', NULL, NULL)`)
	d.exec(t, "SELECT setval('sightings_id_seq', 100)")
	// a model said these two are one incident
	d.exec(t, `INSERT INTO event_reviews(a, b, same, model) VALUES (25, 26, true, 'test'), (1, 12, false, 'test')`)
}

// copySample copies a few hundred real sightings (and their documents and collections) from the source
// database (read-only) into d: whole days, so the grouping has something to group.
func copySample(t *testing.T, d *tdb, limit int) bool {
	src := sourceDB(t)
	if src == nil {
		return false
	}
	ctx := context.Background()
	copyQuery := func(table, sql string, args ...any) {
		rs, err := src.Query(ctx, "SELECT to_jsonb(x)::text FROM ("+sql+") x", args...)
		if err != nil {
			t.Fatal(err)
		}
		var docs []string
		for rs.Next() {
			var s string
			rs.Scan(&s)
			docs = append(docs, s)
		}
		rs.Close()
		for _, j := range docs {
			var m map[string]any
			json.Unmarshal([]byte(j), &m)
			cols := strings.Join(sortedKeys(m), ", ")
			d.exec(t, fmt.Sprintf("INSERT INTO %s (%s) SELECT %s FROM jsonb_populate_record(NULL::%s, $1::jsonb) ON CONFLICT DO NOTHING",
				table, cols, cols, table), j)
		}
	}
	// days with several reports, and case references seen more than once, up to `limit` rows
	ids := `WITH days AS (SELECT date FROM sightings WHERE date ~ '^\d{4}-\d{2}-\d{2}$' GROUP BY date
			HAVING count(*) BETWEEN 2 AND 25 AND count(DISTINCT document_id) >= 2 ORDER BY md5(date) LIMIT 80),
		refs AS (SELECT case_ref FROM sightings WHERE case_ref IS NOT NULL GROUP BY case_ref HAVING count(*) > 1
			ORDER BY md5(case_ref) LIMIT 40)
		SELECT id FROM sightings WHERE date IN (SELECT date FROM days) OR case_ref IN (SELECT case_ref FROM refs)
		ORDER BY id LIMIT $1`
	copyQuery("collections", `SELECT * FROM collections WHERE id IN (SELECT d.collection_id FROM documents d
		JOIN sightings s ON s.document_id=d.id WHERE s.id IN (`+ids+`))`, limit)
	copyQuery("documents", `SELECT id, title, source, created_at, collection_id, published, author, kind FROM documents
		WHERE id IN (SELECT document_id FROM sightings WHERE id IN (`+ids+`))`, limit)
	copyQuery("sightings", `SELECT id, document_id, page_idx, case_ref, date, year, time_of_day, location, region, country,
		lat, lon, summary, outcome, explanation, quote, geo_label, geo_precision, geo_source, review
		FROM sightings WHERE id IN (`+ids+`)`, limit)
	copyQuery("event_reviews", `SELECT * FROM event_reviews WHERE a IN (`+ids+`) AND b IN (`+ids+`)`, limit)
	d.exec(t, "SELECT setval('sightings_id_seq', (SELECT max(id) + 1 FROM sightings))")
	return true
}

func eventsSnapshot(t *testing.T, d *tdb) []map[string]any {
	return rows(t, d, `SELECT e.*, (SELECT array_agg(sighting_id ORDER BY sighting_id) FROM event_sightings
		WHERE event_id = e.id) AS members FROM events e`)
}

func memberKey(r map[string]any) string { return fmt.Sprint(r["members"]) }

func testEventsParity(t *testing.T, d *tdb) {
	reset := func() { d.exec(t, "TRUNCATE events RESTART IDENTITY CASCADE") }
	reset()
	pyOut := runPython(t, d, "events")
	py := eventsSnapshot(t, d)
	pyShow := runPython(t, d, "events", "--show", "40")
	pyCross := runPython(t, d, "events", "--show", "10", "--cross")
	reset()
	goOut, res := runGo(t, d, "events")
	t.Logf("%s", goOut)
	gol := eventsSnapshot(t, d)
	goShow, _ := runGo(t, d, "events", "--show", "40")
	goCross, _ := runGo(t, d, "events", "--show", "10", "--cross")
	if len(py) == 0 {
		t.Fatal("no events built")
	}
	sameRows(t, "events", py, gol, memberKey, "built_at")
	sameLines(t, "events", pyOut, goOut)
	sameLines(t, "events --show", pyShow, goShow)
	sameLines(t, "events --show --cross", pyCross, goCross)
	// the stored job result
	reset()
	pyRes := pyJobResult(t, d, "events")
	if g := goJobResult(t, d, res); fmt.Sprint(pyRes) != fmt.Sprint(g) {
		t.Errorf("job result:\n py %v\n go %v", pyRes, g)
	}
}

func TestEventsParity(t *testing.T) {
	d := newDB(t)
	seedSightings(t, d)
	testEventsParity(t, d)
}

// TestEventsParityRealSample: DIXIE_PARITY_SOURCE=postgresql://…/dixie copies a sample of the real sightings
// (read-only) into a throwaway database and compares there.
func TestEventsParityRealSample(t *testing.T) {
	d := newDB(t)
	if !copySample(t, d, 800) {
		t.Skip("DIXIE_PARITY_SOURCE not set")
	}
	var n int
	d.Pool.QueryRow(context.Background(), "SELECT count(*) FROM sightings").Scan(&n)
	t.Logf("%d real sightings copied", n)
	testEventsParity(t, d)
}

func TestCaseKeyAndPlaceKey(t *testing.T) {
	s := func(v string) *string { return &v }
	for in, want := range map[string]string{"GEIPAN 1979-03-12345": "geipan19790312345", "Incident 4": "",
		"Case 17": "", "case no. 12345": "no12345", "4AF-1208-I": "4af1208i", "item 3a": "", "AB12": ""} {
		if got := caseKey(s(in)); got != want {
			t.Errorf("caseKey(%q) = %q, want %q", in, got, want)
		}
	}
	r := &sighting{location: s("near Alice, Texas (the Smith farm)"), region: s("Texas"), country: s("United States")}
	if got := placeKey(r); got != "alice|united states" {
		t.Errorf("placeKey = %q", got)
	}
	if got := cleanPlace("5 miles north of Socorro, New Mexico."); got != "Socorro, New Mexico" {
		t.Errorf("cleanPlace = %q", got)
	}
}
