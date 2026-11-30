package dossierchat

// Sightings entered by hand (migration 0017). A manual sighting is a row of sightings like an extracted one, so the
// Atlas, sighting search, the stats and the analysis jobs see it, flagged origin = 'manual'. It belongs to one
// library document, "Researcher's own records" (source manual://sightings, kind manual, in the collection
// "Researcher"), whose single page lists every manual sighting in words: the jobs that join a document and a
// collection find one, and all manual rows count as one source, the researcher. What an extracted row has no
// place for (who entered it and when, the citation, the date's precision, the confidence, the dossier) is in
// manual_sightings, and every change is written to manual_edits.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ManualSource is the source key of the researcher's document.
const ManualSource = "manual://sightings"

// ManualCollection is the collection (slug) the researcher's document is in.
const ManualCollection = "researcher"

// Manual is a sighting entered by hand.
type Manual struct {
	SightingID     int64
	Date, Time     string
	DatePrecision  string // day | month | year | decade | approximate
	Place, Country string
	Lat, Lon       *float64
	GeoPrecision   string // coordinates (given), or the geocoder's precision
	GeoSource      string // "researcher" (given), or where the geocoder found it
	Description    string
	Witnesses      string
	Shape          string
	Duration       string
	Citation       string // text or a URL
	Confidence     string // low | medium | high
	Dossier        string
	AddedBy        string
	AddedAt        time.Time
	UpdatedBy      string
	UpdatedAt      *time.Time
	DocumentID     int64
}

// Precisions are the date precisions a manual sighting may give.
var Precisions = []string{"day", "month", "year", "decade", "approximate"}

// Confidences are the confidence levels.
var Confidences = []string{"low", "medium", "high"}

// Place is where a place name was found.
type Place struct {
	Lat, Lon         float64
	Label, Precision string
	Source           string
}

// Geocode finds a place without the network: coordinates or a grid reference written in the text, then the places
// already looked up (geocache). Installed by internal/clijobs; nil = no geocoding (the row stays unplaced until
// `dixie geocode` places it).
var Geocode func(ctx context.Context, q Querier, place, country string) (*Place, error)

var (
	reDay    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	reMonth  = regexp.MustCompile(`^\d{4}-\d{2}$`)
	reYear   = regexp.MustCompile(`^\d{4}$`)
	reDecade = regexp.MustCompile(`^\d{3}0s$`)
	reYearIn = regexp.MustCompile(`\b(1[0-9]\d\d|20\d\d)`)
)

// DatePrecisionOf is the precision a date's form says: 1964-04-24 day, 1964-04 month, 1964 year, 1960s decade.
func DatePrecisionOf(date string) string {
	switch {
	case reDay.MatchString(date):
		return "day"
	case reMonth.MatchString(date):
		return "month"
	case reYear.MatchString(date):
		return "year"
	case reDecade.MatchString(date):
		return "decade"
	}
	return "approximate"
}

func yearOf(date string) *int {
	if m := reYearIn.FindStringSubmatch(date); m != nil {
		y, _ := strconv.Atoi(m[1])
		return &y
	}
	return nil
}

func oneOf(v string, list []string) bool {
	for _, x := range list {
		if v == x {
			return true
		}
	}
	return false
}

