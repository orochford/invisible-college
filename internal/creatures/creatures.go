// Package creatures is the creature register of the creatures feature module (cryptozoology): the creatures
// table (migrations/0007_creatures.sql), each creature's node in the graph (an entity of type "creature" whose
// attrs carry the register id), the links between creatures and sighting reports (creature_sightings, as
// event_sightings ties reports to incidents), the creature-report fields of a sighting (creature_reports) and the
// starter register (seed_creatures.json). The pages (internal/web/pages_creatures.go), the tools
// (internal/tools/creatures) and the creature-report extraction (internal/clijobs) all use it.
package creatures

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/text/unicode/norm"
)

// EntityType is the graph's entity type for a register creature.
const EntityType = "creature"

// Categories are the register's categories, in display order.
var Categories = []string{"hominid", "lake/sea monster", "flying", "feline", "canid", "reptile", "other"}

// Statuses are the register's statuses, in display order.
var Statuses = []string{"unconfirmed", "folklore", "extinct, survival claimed", "identified", "hoax", "confirmed"}

// StatusHelp says what each status means.
var StatusHelp = map[string]string{
	"unconfirmed":               "reported, no specimen or accepted evidence",
	"folklore":                  "a figure of tradition more than of reports",
	"extinct, survival claimed": "a known species, declared extinct, with reports of survivors",
	"identified":                "the reports are explained by a known animal",
	"hoax":                      "the story rests on a fabrication",
	"confirmed":                 "once doubted, now a described species",
}

// DB is what the register needs of a connection: a pool or a transaction.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// RegionalName is one name a creature goes by in a region or language.
type RegionalName struct {
	Name     string `json:"name"`
	Region   string `json:"region,omitempty"`
	Language string `json:"language,omitempty"`
}

// Creature is one register row.
type Creature struct {
	ID                     int64          `json:"id,omitempty"`
	Slug                   string         `json:"slug"`
	Name                   string         `json:"name"`
	Aliases                []string       `json:"aliases"`
	RegionalNames          []RegionalName `json:"regional_names"`
	Category               string         `json:"category"`
	Summary                string         `json:"summary"`
	SizeRange              *string        `json:"size_range"`
	Gait                   *string        `json:"gait"`
	Colour                 *string        `json:"colour"`
	Behaviour              *string        `json:"behaviour"`
	Sounds                 *string        `json:"sounds"`
	FirstRecorded          *string        `json:"first_recorded"`
	FirstRecordedYear      *int           `json:"first_recorded_year"`
	FirstRecordedUncertain bool           `json:"first_recorded_uncertain"`
	FirstSource            *string        `json:"first_source"`
	Regions                []string       `json:"regions"`
	FolkloreOrigin         *string        `json:"folklore_origin"`
	Tradition              *string        `json:"tradition"`
	Status                 string         `json:"status"`
	StatusNotes            *string        `json:"status_notes"`
	EntityID               *int64         `json:"entity_id,omitempty"`
	CreatedBy              string         `json:"created_by,omitempty"`
	// Reports is the number of linked sighting reports (List and Get fill it).
	Reports int64 `json:"reports,omitempty"`
}

const cols = `c.id, c.slug, c.name, c.aliases, c.regional_names, c.category, c.summary, c.size_range, c.gait, c.colour,
	c.behaviour, c.sounds, c.first_recorded, c.first_recorded_year, c.first_recorded_uncertain, c.first_source, c.regions,
	c.folklore_origin, c.tradition, c.status, c.status_notes, c.entity_id, c.created_by,
	(SELECT count(*) FROM creature_sightings cs WHERE cs.creature_id = c.id)`

