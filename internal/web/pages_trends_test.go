package web

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestTrendsNormalising(t *testing.T) {
	lo, hi := trWilson(8, 10)
	if math.Round(lo*1000) != 490 || math.Round(hi*1000) != 943 {
		t.Errorf("wilson(8, 10) = %v %v", lo, hi)
	}
	if lo, hi := trWilson(0, 0); lo != 0 || hi != 0 {
		t.Error("wilson(0, 0)")
	}
	for in, want := range map[string]string{"Flying saucer": "disc", "cigar-shaped": "cigar / cylinder", "": "",
		"teardrop": "other"} {
		if got := trShapeFamily(in); got != want {
			t.Errorf("shape %q = %q", in, got)
		}
	}
	for _, c := range []struct {
		in   []string
		want string
	}{{[]string{"visual"}, "visual only"}, {[]string{"visual", "radar"}, "visual + 1 instrument type"},
		{[]string{"FLIR", "radar"}, "2+ instrument types"}, {[]string{"camera"}, "instrument only"}, {nil, ""}} {
		if got, _ := trEvidenceBucket(c.in); got != c.want {
			t.Errorf("evidence %v = %q", c.in, got)
		}
	}
	for in, want := range map[string]string{"Kenneth Arnold": "one", "two fishermen": "two or three",
		"five U.S. Army service members": "four or more", "hundreds of people": "four or more",
		"Betty and Barney Hill": "several (not counted)", "P2V3 No. 7 crew": "several (not counted)",
		"unspecified observers": "", "3 pilots": "two or three", "the 4th squadron": "one", "#3 and #4": "several (not counted)",
		"1952 witnesses": "several (not counted)", "Zoë and 12 crew": "four or more"} {
		if got := trWitnessBucket(in); got != want {
			t.Errorf("witnesses %q = %q, want %q", in, got, want)
		}
	}
	if trDecade(1932) != "before 1940" || trDecade(1957) != "1950s" || trDecade(trNone) != "" {
		t.Error("decade")
	}
	if trOutcomeNorm("insufficient_data") != "insufficient data" {
		t.Error("outcome")
	}
	for in, want := range map[string][2]any{"21:30": {"night", 21}, "about 3 pm": {"afternoon", 15},
		"1430 hrs": {"afternoon", 14}, "at dusk": {"evening", trNone}, "unknown": {"", trNone}, "12:15 a.m.": {"night", 0}} {
		if p, h := trPartOfDay(in); p != want[0] || h != want[1] {
			t.Errorf("part of day %q = %q %d", in, p, h)
		}
	}
	for in, want := range map[string]float64{"about five minutes": 300, "two or three minutes": 150, "15 min": 900,
		"half an hour": 1800, "1.5 hours": 5400, "a few seconds": 3} {
		if got, ok := trDurationSeconds(in); !ok || got != want {
			t.Errorf("duration %q = %v %v", in, got, ok)
		}
	}
	if _, ok := trDurationSeconds("brief"); ok {
		t.Error("brief has no duration")
	}
	for in, want := range map[string]string{"3": "3", "two": "2", "several": "several (not counted)", "0": "", "12 or so": "10 or more"} {
		if got := trObjectsBucket(in); got != want {
			t.Errorf("objects %q = %q", in, got)
		}
	}
	if ord, wd, ok := trFullDate("1947-06-24"); !ok || wd != 1 || ord != 710936 {
		t.Errorf("date: %d %d %v", ord, wd, ok)
	}
	if _, _, ok := trFullDate("1947-02-30"); ok {
		t.Error("invalid date accepted")
	}
	if trMonthOf("1952-07") != 7 || trMonthOf("x") != trNone {
		t.Error("month")
	}
	if trGeipanFamily("Méprise avec un ballon") != "balloon / lantern" || trGeipanFamily("rentrée atmosphérique") != "satellite / rocket / debris" {
		t.Error("geipan family")
	}
	if pyRound(0.25, 1) != 0.2 || pyRound(2.675, 2) != 2.67 || pyCommas0(1234.5) != "1,234" {
		t.Error("python rounding")
	}
}

func trTestRows(t *testing.T) []trRow {
	str := func(s string) *string { return &s }
	i64 := func(n int64) *int64 { return &n }
	raws := []trRaw{
		{id: 1, year: i64(1952), coll: "PURSUE", shape: str("disc"), sensors: []string{"visual", "radar"}, witnesses: str("two pilots"),
			kind: str("civilian"), outcome: str("unresolved"), light: str("night"), ndocs: i64(2), eventID: i64(10)},
		{id: 2, year: i64(1957), coll: "PURSUE", shape: str("sphere"), sensors: []string{"visual"}, witnesses: str("a farmer"),
			kind: str("civilian"), outcome: str("resolved"), light: str("night"), ndocs: i64(1), eventID: i64(11)},
		{id: 3, year: i64(1966), coll: "books", shape: str("light"), sensors: []string{"visual"}, witnesses: str("a woman"),
			kind: str("civilian"), outcome: str("unresolved"), light: str("night"), ndocs: i64(2), eventID: i64(10)},
		{id: 4, coll: "books", shape: str(""), sensors: []string{"photo"}, witnesses: str(""), kind: str("civilian"),
			outcome: str("hoax"), light: str("night")},
	}
	out := make([]trRow, len(raws))
	for i := range raws {
		out[i] = trPrepareOne(&raws[i])
	}
	return out
}

