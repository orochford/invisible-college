package creatures

// The reference and folklore layers of the register (migrations/0010): the extinct-and-rediscovered species table
// (rediscoveries, seed_rediscoveries.json), the traditions (creature_traditions, seed_traditions.json), the report
// tier of a creature-report link, and the "how the story travelled" timeline's data (StoryEntry; the citation
// analysis is the claim-lineage engine's, clijobs.CreatureStory).

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// StoryBuilder builds a creature's "how the story travelled" timeline with the claim-lineage engine
// (clijobs.CreatureStory, which sets it: the pages can't import clijobs). Nil: no timeline.
var StoryBuilder func(ctx context.Context, pool *pgxpool.Pool, creatureID int64) (*Story, error)

// ReportTiers are the tiers of a report: told as lore with no witness, a dated historical record, a modern
// witness report.
var ReportTiers = []string{"tradition", "historical account", "modern sighting"}

// TierHelp says what each tier means.
var TierHelp = map[string]string{
	"tradition":          "told as lore: no witness, no date of an encounter",
	"historical account": "a dated record from the past (a chronicle, a letter, an old newspaper)",
	"modern sighting":    "a witness's report of an encounter",
}

// SetTier sets the tier of a creature-report link ("" clears it); it reports whether the link exists.
func SetTier(ctx context.Context, db DB, creatureID, sightingID int64, tier string) (bool, error) {
	var t any
	if tier != "" {
		if !evIn(tier, ReportTiers) {
			return false, fmt.Errorf("unknown tier %q (one of: %s)", tier, strings.Join(ReportTiers, ", "))
		}
		t = tier
	}
	tag, err := db.Exec(ctx, "UPDATE creature_sightings SET tier=$3 WHERE creature_id=$1 AND sighting_id=$2",
		creatureID, sightingID, t)
	return tag.RowsAffected() > 0, err
}