// Check cleans a manual sighting's fields and says what is wrong with it.
func (m *Manual) Check() error {
	sp := func(s string, n int) string { return cutRunes(strings.Join(strings.Fields(s), " "), n) }
	m.Date, m.Time, m.Place, m.Country = sp(m.Date, 40), sp(m.Time, 60), sp(m.Place, 300), sp(m.Country, 80)
	m.Witnesses, m.Shape, m.Duration = sp(m.Witnesses, 300), sp(m.Shape, 80), sp(m.Duration, 80)
	m.Citation = cutRunes(strings.TrimSpace(m.Citation), 2000)
	m.Description = cutRunes(strings.TrimSpace(m.Description), 8000)
	m.Confidence = strings.ToLower(strings.TrimSpace(m.Confidence))
	m.DatePrecision = strings.ToLower(strings.TrimSpace(m.DatePrecision))
	if m.Description == "" {
		return bad("describe what was seen")
	}
	if m.Date == "" && m.Place == "" {
		return bad("give at least a date or a place")
	}
	if m.DatePrecision == "" {
		m.DatePrecision = DatePrecisionOf(m.Date)
		if m.Date == "" {
			m.DatePrecision = ""
		}
	} else if !oneOf(m.DatePrecision, Precisions) {
		return bad("date precision must be one of %s", strings.Join(Precisions, ", "))
	}
	if m.Confidence != "" && !oneOf(m.Confidence, Confidences) {
		return bad("confidence must be low, medium or high")
	}
	if (m.Lat == nil) != (m.Lon == nil) {
		return bad("give both latitude and longitude, or neither")
	}
	if m.Lat != nil && (*m.Lat < -90 || *m.Lat > 90 || *m.Lon < -180 || *m.Lon > 180) {
		return bad("latitude must be within ±90 and longitude within ±180")
	}
	return nil
}

func (m *Manual) values() map[string]any {
	out := map[string]any{"date": m.Date, "date_precision": m.DatePrecision, "time": m.Time, "place": m.Place,
		"country": m.Country, "description": m.Description, "witnesses": m.Witnesses, "shape": m.Shape, "duration": m.Duration,
		"citation": m.Citation, "confidence": m.Confidence}
	if m.Lat != nil {
		out["lat"], out["lon"] = *m.Lat, *m.Lon
	}
	return out
}

// ResearcherDoc is the researcher's document (made, with its collection, when there is none).
func ResearcherDoc(ctx context.Context, q Querier) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, "SELECT id FROM documents WHERE source=$1 ORDER BY id LIMIT 1", ManualSource).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	var coll int64
	err = q.QueryRow(ctx, "SELECT id FROM collections WHERE slug=$1", ManualCollection).Scan(&coll)
	if errors.Is(err, pgx.ErrNoRows) {
		err = q.QueryRow(ctx, `INSERT INTO collections(name, slug, kind, description) VALUES('Researcher', $1, 'research',
			'Sightings and records entered by hand by the researcher or an agent (manual entries, not extracted from a document).')
			ON CONFLICT (slug) DO UPDATE SET slug=EXCLUDED.slug RETURNING id`, ManualCollection).Scan(&coll)
	}
	if err != nil {
		return 0, err
	}
	meta := `{"manual": true, "sightings": {"manual": true, "at": "` + time.Now().UTC().Format(time.RFC3339) + `"}}`
	err = q.QueryRow(ctx, `INSERT INTO documents(title, source, kind, collection_id, created_by, meta, tags)
		VALUES('Researcher''s own records', $1, 'manual', $2, 'you', $3::jsonb, '{manual}') RETURNING id`, ManualSource, coll, meta).Scan(&id)
	if err != nil {
		return 0, err
	}
	_, err = q.Exec(ctx, "INSERT INTO doc_pages(document_id, idx, label, text) VALUES($1, 0, 'manual', '') ON CONFLICT DO NOTHING", id)
	return id, err
}

// manualCols reads a manual sighting (s = sightings, m = manual_sightings).
const manualCols = `s.id, coalesce(s.date, ''), coalesce(s.time_of_day, ''), coalesce(m.date_precision, ''), coalesce(s.location, ''),
	coalesce(s.country, ''), s.lat, s.lon, coalesce(s.geo_precision, ''), coalesce(s.geo_source, ''), s.summary,
	coalesce(s.witnesses, ''), coalesce(s.shape, ''), coalesce(s.duration, ''), m.citation, coalesce(m.confidence, ''),
	coalesce(m.dossier_slug, ''), m.added_by, m.added_at, coalesce(m.updated_by, ''), m.updated_at, s.document_id`

const manualFrom = ` FROM sightings s JOIN manual_sightings m ON m.sighting_id = s.id `

