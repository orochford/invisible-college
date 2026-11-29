package creatures

// The physical evidence register (migrations/0010): evidence_items with their report links, chain of custody,
// laboratory tests and attached library pages. The pages (/evidence) and the tools (evidence_search, evidence_get,
// evidence_add) use it.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// EvidenceKinds are the kinds of item, in display order.
var EvidenceKinds = []string{"footprint", "cast", "hair", "dna", "scat", "photo", "video", "audio", "specimen", "other"}

// EvidenceKindLabel is a kind for display.
var EvidenceKindLabel = map[string]string{"footprint": "Footprint or trackway", "cast": "Cast", "hair": "Hair or fur",
	"dna": "DNA sample", "scat": "Scat", "photo": "Photograph", "video": "Film or video", "audio": "Sound recording",
	"specimen": "Specimen or remains", "other": "Other"}

// EvidenceStatuses are the examination statuses, in display order.
var EvidenceStatuses = []string{"unexamined", "inconclusive", "misidentified", "hoax", "unknown after examination"}

// EvidenceStatusHelp says what each status means.
var EvidenceStatusHelp = map[string]string{
	"unexamined":                "no examination on record",
	"inconclusive":              "examined, with no firm result either way",
	"misidentified":             "examined and found to be a known animal, person or object",
	"hoax":                      "shown to be fabricated",
	"unknown after examination": "examined, and the examiners could not match it to anything known",
}

// CustodyActions are the steps of a chain of custody.
var CustodyActions = []string{"collected", "transferred", "sampled", "returned", "lost", "other"}

// EvidenceItem is one evidence_items row with its counts.
type EvidenceItem struct {
	ID                 int64    `json:"id,omitempty"`
	Kind               string   `json:"kind"`
	Title              string   `json:"title"`
	Description        string   `json:"description"`
	CreatureID         *int64   `json:"creature_id"`
	CreatureName       string   `json:"creature_name,omitempty"`
	CollectedOn        *string  `json:"collected_on"`
	CollectedYear      *int     `json:"collected_year"`
	CollectedUncertain bool     `json:"collected_uncertain"`
	Place              *string  `json:"place"`
	Lat, Lon           *float64 `json:"-"`
	CollectedBy        *string  `json:"collected_by"`
	HeldBy             *string  `json:"held_by"`
	CatalogueNo        *string  `json:"catalogue_no"`
	LengthCM, WidthCM  *float64 `json:"-"`
	Measurements       *string  `json:"measurements"`
	DermalRidges       *string  `json:"dermal_ridges"`
	Status             string   `json:"status"`
	IdentifiedAs       *string  `json:"identified_as"`
	HoaxSource         *string  `json:"hoax_source"`
	StatusNotes        *string  `json:"status_notes"`
	CreatedBy          string   `json:"created_by,omitempty"`
	// counts (ListEvidence and GetEvidence fill them)
	Custody, Tests, Reports, Sources int64
}

// Custody is one step of an item's chain of custody.
type Custody struct {
	ID         int64
	OnDate     *string
	Year       *int
	Action     string
	From, To   *string
	Note       string
	DocumentID *int64
	DocTitle   *string
	PageIdx    *int64
	CreatedBy  string
}

// LabTest is one examination of an item.
type LabTest struct {
	ID                         int64
	Lab, Method, Result        string
	TestedOn                   *string
	Year                       *int
	IdentifiedAs, PublishedRef *string
	DocumentID                 *int64
	DocTitle                   *string
	PageIdx                    *int64
	CreatedBy                  string
}

// ItemSource is a library document (and page) attached to an item.
type ItemSource struct {
	ID         int64
	DocumentID int64
	DocTitle   string
	PageIdx    *int64
	Note       string
}

// ItemReport is a sighting report an item belongs to.
type ItemReport struct {
	SightingID int64
	Date       *string
	Summary    string
}