// Tiers maps a creature's linked sighting ids to their tier (missing: not graded).
func Tiers(ctx context.Context, db DB, creatureID int64) (map[int64]string, error) {
	rows, err := db.Query(ctx, "SELECT sighting_id, tier FROM creature_sightings WHERE creature_id=$1 AND tier IS NOT NULL", creatureID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var t string
		if err := rows.Scan(&id, &t); err != nil {
			return nil, err
		}
		out[id] = t
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- rediscoveries

// RediscoveryKinds are the kinds of reference case.
var RediscoveryKinds = []string{"rediscovered", "rediscovered, since lost", "rediscovery claimed", "new to Western science",
	"not rediscovered"}

// RediscoveryKindHelp says what each kind means.
var RediscoveryKindHelp = map[string]string{
	"rediscovered":             "declared or thought extinct, then found alive",
	"rediscovered, since lost": "found again, then lost again",
	"rediscovery claimed":      "a claimed rediscovery that is not settled",
	"new to Western science":   "known to local people long before Western science described it",
	"not rediscovered":         "declared extinct, survival claimed, not found: the contrast case",
}

// Rediscovery is one reference case.
type Rediscovery struct {
	ID             int64    `json:"id,omitempty"`
	Slug           string   `json:"slug"`
	CommonName     string   `json:"common_name"`
	Taxon          string   `json:"taxon"`
	Kind           string   `json:"kind"`
	AnimalGroup    string   `json:"animal_group"`
	Categories     []string `json:"categories"`
	Regions        []string `json:"regions"`
	LostText       *string  `json:"lost_text"`
	LostYear       *int     `json:"lost_year"`
	LostBy         *string  `json:"lost_by"`
	FoundText      *string  `json:"found_text"`
	FoundYear      *int     `json:"found_year"`
	FoundBy        *string  `json:"found_by"`
	DatesUncertain bool     `json:"dates_uncertain"`
	Summary        string   `json:"summary"`
	Source         string   `json:"source"`
	CreatedBy      string   `json:"created_by,omitempty"`
}

const rdCols = `id, slug, common_name, taxon, kind, animal_group, categories, regions, lost_text, lost_year, lost_by,
	found_text, found_year, found_by, dates_uncertain, summary, source, created_by`

// Rediscoveries is the reference table, in order of the rediscovery or description (the contrast cases last).
func Rediscoveries(ctx context.Context, db DB, kind string) ([]Rediscovery, error) {
	sql := "SELECT " + rdCols + " FROM rediscoveries"
	var args []any
	if kind != "" {
		sql += " WHERE kind=$1"
		args = append(args, kind)
	}
	rows, err := db.Query(ctx, sql+" ORDER BY found_year NULLS LAST, lost_year NULLS LAST, lower(common_name)", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Rediscovery
	for rows.Next() {
		var r Rediscovery
		if err := rows.Scan(&r.ID, &r.Slug, &r.CommonName, &r.Taxon, &r.Kind, &r.AnimalGroup, &r.Categories, &r.Regions,
			&r.LostText, &r.LostYear, &r.LostBy, &r.FoundText, &r.FoundYear, &r.FoundBy, &r.DatesUncertain, &r.Summary,
			&r.Source, &r.CreatedBy); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Comparable is a reference case and why it compares with a creature.
type Comparable struct {
	Rediscovery
	Why []string
}

func regionMatch(a, b string) bool {
	a, b = strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
	if len(a) < 4 || len(b) < 4 {
		return a == b && a != ""
	}
	return strings.Contains(a, b) || strings.Contains(b, a)
}

// Comparables are the reference cases that compare with a creature, by category (the case is listed for the
// creature's category) and region (a region of one names a region of the other), best first: both, then category,
// then region. At most n (0: all).
func Comparables(all []Rediscovery, c *Creature, n int) []Comparable {
	var out []Comparable
	for _, r := range all {
		var why []string
		if evIn(c.Category, r.Categories) {
			why = append(why, "same category: "+c.Category)
		}
		var regs []string
		seen := map[string]bool{}
		for _, cr := range c.Regions {
			for _, rr := range r.Regions {
				if regionMatch(cr, rr) && !seen[rr] {
					seen[rr] = true
					regs = append(regs, rr)
				}
			}
		}
		if len(regs) > 0 {
			why = append(why, "same region: "+strings.Join(regs, ", "))
		}
		if len(why) > 0 {
			out = append(out, Comparable{r, why})
		}
	}
	score := func(x Comparable) int {
		s := 0
		for _, w := range x.Why {
			if strings.HasPrefix(w, "same category") {
				s += 2
			} else {
				s++
			}
		}
		return s
	}
	sort.SliceStable(out, func(i, j int) bool { return score(out[i]) > score(out[j]) })
	if n > 0 && len(out) > n {
		out = out[:n]
	}
	return out
}

// InsertRediscovery adds a reference case.
func InsertRediscovery(ctx context.Context, db DB, r *Rediscovery) error {
	if r.Slug == "" {
		r.Slug = strings.ReplaceAll(Key(r.CommonName), " ", "-")
	}
	if r.Kind == "" {
		r.Kind = "rediscovered"
	}
	if !evIn(r.Kind, RediscoveryKinds) {
		return fmt.Errorf("unknown kind %q", r.Kind)
	}
	if r.CreatedBy == "" {
		r.CreatedBy = "you"
	}
	return db.QueryRow(ctx, `INSERT INTO rediscoveries(slug, common_name, taxon, kind, animal_group, categories, regions,
		lost_text, lost_year, lost_by, found_text, found_year, found_by, dates_uncertain, summary, source, created_by)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17) RETURNING id`,
		r.Slug, r.CommonName, r.Taxon, r.Kind, r.AnimalGroup, nonNil(r.Categories), nonNil(r.Regions), r.LostText, r.LostYear,
		r.LostBy, r.FoundText, r.FoundYear, r.FoundBy, r.DatesUncertain, r.Summary, r.Source, r.CreatedBy).Scan(&r.ID)
}

//go:embed seed_rediscoveries.json
var rediscoveriesJSON []byte

// RediscoverySeed is the starter reference table (seed_rediscoveries.json).
func RediscoverySeed() (int, []Rediscovery) {
	var f struct {
		Version       int           `json:"version"`
		Rediscoveries []Rediscovery `json:"rediscoveries"`
	}
	if err := json.Unmarshal(rediscoveriesJSON, &f); err != nil {
		panic("creatures: seed_rediscoveries.json: " + err.Error())
	}
	return f.Version, f.Rediscoveries
}

// ---------------------------------------------------------------- traditions

// TraditionTiers are the tiers a tradition's record can sit in.
var TraditionTiers = []string{"tradition", "historical account"}

// Tradition is one creature_traditions row.
type Tradition struct {
	ID                 int64    `json:"id,omitempty"`
	CreatureID         *int64   `json:"creature_id,omitempty"`
	CreatureName       string   `json:"creature_name,omitempty"`
	Creature           string   `json:"creature,omitempty"` // the seed's creature slug
	People             string   `json:"people"`
	Region             string   `json:"region"`
	Language           string   `json:"language"`
	Names              []string `json:"names"`
	Summary            string   `json:"summary"`
	IdentificationNote *string  `json:"identification_note"`
	SourceTexts        string   `json:"source_texts"`
	DocumentID         *int64   `json:"document_id,omitempty"`
	DocTitle           *string  `json:"-"`
	PageIdx            *int64   `json:"page_idx,omitempty"`
	Recorded           *string  `json:"recorded"`
	RecordedYear       *int     `json:"recorded_year"`
	RecordedUncertain  bool     `json:"recorded_uncertain"`
	Tier               string   `json:"tier"`
	CreatedBy          string   `json:"created_by,omitempty"`
}

// TraditionFilter narrows ListTraditions.
type TraditionFilter struct {
	Q, People, Region, Language string
	CreatureID                  int64
	Limit                       int
}

// ListTraditions are the traditions, by creature and the date they were first recorded.
func ListTraditions(ctx context.Context, db DB, f TraditionFilter) ([]Tradition, error) {
	cond := []string{"true"}
	var args []any
	add := func(sql string, v any) {
		args = append(args, v)
		cond = append(cond, strings.ReplaceAll(sql, "?", "$"+strconv.Itoa(len(args))))
	}
	like := func(s string) string { return "%" + likeEscape(strings.TrimSpace(s)) + "%" }
	if strings.TrimSpace(f.Q) != "" {
		add(`(t.people ILIKE ? OR t.summary ILIKE ? OR array_to_string(t.names, ' ') ILIKE ? OR t.source_texts ILIKE ?
			OR t.region ILIKE ? OR t.language ILIKE ? OR coalesce(c.name, '') ILIKE ?)`, like(f.Q))
	}
	if strings.TrimSpace(f.People) != "" {
		add("t.people ILIKE ?", like(f.People))
	}
	if strings.TrimSpace(f.Region) != "" {
		add("t.region ILIKE ?", like(f.Region))
	}
	if strings.TrimSpace(f.Language) != "" {
		add("t.language ILIKE ?", like(f.Language))
	}
	if f.CreatureID != 0 {
		add("t.creature_id = ?", f.CreatureID)
	}
	sql := `SELECT t.id, t.creature_id, coalesce(c.name, ''), t.people, t.region, t.language, t.names, t.summary,
		t.identification_note, t.source_texts, t.document_id, d.title, t.page_idx, t.recorded, t.recorded_year,
		t.recorded_uncertain, t.tier, t.created_by
		FROM creature_traditions t LEFT JOIN creatures c ON c.id = t.creature_id LEFT JOIN documents d ON d.id = t.document_id
		WHERE ` + strings.Join(cond, " AND ") + ` ORDER BY lower(coalesce(c.name, '')), t.recorded_year NULLS FIRST, t.id`
	if f.Limit > 0 {
		sql += " LIMIT " + strconv.Itoa(f.Limit)
	}
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tradition
	for rows.Next() {
		var t Tradition
		if err := rows.Scan(&t.ID, &t.CreatureID, &t.CreatureName, &t.People, &t.Region, &t.Language, &t.Names, &t.Summary,
			&t.IdentificationNote, &t.SourceTexts, &t.DocumentID, &t.DocTitle, &t.PageIdx, &t.Recorded, &t.RecordedYear,
			&t.RecordedUncertain, &t.Tier, &t.CreatedBy); err != nil {
			return nil, err
		}
		if t.Names == nil {
			t.Names = []string{}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// InsertTradition adds a tradition.
func InsertTradition(ctx context.Context, db DB, t *Tradition) error {
	if strings.TrimSpace(t.People) == "" {
		return fmt.Errorf("a tradition needs the culture or people whose tradition it is")
	}
	if t.Tier == "" {
		t.Tier = "tradition"
	}
	if !evIn(t.Tier, TraditionTiers) {
		return fmt.Errorf("unknown tier %q (a tradition is: %s; a modern sighting belongs in the sightings table)",
			t.Tier, strings.Join(TraditionTiers, ", "))
	}
	if t.RecordedYear == nil && t.Recorded != nil {
		t.RecordedYear = YearOf(*t.Recorded)
	}
	if t.CreatedBy == "" {
		t.CreatedBy = "you"
	}
	return db.QueryRow(ctx, `INSERT INTO creature_traditions(creature_id, people, region, language, names, summary,
		identification_note, source_texts, document_id, page_idx, recorded, recorded_year, recorded_uncertain, tier, created_by)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) RETURNING id`,
		t.CreatureID, strings.TrimSpace(t.People), t.Region, t.Language, nonNil(t.Names), t.Summary, t.IdentificationNote,
		t.SourceTexts, t.DocumentID, t.PageIdx, t.Recorded, t.RecordedYear, t.RecordedUncertain, t.Tier, t.CreatedBy).Scan(&t.ID)
}

//go:embed seed_traditions.json
var traditionsJSON []byte

// TraditionSeed is the starter folklore layer (seed_traditions.json); Creature holds each row's creature slug.
func TraditionSeed() (int, []Tradition) {
	var f struct {
		Version    int         `json:"version"`
		Traditions []Tradition `json:"traditions"`
	}
	if err := json.Unmarshal(traditionsJSON, &f); err != nil {
		panic("creatures: seed_traditions.json: " + err.Error())
	}
	return f.Version, f.Traditions
}

const refSeedKey = "creatures_reference_seed_version"

// SeedReference puts the starter rediscoveries and traditions into an area's database, once per seed version (the
// sum of both files' versions), after Seed: rows already there (rediscoveries by slug, traditions by creature and
// people) are left alone, and a row deleted by hand is not put back until a version goes up. A tradition whose
// creature is not in the register is skipped. It returns the number of rows added.
func SeedReference(ctx context.Context, db DB) (int, error) {
	rv, rlist := RediscoverySeed()
	tv, tlist := TraditionSeed()
	version := rv*1000 + tv
	var done string
	err := db.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", refSeedKey).Scan(&done)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if n, _ := strconv.Atoi(done); n >= version {
		return 0, nil
	}
	added := 0
	for i := range rlist {
		r := rlist[i]
		var exists bool
		if err := db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM rediscoveries WHERE slug=$1)", r.Slug).Scan(&exists); err != nil {
			return added, err
		}
		if exists {
			continue
		}
		r.CreatedBy = "seed"
		if err := InsertRediscovery(ctx, db, &r); err != nil {
			return added, fmt.Errorf("seed rediscovery %s: %w", r.Slug, err)
		}
		added++
	}
	for i := range tlist {
		t := tlist[i]
		var cid int64
		err := db.QueryRow(ctx, "SELECT id FROM creatures WHERE slug=$1", t.Creature).Scan(&cid)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return added, err
		}
		var exists bool
		if err := db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM creature_traditions WHERE creature_id=$1 AND people=$2)",
			cid, t.People).Scan(&exists); err != nil {
			return added, err
		}
		if exists {
			continue
		}
		t.CreatureID, t.CreatedBy = &cid, "seed"
		if err := InsertTradition(ctx, db, &t); err != nil {
			return added, fmt.Errorf("seed tradition %s/%s: %w", t.Creature, t.People, err)
		}
		added++
	}
	_, err = db.Exec(ctx, `INSERT INTO settings(key, value) VALUES($1, $2)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, refSeedKey, strconv.Itoa(version))
	return added, err
}

// ---------------------------------------------------------------- how the story travelled

// StoryEntry is one attestation on a creature's "how the story travelled" timeline: a tradition, a linked report
// or an evidence item's document, with the citation links the claim-lineage engine found between documents.
type StoryEntry struct {
	Year       *int
	When       string // as the record gives it
	Uncertain  bool
	Stage      string // tradition, historical account, modern sighting, not graded, evidence
	What       string // a short description
	Who        string // the people (a tradition) or the document's author
	DocumentID *int64
	DocTitle   string
	PageIdx    *int64
	Link       string // a path in this app ("/creatures/..." or "/atlas?s=...")
	// Cites and CitedBy are the other entries' documents this one's document cites, or that cite it.
	Cites, CitedBy []int64
	// Independent: a document entry that cites none of the others (as far as the engine can see).
	Independent bool
}

// Story is a creature's timeline with the engine's summary.
type Story struct {
	Entries     []StoryEntry
	Documents   int // distinct documents among the entries
	Independent int // documents citing no other
	Edges       int // citation links found
	Earliest    *StoryEntry
	Note        string // what the engine could not see
}

const agentToolsKey = "creatures_agent_tools_phase3"

// Phase3Tools are the tools added after phase 1 (the evidence and folklore presets, and phase 2's
// creature_candidates).
var Phase3Tools = []string{"evidence_search", "evidence_get", "evidence_add", "tradition_search", "tradition_add", "creature_candidates"}

// UpgradeAgentTools gives an area's existing profile agents the phase-3 tools their profile lists (want: agent
// name to its expanded profile tool list), once: an agent seeded before phase 3 keeps its tool list otherwise,
// and a tool taken away by hand afterwards is not put back. It returns the agents changed.
func UpgradeAgentTools(ctx context.Context, db DB, want map[string][]string) (int, error) {
	var done string
	err := db.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", agentToolsKey).Scan(&done)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if done != "" {
		return 0, nil
	}
	changed := 0
	for name, tools := range want {
		var add []string
		for _, t := range tools {
			if evIn(t, Phase3Tools) {
				add = append(add, t)
			}
		}
		if len(add) == 0 {
			continue
		}
		tag, err := db.Exec(ctx, `UPDATE agents SET tools = tools || (SELECT coalesce(array_agg(t), '{}') FROM unnest($2::text[]) t
			WHERE NOT t = ANY(agents.tools)) WHERE name=$1 AND tools IS NOT NULL AND NOT tools @> $2::text[]`, name, add)
		if err != nil {
			return changed, err
		}
		changed += int(tag.RowsAffected())
	}
	_, err = db.Exec(ctx, `INSERT INTO settings(key, value) VALUES($1, '1') ON CONFLICT (key) DO UPDATE SET value='1'`, agentToolsKey)
	return changed, err
}