func trDecodeJSON(t *testing.T, v grObj) map[string]any {
	var m map[string]any
	if err := json.Unmarshal([]byte(pyDumpsC(v, false)), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTrendsAggregate(t *testing.T) {
	rows := trTestRows(t)
	d := trDecodeJSON(t, trAggregate(rows, "", trNone, trNone, nil, "reports", nil, nil, true))
	if d["n"].(float64) != 4 || d["undated"].(float64) != 1 {
		t.Errorf("n %v undated %v", d["n"], d["undated"])
	}
	if got := pyDumpsC(trAggregate(rows, "", trNone, trNone, nil, "reports", nil, nil, true).get("volume"), false); !strings.HasPrefix(got,
		`[{"decade":"1950s","n":2,"by":{"PURSUE":2}}`) {
		t.Errorf("volume %s", got)
	}
	u := d["unresolved"].(map[string]any)
	if u["k"].(float64) != 2 || u["n"].(float64) != 4 {
		t.Errorf("unresolved %v", u)
	}
	var corro []string
	for _, p := range d["rates"].([]any) {
		if p.(map[string]any)["key"] == "corroboration" {
			for _, r := range p.(map[string]any)["rows"].([]any) {
				corro = append(corro, r.(map[string]any)["label"].(string))
			}
		}
	}
	if strings.Join(corro, "|") != "1 document|2 documents|not grouped into an incident" {
		t.Errorf("corroboration %v", corro)
	}
	f := trDecodeJSON(t, trAggregate(rows, "PURSUE", 1955, 1960, nil, "reports", nil, nil, true))
	if f["n"].(float64) != 1 || f["year_filter"] != true {
		t.Errorf("filtered %v", f["n"])
	}
	inc := trIncidents(rows)
	if len(inc) != 3 || inc[0].nReports != 2 || strings.Join(inc[0].colls, ",") != "PURSUE,books" || inc[0].year != 1952 {
		t.Errorf("incidents %+v", inc[0])
	}
	i := trDecodeJSON(t, trAggregate(rows, "books", trNone, trNone, nil, "incidents", nil, nil, true))
	if i["n"].(float64) != 2 || i["unit"] != "incidents" {
		t.Errorf("incidents view n=%v", i["n"])
	}
}

func TestTrendsRoutes(t *testing.T) {
	ctx := context.Background()
	pool, _, get := anTestServer(t)
	for _, q := range []string{
		`INSERT INTO events(id, date, year, place, country, n_reports, n_documents, n_collections) VALUES
			(7, '1952-07-19', 1952, 'Washington', 'United States', 2, 2, 1)`,
		`INSERT INTO event_sightings(event_id, sighting_id) VALUES (7, 1), (7, 2)`,
		`UPDATE sightings SET sensors = ARRAY['visual','radar'], witnesses = 'two pilots', shape = 'disc' WHERE id = 1`,
		`INSERT INTO sky_checks(sighting_id, time_basis, summary, data) VALUES (1, 'clock', 'Venus low in the west',
			'{"basis": "clock time", "sun_alt": "-20.5", "light": "night", "bodies": [{"name": "Venus", "alt": 10, "mag": -4}],
			  "moon": {"alt": 30, "lit": 80}, "weather": {"status": "checked", "cloudy": true, "precip": false}}')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	code, body := get("/trends")
	if code != 200 {
		t.Fatalf("/trends %d", code)
	}
	mustContain(t, "trends page", body, "<title>Patterns in reported UFO sightings · Test</title>", "<option>UFO books</option>",
		`["UFO books"]`)
	code, body = get("/trends/data")
	if code != 200 {
		t.Fatalf("/trends/data %d %s", code, body)
	}
	var d map[string]any
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	if d["n"].(float64) != 3 || d["corroborated"].(float64) != 2 {
		t.Errorf("n %v corroborated %v", d["n"], d["corroborated"])
	}
	sky := d["more"].(map[string]any)["sky"].(map[string]any)
	if sky["checked"].(float64) != 1 || sky["flags"].([]any)[1].(map[string]any)["k"].(float64) != 1 {
		t.Errorf("sky %v", sky)
	}
	ctxc := d["more"].(map[string]any)["context"].(map[string]any)
	if ctxc["with"].(float64) != 1 {
		t.Errorf("context %v", ctxc)
	}
	_, body = get("/trends/data?m=incidents")
	json.Unmarshal([]byte(body), &d)
	if d["n"].(float64) != 2 || d["reports_total"].(float64) != 3 {
		t.Errorf("incidents n %v", d["n"])
	}
	if code, _ := get("/trends/data?from=1953&c=UFO+books"); code != 200 {
		t.Error("filtered view")
	}
}