func scan(row pgx.Row) (*Creature, error) {
	var c Creature
	var rn []byte
	err := row.Scan(&c.ID, &c.Slug, &c.Name, &c.Aliases, &rn, &c.Category, &c.Summary, &c.SizeRange, &c.Gait, &c.Colour,
		&c.Behaviour, &c.Sounds, &c.FirstRecorded, &c.FirstRecordedYear, &c.FirstRecordedUncertain, &c.FirstSource,
		&c.Regions, &c.FolkloreOrigin, &c.Tradition, &c.Status, &c.StatusNotes, &c.EntityID, &c.CreatedBy, &c.Reports)
	if err != nil {
		return nil, err
	}
	json.Unmarshal(rn, &c.RegionalNames)
	if c.Aliases == nil {
		c.Aliases = []string{}
	}
	if c.Regions == nil {
		c.Regions = []string{}
	}
	return &c, nil
}

// Filter narrows List: words in any name, a category, a status, a region (substring, any case).
type Filter struct {
	Q, Category, Status, Region string
	Limit                       int
}

// List is the register, by name, with each creature's report count.
func List(ctx context.Context, db DB, f Filter) ([]Creature, error) {
	cond := []string{"true"}
	var args []any
	add := func(sql string, v any) {
		args = append(args, v)
		cond = append(cond, strings.ReplaceAll(sql, "?", "$"+strconv.Itoa(len(args))))
	}
	if q := strings.TrimSpace(f.Q); q != "" {
		add(`(c.name ILIKE ? OR c.summary ILIKE ? OR array_to_string(c.aliases, ' ') ILIKE ?
			OR c.regional_names::text ILIKE ? OR coalesce(c.tradition, '') ILIKE ?)`, "%"+likeEscape(q)+"%")
	}
	if f.Category != "" {
		add("c.category = ?", f.Category)
	}
	if f.Status != "" {
		add("c.status = ?", f.Status)
	}
	if r := strings.TrimSpace(f.Region); r != "" {
		add("array_to_string(c.regions, '|') ILIKE ?", "%"+likeEscape(r)+"%")
	}
	sql := "SELECT " + cols + " FROM creatures c WHERE " + strings.Join(cond, " AND ") + " ORDER BY lower(c.name)"
	if f.Limit > 0 {
		sql += " LIMIT " + strconv.Itoa(f.Limit)
	}
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Creature
	for rows.Next() {
		c, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(s)
}

// Get is one creature by id (nil when there is none).
func Get(ctx context.Context, db DB, id int64) (*Creature, error) {
	c, err := scan(db.QueryRow(ctx, "SELECT "+cols+" FROM creatures c WHERE c.id=$1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// Key is a name as the register compares names: lower case, accents and punctuation dropped, spaces squeezed
// ("Sásq'ets" and "sasqets" are one key).
func Key(s string) string {
	var b strings.Builder
	space := false
	for _, r := range norm.NFD.String(strings.ToLower(s)) {
		switch {
		case unicode.Is(unicode.Mn, r):
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		default:
			space = space || unicode.IsSpace(r) || r == '-' || r == '/' || r == ','
		}
	}
	return b.String()
}

var leadingArticle = regexp.MustCompile(`^(the|a|an) `)

// Names are every name a creature answers to (its name, aliases, regional names, slug), as keys.
func (c *Creature) Names() []string {
	var out []string
	seen := map[string]bool{}
	for _, n := range append(append([]string{c.Name, strings.ReplaceAll(c.Slug, "-", " ")}, c.Aliases...), regional(c)...) {
		k := leadingArticle.ReplaceAllString(Key(n), "")
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

func regional(c *Creature) []string {
	var out []string
	for _, r := range c.RegionalNames {
		out = append(out, r.Name)
	}
	return out
}

// Find is the creature a reference names: "#12" or "12" (an id), a slug, a name, an alias or a regional name
// (compared as keys). Nil when nothing matches.
func Find(ctx context.Context, db DB, ref string) (*Creature, error) {
	ref = strings.TrimSpace(ref)
	if id, err := strconv.ParseInt(strings.TrimPrefix(ref, "#"), 10, 64); err == nil {
		return Get(ctx, db, id)
	}
	all, err := List(ctx, db, Filter{})
	if err != nil {
		return nil, err
	}
	return Match(all, ref), nil
}

// Match is the register creature a free-text name refers to ("a Sasquatch", "Nessie", "the Loch Ness monster",
// "yeti tracks"): an exact key match on any of its names first, then a name found as whole words inside the text
// (the longest such name wins). Nil when none does.
func Match(all []Creature, text string) *Creature {
	k := leadingArticle.ReplaceAllString(Key(text), "")
	if k == "" {
		return nil
	}
	for i := range all {
		for _, n := range all[i].Names() {
			if n == k {
				return &all[i]
			}
		}
	}
	var best *Creature
	bestLen := 0
	padded := " " + k + " "
	for i := range all {
		for _, n := range all[i].Names() {
			if len(n) >= 4 && len(n) > bestLen && strings.Contains(padded, " "+n+" ") {
				best, bestLen = &all[i], len(n)
			}
		}
	}
	return best
}

// Link ties a sighting report to a creature (basis: extracted, agent or you). It reports whether the link is
// new; an existing link keeps its basis and gets the note when it had none.
func Link(ctx context.Context, db DB, creatureID, sightingID int64, basis, note, by string) (bool, error) {
	if basis == "" {
		basis = "you"
	}
	if by == "" {
		by = "you"
	}
	tag, err := db.Exec(ctx, `INSERT INTO creature_sightings(creature_id, sighting_id, basis, note, created_by)
		VALUES($1, $2, $3, $4, $5) ON CONFLICT (creature_id, sighting_id) DO NOTHING`, creatureID, sightingID, basis, note, by)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 && note != "" {
		_, err = db.Exec(ctx, `UPDATE creature_sightings SET note=$3 WHERE creature_id=$1 AND sighting_id=$2 AND note=''`,
			creatureID, sightingID, note)
	}
	return tag.RowsAffected() > 0, err
}

// Unlink removes a link; it reports whether there was one.
func Unlink(ctx context.Context, db DB, creatureID, sightingID int64) (bool, error) {
	tag, err := db.Exec(ctx, "DELETE FROM creature_sightings WHERE creature_id=$1 AND sighting_id=$2", creatureID, sightingID)
	return tag.RowsAffected() > 0, err
}

// Report is one sighting report linked to a creature, with its creature-report fields when it has them.
type Report struct {
	SightingID                                  int64
	DocumentID                                  int64
	DocTitle                                    string
	Collection                                  string
	PageIdx                                     *int64
	Date                                        *string
	Year                                        *int
	Location, Region, Country                   *string
	Lat, Lon                                    *float64
	Summary, Quote                              string
	Outcome, Explanation, Witnesses, Colour     *string
	Duration, Behaviour                         *string
	Size, Gait, Distance, Light, Habitat        *string
	WitnessCount, Evidence, CreatureText, Basis *string
	Note                                        string
	Tier                                        *string // the link's report tier (nil: not graded)
}

// Reports are the sighting reports linked to a creature, oldest first (undated last); dropped rows are left out.
func Reports(ctx context.Context, db DB, creatureID int64, limit int) ([]Report, error) {
	if limit <= 0 {
		limit = 2000
	}
	rows, err := db.Query(ctx, `
SELECT s.id, s.document_id, d.title, coalesce(col.name, ''), s.page_idx, s.date, s.year, s.location, s.region, s.country,
       s.lat::float8, s.lon::float8, s.summary, s.quote, s.outcome, s.explanation, s.witnesses, s.color, s.duration, s.behavior,
       r.size, r.gait, r.distance, r.light, r.habitat, r.witness_count, r.evidence, r.creature, cs.basis, cs.note, cs.tier
FROM creature_sightings cs JOIN sightings s ON s.id = cs.sighting_id JOIN documents d ON d.id = s.document_id
LEFT JOIN collections col ON col.id = d.collection_id LEFT JOIN creature_reports r ON r.sighting_id = s.id
WHERE cs.creature_id = $1 AND s.review IS DISTINCT FROM 'dropped'
ORDER BY s.year NULLS LAST, s.date NULLS LAST, s.id LIMIT $2`, creatureID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Report
	for rows.Next() {
		var r Report
		if err := rows.Scan(&r.SightingID, &r.DocumentID, &r.DocTitle, &r.Collection, &r.PageIdx, &r.Date, &r.Year,
			&r.Location, &r.Region, &r.Country, &r.Lat, &r.Lon, &r.Summary, &r.Quote, &r.Outcome, &r.Explanation,
			&r.Witnesses, &r.Colour, &r.Duration, &r.Behaviour, &r.Size, &r.Gait, &r.Distance, &r.Light, &r.Habitat,
			&r.WitnessCount, &r.Evidence, &r.CreatureText, &r.Basis, &r.Note, &r.Tier); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Source is a document that holds reports of a creature or evidence on its graph node.
type Source struct {
	DocumentID        int64
	Title, Collection string
	Reports, Quotes   int64
}

// Sources are the documents behind a creature: those its linked reports come from and those quoted as evidence
// on its graph node, most used first.
func Sources(ctx context.Context, db DB, c *Creature) ([]Source, error) {
	var entity int64 = -1
	if c.EntityID != nil {
		entity = *c.EntityID
	}
	rows, err := db.Query(ctx, `
WITH r AS (SELECT s.document_id, count(*) n FROM creature_sightings cs JOIN sightings s ON s.id = cs.sighting_id
           WHERE cs.creature_id = $1 AND s.review IS DISTINCT FROM 'dropped' GROUP BY 1),
     e AS (SELECT document_id, count(*) n FROM evidence WHERE entity_id = $2 AND document_id IS NOT NULL GROUP BY 1)
SELECT d.id, d.title, coalesce(col.name, ''), coalesce(r.n, 0), coalesce(e.n, 0)
FROM documents d LEFT JOIN r ON r.document_id = d.id LEFT JOIN e ON e.document_id = d.id
LEFT JOIN collections col ON col.id = d.collection_id
WHERE r.n IS NOT NULL OR e.n IS NOT NULL
ORDER BY coalesce(r.n, 0) + coalesce(e.n, 0) DESC, d.id LIMIT 200`, c.ID, entity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Source
	for rows.Next() {
		var s Source
		if err := rows.Scan(&s.DocumentID, &s.Title, &s.Collection, &s.Reports, &s.Quotes); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// EnsureEntity gives a creature its graph node (type creature, attrs.creature_id): the existing creature entity of
// the same name when there is one, else a new one. It returns the entity id.
func EnsureEntity(ctx context.Context, db DB, c *Creature, by string) (int64, error) {
	if by == "" {
		by = "you"
	}
	attrs, _ := json.Marshal(map[string]any{"creature_id": c.ID, "category": c.Category})
	var id int64
	err := db.QueryRow(ctx, `INSERT INTO entities(name, type, aliases, description, attrs, created_by)
		VALUES($1, $2, $3, $4, $5::jsonb, $6)
		ON CONFLICT (type, lower(name)) DO UPDATE SET attrs = entities.attrs || EXCLUDED.attrs,
			aliases = (SELECT coalesce(array_agg(DISTINCT a), '{}') FROM unnest(entities.aliases || EXCLUDED.aliases) a),
			description = CASE WHEN entities.description = '' THEN EXCLUDED.description ELSE entities.description END,
			updated_at = now()
		RETURNING id`, c.Name, EntityType, nonNil(append(append([]string{}, c.Aliases...), regional(c)...)), c.Summary,
		string(attrs), by).Scan(&id)
	if err != nil {
		return 0, err
	}
	if _, err := db.Exec(ctx, "UPDATE creatures SET entity_id=$2 WHERE id=$1", c.ID, id); err != nil {
		return 0, err
	}
	c.EntityID = &id
	return id, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Insert adds a creature to the register (and its graph node); the slug is made from the name when empty.
func Insert(ctx context.Context, db DB, c *Creature) error {
	if c.Slug == "" {
		c.Slug = strings.ReplaceAll(Key(c.Name), " ", "-")
	}
	if c.Category == "" {
		c.Category = "other"
	}
	if c.Status == "" {
		c.Status = "unconfirmed"
	}
	if c.CreatedBy == "" {
		c.CreatedBy = "you"
	}
	rn, _ := json.Marshal(c.RegionalNames)
	if c.RegionalNames == nil {
		rn = []byte("[]")
	}
	err := db.QueryRow(ctx, `INSERT INTO creatures(slug, name, aliases, regional_names, category, summary, size_range, gait,
		colour, behaviour, sounds, first_recorded, first_recorded_year, first_recorded_uncertain, first_source, regions,
		folklore_origin, tradition, status, status_notes, created_by)
		VALUES($1,$2,$3,$4::jsonb,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21) RETURNING id`,
		c.Slug, c.Name, nonNil(c.Aliases), string(rn), c.Category, c.Summary, c.SizeRange, c.Gait, c.Colour, c.Behaviour,
		c.Sounds, c.FirstRecorded, c.FirstRecordedYear, c.FirstRecordedUncertain, c.FirstSource, nonNil(c.Regions),
		c.FolkloreOrigin, c.Tradition, c.Status, c.StatusNotes, c.CreatedBy).Scan(&c.ID)
	if err != nil {
		return err
	}
	_, err = EnsureEntity(ctx, db, c, c.CreatedBy)
	return err
}

//go:embed seed_creatures.json
var seedJSON []byte

type seedFile struct {
	Version   int        `json:"version"`
	Creatures []Creature `json:"creatures"`
}

// SeedData is the starter register (seed_creatures.json).
func SeedData() (int, []Creature) {
	var f seedFile
	if err := json.Unmarshal(seedJSON, &f); err != nil {
		panic("creatures: seed_creatures.json: " + err.Error())
	}
	return f.Version, f.Creatures
}

const seedKey = "creatures_seed_version"

// Seed puts the starter register into an area's database, once per seed version: the creatures not in the
// register yet (by slug) are added with their graph nodes, the rest are left as they are, and a creature deleted
// by hand is not put back until the seed's version goes up. It returns the number added.
func Seed(ctx context.Context, db DB) (int, error) {
	version, list := SeedData()
	var done string
	err := db.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", seedKey).Scan(&done)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if n, _ := strconv.Atoi(done); n >= version {
		return 0, nil
	}
	added := 0
	for i := range list {
		c := list[i]
		var exists bool
		if err := db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM creatures WHERE slug=$1)", c.Slug).Scan(&exists); err != nil {
			return added, err
		}
		if exists {
			continue
		}
		c.CreatedBy = "seed"
		if err := Insert(ctx, db, &c); err != nil {
			return added, fmt.Errorf("seed creature %s: %w", c.Slug, err)
		}
		added++
	}
	_, err = db.Exec(ctx, `INSERT INTO settings(key, value) VALUES($1, $2)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, seedKey, strconv.Itoa(version))
	return added, err
}

// ReportFields are the creature-report fields of one sighting (creature_reports).
type ReportFields struct {
	Creature, Size, Gait, Distance, Light, Habitat, WitnessCount, Evidence *string
}

// SaveReport stores a sighting's creature-report fields.
func SaveReport(ctx context.Context, db DB, sightingID int64, f ReportFields) error {
	_, err := db.Exec(ctx, `INSERT INTO creature_reports(sighting_id, creature, size, gait, distance, light, habitat,
		witness_count, evidence) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT (sighting_id) DO UPDATE SET creature=EXCLUDED.creature, size=EXCLUDED.size, gait=EXCLUDED.gait,
		distance=EXCLUDED.distance, light=EXCLUDED.light, habitat=EXCLUDED.habitat, witness_count=EXCLUDED.witness_count,
		evidence=EXCLUDED.evidence`, sightingID, f.Creature, f.Size, f.Gait, f.Distance, f.Light, f.Habitat, f.WitnessCount,
		f.Evidence)
	return err
}

// Label is a status or category for display ("lake/sea monster" stays as it is).
func Label(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