// EvidenceDetail is an item with everything attached to it.
type EvidenceDetail struct {
	EvidenceItem
	Chain  []Custody
	Tested []LabTest
	Docs   []ItemSource
	Linked []ItemReport
}

const evCols = `e.id, e.kind, e.title, e.description, e.creature_id, coalesce(c.name, ''), e.collected_on, e.collected_year,
	e.collected_uncertain, e.place, e.lat, e.lon, e.collected_by, e.held_by, e.catalogue_no, e.length_cm::float8,
	e.width_cm::float8, e.measurements, e.dermal_ridges, e.status, e.identified_as, e.hoax_source, e.status_notes,
	e.created_by,
	(SELECT count(*) FROM evidence_custody x WHERE x.item_id = e.id),
	(SELECT count(*) FROM evidence_tests x WHERE x.item_id = e.id),
	(SELECT count(*) FROM evidence_reports x WHERE x.item_id = e.id),
	(SELECT count(*) FROM evidence_sources x WHERE x.item_id = e.id)`

func scanEvidence(row pgx.Row) (*EvidenceItem, error) {
	var e EvidenceItem
	err := row.Scan(&e.ID, &e.Kind, &e.Title, &e.Description, &e.CreatureID, &e.CreatureName, &e.CollectedOn,
		&e.CollectedYear, &e.CollectedUncertain, &e.Place, &e.Lat, &e.Lon, &e.CollectedBy, &e.HeldBy, &e.CatalogueNo,
		&e.LengthCM, &e.WidthCM, &e.Measurements, &e.DermalRidges, &e.Status, &e.IdentifiedAs, &e.HoaxSource,
		&e.StatusNotes, &e.CreatedBy, &e.Custody, &e.Tests, &e.Reports, &e.Sources)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// EvidenceFilter narrows ListEvidence.
type EvidenceFilter struct {
	Q, Kind, Status string
	CreatureID      int64
	SightingID      int64
	Limit           int
}

// ListEvidence is the register, oldest collected first (undated last).
func ListEvidence(ctx context.Context, db DB, f EvidenceFilter) ([]EvidenceItem, error) {
	cond := []string{"true"}
	var args []any
	add := func(sql string, v any) {
		args = append(args, v)
		cond = append(cond, strings.ReplaceAll(sql, "?", "$"+strconv.Itoa(len(args))))
	}
	if q := strings.TrimSpace(f.Q); q != "" {
		add(`(e.title ILIKE ? OR e.description ILIKE ? OR coalesce(e.place, '') ILIKE ? OR coalesce(e.collected_by, '') ILIKE ?
			OR coalesce(e.held_by, '') ILIKE ? OR coalesce(e.identified_as, '') ILIKE ? OR coalesce(c.name, '') ILIKE ?)`,
			"%"+likeEscape(q)+"%")
	}
	if f.Kind != "" {
		add("e.kind = ?", f.Kind)
	}
	if f.Status != "" {
		add("e.status = ?", f.Status)
	}
	if f.CreatureID != 0 {
		add("e.creature_id = ?", f.CreatureID)
	}
	if f.SightingID != 0 {
		add("EXISTS (SELECT 1 FROM evidence_reports r WHERE r.item_id = e.id AND r.sighting_id = ?)", f.SightingID)
	}
	sql := "SELECT " + evCols + " FROM evidence_items e LEFT JOIN creatures c ON c.id = e.creature_id WHERE " +
		strings.Join(cond, " AND ") + " ORDER BY e.collected_year NULLS LAST, e.collected_on NULLS LAST, e.id"
	if f.Limit > 0 {
		sql += " LIMIT " + strconv.Itoa(f.Limit)
	}
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EvidenceItem
	for rows.Next() {
		e, err := scanEvidence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// GetEvidence is one item with its chain of custody, tests, documents and reports (nil when there is none).
func GetEvidence(ctx context.Context, db DB, id int64) (*EvidenceDetail, error) {
	e, err := scanEvidence(db.QueryRow(ctx, "SELECT "+evCols+
		" FROM evidence_items e LEFT JOIN creatures c ON c.id = e.creature_id WHERE e.id=$1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d := &EvidenceDetail{EvidenceItem: *e}
	rows, err := db.Query(ctx, `SELECT x.id, x.on_date, x.year, x.action, x.from_holder, x.to_holder, x.note, x.document_id,
		d.title, x.page_idx, x.created_by FROM evidence_custody x LEFT JOIN documents d ON d.id = x.document_id
		WHERE x.item_id=$1 ORDER BY x.year NULLS LAST, x.on_date NULLS LAST, x.id`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c Custody
		if err := rows.Scan(&c.ID, &c.OnDate, &c.Year, &c.Action, &c.From, &c.To, &c.Note, &c.DocumentID, &c.DocTitle,
			&c.PageIdx, &c.CreatedBy); err != nil {
			rows.Close()
			return nil, err
		}
		d.Chain = append(d.Chain, c)
	}
	rows.Close()
	rows, err = db.Query(ctx, `SELECT x.id, x.lab, x.method, x.result, x.tested_on, x.year, x.identified_as, x.published_ref,
		x.document_id, d.title, x.page_idx, x.created_by FROM evidence_tests x LEFT JOIN documents d ON d.id = x.document_id
		WHERE x.item_id=$1 ORDER BY x.year NULLS LAST, x.tested_on NULLS LAST, x.id`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var t LabTest
		if err := rows.Scan(&t.ID, &t.Lab, &t.Method, &t.Result, &t.TestedOn, &t.Year, &t.IdentifiedAs, &t.PublishedRef,
			&t.DocumentID, &t.DocTitle, &t.PageIdx, &t.CreatedBy); err != nil {
			rows.Close()
			return nil, err
		}
		d.Tested = append(d.Tested, t)
	}
	rows.Close()
	rows, err = db.Query(ctx, `SELECT x.id, x.document_id, d.title, x.page_idx, x.note FROM evidence_sources x
		JOIN documents d ON d.id = x.document_id WHERE x.item_id=$1 ORDER BY x.id`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var s ItemSource
		if err := rows.Scan(&s.ID, &s.DocumentID, &s.DocTitle, &s.PageIdx, &s.Note); err != nil {
			rows.Close()
			return nil, err
		}
		d.Docs = append(d.Docs, s)
	}
	rows.Close()
	rows, err = db.Query(ctx, `SELECT s.id, s.date, s.summary FROM evidence_reports r JOIN sightings s ON s.id = r.sighting_id
		WHERE r.item_id=$1 ORDER BY s.year NULLS LAST, s.id`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r ItemReport
		if err := rows.Scan(&r.SightingID, &r.Date, &r.Summary); err != nil {
			rows.Close()
			return nil, err
		}
		d.Linked = append(d.Linked, r)
	}
	rows.Close()
	return d, nil
}

// EvidenceTier is the curator's evidence tier for an item: 1 (primary record) when it has a chain of custody and
// a test with a report (a library document or a published reference); otherwise 0 (not graded here).
func (d *EvidenceDetail) Tier() int {
	if len(d.Chain) == 0 {
		return 0
	}
	for _, t := range d.Tested {
		if t.DocumentID != nil || (t.PublishedRef != nil && *t.PublishedRef != "") {
			return 1
		}
	}
	return 0
}

func evIn(v string, list []string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// Check says what is wrong with an item before it is stored (nil when it is fine).
func (e *EvidenceItem) Check() error {
	if strings.TrimSpace(e.Title) == "" {
		return fmt.Errorf("an item needs a title")
	}
	if e.Kind == "" {
		e.Kind = "other"
	}
	if !evIn(e.Kind, EvidenceKinds) {
		return fmt.Errorf("unknown kind %q (one of: %s)", e.Kind, strings.Join(EvidenceKinds, ", "))
	}
	if e.Status == "" {
		e.Status = "unexamined"
	}
	if !evIn(e.Status, EvidenceStatuses) {
		return fmt.Errorf("unknown status %q (one of: %s)", e.Status, strings.Join(EvidenceStatuses, ", "))
	}
	if e.Status == "misidentified" && evBlank(e.IdentifiedAs) {
		return fmt.Errorf("a misidentified item needs what it was identified as")
	}
	if e.Status == "hoax" && evBlank(e.HoaxSource) {
		return fmt.Errorf("a hoax needs its source: who showed it to be one, and where")
	}
	if e.CollectedYear == nil && e.CollectedOn != nil {
		e.CollectedYear = YearOf(*e.CollectedOn)
	}
	return nil
}

func evBlank(s *string) bool { return s == nil || strings.TrimSpace(*s) == "" }

// YearOf is the first plausible year (three or four digits) in a date text, or nil.
func YearOf(s string) *int {
	n, digits := 0, 0
	for i, r := range s + " " {
		if r >= '0' && r <= '9' {
			n, digits = n*10+int(r-'0'), digits+1
			continue
		}
		if digits >= 3 && digits <= 4 {
			y := n
			if strings.Contains(strings.ToLower(s[i:]), "bce") || strings.Contains(strings.ToLower(s[i:]), " bc") {
				y = -y
			}
			return &y
		}
		n, digits = 0, 0
	}
	return nil
}

// InsertEvidence adds an item.
func InsertEvidence(ctx context.Context, db DB, e *EvidenceItem) error {
	if err := e.Check(); err != nil {
		return err
	}
	if e.CreatedBy == "" {
		e.CreatedBy = "you"
	}
	return db.QueryRow(ctx, `INSERT INTO evidence_items(kind, title, description, creature_id, collected_on, collected_year,
		collected_uncertain, place, lat, lon, collected_by, held_by, catalogue_no, length_cm, width_cm, measurements,
		dermal_ridges, status, identified_as, hoax_source, status_notes, created_by)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22) RETURNING id`,
		e.Kind, strings.TrimSpace(e.Title), e.Description, e.CreatureID, e.CollectedOn, e.CollectedYear, e.CollectedUncertain,
		e.Place, e.Lat, e.Lon, e.CollectedBy, e.HeldBy, e.CatalogueNo, e.LengthCM, e.WidthCM, e.Measurements, e.DermalRidges,
		e.Status, e.IdentifiedAs, e.HoaxSource, e.StatusNotes, e.CreatedBy).Scan(&e.ID)
}

// UpdateEvidence stores an edited item (every field).
func UpdateEvidence(ctx context.Context, db DB, e *EvidenceItem) error {
	if err := e.Check(); err != nil {
		return err
	}
	tag, err := db.Exec(ctx, `UPDATE evidence_items SET kind=$2, title=$3, description=$4, creature_id=$5, collected_on=$6,
		collected_year=$7, collected_uncertain=$8, place=$9, lat=$10, lon=$11, collected_by=$12, held_by=$13, catalogue_no=$14,
		length_cm=$15, width_cm=$16, measurements=$17, dermal_ridges=$18, status=$19, identified_as=$20, hoax_source=$21,
		status_notes=$22, updated_at=now() WHERE id=$1`,
		e.ID, e.Kind, strings.TrimSpace(e.Title), e.Description, e.CreatureID, e.CollectedOn, e.CollectedYear,
		e.CollectedUncertain, e.Place, e.Lat, e.Lon, e.CollectedBy, e.HeldBy, e.CatalogueNo, e.LengthCM, e.WidthCM,
		e.Measurements, e.DermalRidges, e.Status, e.IdentifiedAs, e.HoaxSource, e.StatusNotes)
	if err == nil && tag.RowsAffected() == 0 {
		err = fmt.Errorf("no evidence item %d", e.ID)
	}
	return err
}

// AddCustody adds a step to an item's chain of custody.
func AddCustody(ctx context.Context, db DB, itemID int64, c Custody) (int64, error) {
	if c.Action == "" {
		c.Action = "transferred"
	}
	if !evIn(c.Action, CustodyActions) {
		return 0, fmt.Errorf("unknown custody action %q (one of: %s)", c.Action, strings.Join(CustodyActions, ", "))
	}
	if c.Year == nil && c.OnDate != nil {
		c.Year = YearOf(*c.OnDate)
	}
	if c.CreatedBy == "" {
		c.CreatedBy = "you"
	}
	var id int64
	err := db.QueryRow(ctx, `INSERT INTO evidence_custody(item_id, on_date, year, action, from_holder, to_holder, note,
		document_id, page_idx, created_by) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id`,
		itemID, c.OnDate, c.Year, c.Action, c.From, c.To, c.Note, c.DocumentID, c.PageIdx, c.CreatedBy).Scan(&id)
	return id, err
}

// AddTest adds an examination of an item.
func AddTest(ctx context.Context, db DB, itemID int64, t LabTest) (int64, error) {
	if strings.TrimSpace(t.Lab) == "" && strings.TrimSpace(t.Method) == "" {
		return 0, fmt.Errorf("a test needs the lab or the method")
	}
	if t.Year == nil && t.TestedOn != nil {
		t.Year = YearOf(*t.TestedOn)
	}
	if t.CreatedBy == "" {
		t.CreatedBy = "you"
	}
	var id int64
	err := db.QueryRow(ctx, `INSERT INTO evidence_tests(item_id, lab, method, tested_on, year, result, identified_as,
		published_ref, document_id, page_idx, created_by) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING id`,
		itemID, t.Lab, t.Method, t.TestedOn, t.Year, t.Result, t.IdentifiedAs, t.PublishedRef, t.DocumentID, t.PageIdx,
		t.CreatedBy).Scan(&id)
	return id, err
}

// AddItemSource attaches a library document (and page) to an item.
func AddItemSource(ctx context.Context, db DB, itemID, documentID int64, page *int64, note, by string) (int64, error) {
	if by == "" {
		by = "you"
	}
	var id int64
	err := db.QueryRow(ctx, `INSERT INTO evidence_sources(item_id, document_id, page_idx, note, created_by)
		VALUES($1,$2,$3,$4,$5) RETURNING id`, itemID, documentID, page, note, by).Scan(&id)
	return id, err
}

// LinkEvidenceReport ties an item to a sighting report; it reports whether the link is new.
func LinkEvidenceReport(ctx context.Context, db DB, itemID, sightingID int64) (bool, error) {
	tag, err := db.Exec(ctx, `INSERT INTO evidence_reports(item_id, sighting_id) VALUES($1,$2) ON CONFLICT DO NOTHING`,
		itemID, sightingID)
	return tag.RowsAffected() > 0, err
}

// DeleteEvidencePart removes one custody step, test, attached document or report link of an item (part: custody,
// test, source, report); it reports whether there was one.
func DeleteEvidencePart(ctx context.Context, db DB, itemID int64, part string, id int64) (bool, error) {
	var sql string
	switch part {
	case "custody":
		sql = "DELETE FROM evidence_custody WHERE item_id=$1 AND id=$2"
	case "test":
		sql = "DELETE FROM evidence_tests WHERE item_id=$1 AND id=$2"
	case "source":
		sql = "DELETE FROM evidence_sources WHERE item_id=$1 AND id=$2"
	case "report":
		sql = "DELETE FROM evidence_reports WHERE item_id=$1 AND sighting_id=$2"
	default:
		return false, fmt.Errorf("unknown part %q", part)
	}
	tag, err := db.Exec(ctx, sql, itemID, id)
	return tag.RowsAffected() > 0, err
}

// DeleteEvidence removes an item and everything attached to it.
func DeleteEvidence(ctx context.Context, db DB, id int64) (bool, error) {
	tag, err := db.Exec(ctx, "DELETE FROM evidence_items WHERE id=$1", id)
	return tag.RowsAffected() > 0, err
}
