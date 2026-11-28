package web

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

func TestAtlasPage(t *testing.T) {
	if _, err := worldJSON(); err != nil {
		t.Skip("world outlines not available:", err)
	}
	ctx := context.Background()
	pool, _, get := anTestServer(t)
	for _, q := range []string{
		`UPDATE sightings SET lat = 38.8951234, lon = -77.0364, geo_precision = 'place', source_class = 'D' WHERE id = 1`,
		`INSERT INTO sky_checks(sighting_id, time_basis, summary, data) VALUES (1, 'clock', 'Venus low in the west', '{"light": "night"}')`,
		`INSERT INTO flap_runs(created_at, params, n_points, n_flaps, notes) VALUES(now(), '{}', 1, 1, '{}')`,
		`INSERT INTO flaps(run_id, name, description, named_by, start_date, end_date, days, lat, lon, radius_km, place, country,
			n_reports, n_incidents, n_documents, n_sources, kind, expected, ratio, p, source_wide, stats) VALUES
			(1, 'Washington 1952', '', 'model', '1952-07-19', '1952-07-27', 9, 38.9, -77.0, 40, 'Washington', 'United States',
			 2, 1, 1, 1, 'multi-source', 0.25, 8, 0.0000123, 5, '{}')`,
		`INSERT INTO flap_reports(flap_id, sighting_id) VALUES (1, 2), (1, 1)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	code, body := get("/atlas")
	if code != 200 {
		t.Fatalf("/atlas %d", code)
	}
	mustContain(t, "atlas", body, "<title>Test Atlas</title>", atlasTokenSlot, atlasOnlySlot, `"cols":["id","date"`)
	m := regexp.MustCompile(`<script id="atlas-data" type="application/json">(.*?)</script>`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no atlas data")
	}
	var data struct {
		Rows        [][]any           `json:"rows"`
		Collections []string          `json:"collections"`
		Docs        map[string]string `json:"docs"`
	}
	if err := json.Unmarshal([]byte(m[1]), &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Rows) != 3 || data.Docs["1"] != "A book" || data.Collections[0] != "UFO books" {
		t.Fatalf("data %+v", data)
	}
	r0 := data.Rows[0] // 1952 first
	if r0[0].(float64) != 1 || r0[3].(float64) != 38.8951 || r0[8] != "unexplained" || r0[16].(float64) != 1 || r0[17] != "night" {
		t.Errorf("row %v", r0)
	}
	if data.Rows[1][8] != "explained" || data.Rows[1][16] != nil {
		t.Errorf("row 2 %v", data.Rows[1])
	}
	_, body = get("/atlas?d=1950s")
	mustContain(t, "decade filter", body, `<script id="atlas-only" type="application/json">{"ids":[1,2],"label":"1950s","back":{}}</script>`)
	_, body = get("/atlas?flap=1")
	mustContain(t, "flap filter", body, `{"ids":[1,2],"label":"flap: Washington 1952","back":{}}`)
	_, body = get("/atlas?c=UFO+books&from=1953&k=evidence&v=x")
	mustContain(t, "rate filter", body, `"label":"collection UFO books · years 1953–… · Sensors: x (with a stated outcome)","back":{"c":"UFO books","from":"1953"}`)
	if strings.Count(body, `id="atlas-only"`) != 1 {
		t.Error("one selection slot")
	}
}