func scanManual(row pgx.Row) (*Manual, error) {
	m := &Manual{}
	var lat, lon *float32
	var doc int32
	if err := row.Scan(&m.SightingID, &m.Date, &m.Time, &m.DatePrecision, &m.Place, &m.Country, &lat, &lon, &m.GeoPrecision,
		&m.GeoSource, &m.Description, &m.Witnesses, &m.Shape, &m.Duration, &m.Citation, &m.Confidence, &m.Dossier, &m.AddedBy,
		&m.AddedAt, &m.UpdatedBy, &m.UpdatedAt, &doc); err != nil {
		return nil, err
	}
	m.DocumentID = int64(doc)
	if lat != nil && lon != nil {
		a, o := float64(*lat), float64(*lon)
		m.Lat, m.Lon = &a, &o
	}
	return m, nil
}

// GetManual is the manual sighting with this id (nil when the sighting isn't one).
func GetManual(ctx context.Context, q Querier, sid int64) (*Manual, error) {
	m, err := scanManual(q.QueryRow(ctx, "SELECT "+manualCols+manualFrom+"WHERE s.id=$1", sid))
	if errors.Is(err, pgx.ErrNoRows) || missingTable(err) {
		return nil, nil
	}
	return m, err
}

// ListManual is every manual sighting, newest first.
func ListManual(ctx context.Context, q Querier) ([]*Manual, error) {
	rows, err := q.Query(ctx, "SELECT "+manualCols+manualFrom+"ORDER BY m.added_at DESC, s.id DESC")
	if missingTable(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Manual, error) { return scanManual(r) })
}

// place sets the coordinates: as given (precision "coordinates", source "researcher"), else from the geocoder.
func (m *Manual) place(ctx context.Context, q Querier) (label string) {
	if m.Lat != nil {
		m.GeoPrecision, m.GeoSource = "coordinates", "researcher"
		return "given by the researcher"
	}
	m.GeoPrecision, m.GeoSource = "", ""
	if Geocode == nil || m.Place == "" && m.Country == "" {
		return ""
	}
	p, err := Geocode(ctx, q, m.Place, m.Country)
	if err != nil || p == nil {
		return ""
	}
	m.Lat, m.Lon = &p.Lat, &p.Lon
	m.GeoPrecision, m.GeoSource = p.Precision, p.Source
	return p.Label
}

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// CreateManual stores a manual sighting entered by `by` (from dossier slug, "" for none) and logs it.
func CreateManual(ctx context.Context, q Querier, m *Manual, slug, by string) error {
	if err := m.Check(); err != nil {
		return err
	}
	doc, err := ResearcherDoc(ctx, q)
	if err != nil {
		return err
	}
	if by == "" {
		by = "you"
	}
	label := m.place(ctx, q)
	var geoSrc, geoPrec, geoLabel any
	if m.Lat != nil {
		geoSrc, geoPrec, geoLabel = m.GeoSource, m.GeoPrecision, cutRunes(label, 300)
	}
	err = q.QueryRow(ctx, `INSERT INTO sightings(document_id, page_idx, date, year, time_of_day, location, country, lat, lon, shape,
		duration, witnesses, summary, quote, quote_located, origin, geo_source, geo_precision, geo_label)
		VALUES($1, 0, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, '', true, 'manual', $13, $14, $15) RETURNING id`,
		doc, nz(m.Date), yearOf(m.Date), nz(m.Time), nz(m.Place), nz(m.Country), m.Lat, m.Lon, nz(m.Shape), nz(m.Duration),
		nz(m.Witnesses), m.Description, geoSrc, geoPrec, geoLabel).Scan(&m.SightingID)
	if err != nil {
		return err
	}
	if err := q.QueryRow(ctx, `INSERT INTO manual_sightings(sighting_id, dossier_slug, date_precision, citation, confidence, added_by)
		VALUES($1, $2, $3, $4, $5, $6) RETURNING added_at`, m.SightingID, nz(slug), nz(m.DatePrecision), m.Citation, nz(m.Confidence),
		by).Scan(&m.AddedAt); err != nil {
		return err
	}
	m.AddedBy, m.Dossier, m.DocumentID = by, slug, doc
	if err := LogEdit(ctx, q, "sighting", m.SightingID, slug, "created", by, nil, m.values()); err != nil {
		return err
	}
	return RewriteResearcherPage(ctx, q)
}

// UpdateManual changes a manual sighting to m's values (by its SightingID) and logs the change.
func UpdateManual(ctx context.Context, q Querier, m *Manual, by string) (*Manual, error) {
	old, err := GetManual(ctx, q, m.SightingID)
	if err != nil || old == nil {
		return nil, err
	}
	if err := m.Check(); err != nil {
		return nil, err
	}
	if by == "" {
		by = "you"
	}
	// a place that changed without new coordinates is geocoded again; coordinates the researcher gave are kept
	if m.Lat == nil && old.Lat != nil && old.GeoSource != "researcher" && m.Place == old.Place && m.Country == old.Country {
		m.Lat, m.Lon, m.GeoPrecision, m.GeoSource = old.Lat, old.Lon, old.GeoPrecision, old.GeoSource
	} else {
		label := m.place(ctx, q)
		if m.Lat != nil {
			q.Exec(ctx, "UPDATE sightings SET geo_label=$2 WHERE id=$1", m.SightingID, nz(cutRunes(label, 300)))
		}
	}
	_, err = q.Exec(ctx, `UPDATE sightings SET date=$2, year=$3, time_of_day=$4, location=$5, country=$6, lat=$7, lon=$8, shape=$9,
		duration=$10, witnesses=$11, summary=$12, geo_source=$13, geo_precision=$14 WHERE id=$1 AND origin='manual'`, m.SightingID,
		nz(m.Date), yearOf(m.Date), nz(m.Time), nz(m.Place), nz(m.Country), m.Lat, m.Lon, nz(m.Shape), nz(m.Duration), nz(m.Witnesses),
		m.Description, nz(m.GeoSource), nz(m.GeoPrecision))
	if err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `UPDATE manual_sightings SET date_precision=$2, citation=$3, confidence=$4, updated_by=$5, updated_at=now()
		WHERE sighting_id=$1`, m.SightingID, nz(m.DatePrecision), m.Citation, nz(m.Confidence), by); err != nil {
		return nil, err
	}
	// the dossier items that stand for it show the new summary
	if _, err := q.Exec(ctx, `UPDATE dossier_items SET title=$2, body=$3, updated_by=$4, updated_at=now() WHERE sighting_id=$1`,
		m.SightingID, SightingTitle(m.Date, m.Place, m.Country), cutRunes(m.Description, 4000), by); err != nil {
		return nil, err
	}
	if err := LogEdit(ctx, q, "sighting", m.SightingID, old.Dossier, "updated", by, old.values(), m.values()); err != nil {
		return nil, err
	}
	if err := RewriteResearcherPage(ctx, q); err != nil {
		return nil, err
	}
	return GetManual(ctx, q, m.SightingID)
}

// DeleteManual deletes a manual sighting (never an extracted one) and logs it.
func DeleteManual(ctx context.Context, q Querier, sid int64, by string) error {
	old, err := GetManual(ctx, q, sid)
	if err != nil || old == nil {
		return err
	}
	if _, err := q.Exec(ctx, "DELETE FROM sightings WHERE id=$1 AND origin='manual'", sid); err != nil {
		return err
	}
	if err := LogEdit(ctx, q, "sighting", sid, old.Dossier, "removed", by, old.values(), nil); err != nil {
		return err
	}
	return RewriteResearcherPage(ctx, q)
}

// Text is the manual sighting in words, as the researcher's document lists it.
func (m *Manual) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Sighting %d, entered by hand (%s, %s). %s.", m.SightingID, AddedByText(m.AddedBy),
		m.AddedAt.UTC().Format("2006-01-02"), SightingTitle(m.Date, m.Place, m.Country))
	if m.Time != "" {
		b.WriteString(" Time: " + m.Time + ".")
	}
	b.WriteString("\n" + m.Description)
	for _, kv := range [][2]string{{"Witnesses", m.Witnesses}, {"Shape", m.Shape}, {"Duration", m.Duration},
		{"Source", m.Citation}, {"Confidence", m.Confidence}} {
		if kv[1] != "" {
			b.WriteString("\n" + kv[0] + ": " + kv[1])
		}
	}
	return b.String()
}

// Markdown is the manual sighting in the dossier's section.
func (m *Manual) Markdown() string {
	var b strings.Builder
	b.WriteString(mdBlock(m.Description) + "\n\n")
	when := m.Date
	if when == "" {
		when = "undated"
	}
	if m.DatePrecision != "" && m.DatePrecision != "day" && m.Date != "" {
		when += " (" + m.DatePrecision + ")"
	}
	if m.Time != "" {
		when += ", " + m.Time
	}
	rows := [][2]string{{"When", when}, {"Where", PlaceText(m.Place, m.Country)}}
	if m.Lat != nil {
		rows = append(rows, [2]string{"Coordinates", fmt.Sprintf("%.4f, %.4f (%s)", *m.Lat, *m.Lon, m.GeoPrecision)})
	}
	rows = append(rows, [][2]string{{"Witnesses", m.Witnesses}, {"Shape", m.Shape}, {"Duration", m.Duration},
		{"Source", m.Citation}, {"Confidence", m.Confidence}}...)
	for _, kv := range rows {
		if v := oneLine(kv[1]); v != "" && v != "undated" || kv[0] == "When" {
			if ValidURL(kv[1]) {
				v = "<" + kv[1] + ">"
			}
			b.WriteString("- **" + kv[0] + ":** " + v + "\n")
		}
	}
	fmt.Fprintf(&b, "- **Sighting:** %d, flagged manual (one report from the source \"Researcher\")\n", m.SightingID)
	return b.String()
}

// RewriteResearcherPage writes the researcher's document's page: every manual sighting in words.
func RewriteResearcherPage(ctx context.Context, q Querier) error {
	var doc int64
	err := q.QueryRow(ctx, "SELECT id FROM documents WHERE source=$1 ORDER BY id LIMIT 1", ManualSource).Scan(&doc)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	all, err := ListManual(ctx, q)
	if err != nil {
		return err
	}
	parts := []string{"Sightings entered by hand by the researcher (or an agent), not extracted from a document. Each is " +
		"flagged as a manual entry wherever sightings are listed."}
	for i := len(all) - 1; i >= 0; i-- {
		parts = append(parts, all[i].Text())
	}
	text := strings.Join(parts, "\n\n")
	if _, err := q.Exec(ctx, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES($1, 0, 'manual', $2)
		ON CONFLICT (document_id, idx) DO UPDATE SET text=EXCLUDED.text`, doc, text); err != nil {
		return err
	}
	_, err = q.Exec(ctx, "UPDATE documents SET updated_at=now() WHERE id=$1", doc)
	return err
}

// ManualFromJSON reads a manual sighting's fields from a decoded JSON object (the page's form, an agent's call).
func ManualFromJSON(o map[string]any) (*Manual, error) {
	s := func(k string) string {
		switch v := o[k].(type) {
		case string:
			return v
		case json.Number:
			return v.String()
		case float64:
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
		return ""
	}
	f := func(k string) (*float64, error) {
		v := strings.TrimSpace(s(k))
		if v == "" {
			return nil, nil
		}
		x, err := strconv.ParseFloat(strings.Replace(v, ",", ".", 1), 64)
		if err != nil {
			return nil, bad("%s must be a number", k)
		}
		return &x, nil
	}
	m := &Manual{Date: s("date"), Time: s("time"), DatePrecision: s("date_precision"), Place: s("place"), Country: s("country"),
		Description: s("description"), Witnesses: s("witnesses"), Shape: s("shape"), Duration: s("duration"), Citation: s("source"),
		Confidence: s("confidence")}
	if m.Citation == "" {
		m.Citation = s("citation")
	}
	var err error
	if m.Lat, err = f("lat"); err != nil {
		return nil, err
	}
	if m.Lon, err = f("lon"); err != nil {
		return nil, err
	}
	return m, nil
}
