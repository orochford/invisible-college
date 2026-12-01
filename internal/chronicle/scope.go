package chronicle

// Scopes: what a chronicle is kept for, and which news items, documents, reports, incidents and flaps belong to
// one. The whole area takes everything. The others match by their own links first (a dossier's added items and
// incidents, an entity's linked news items) and by words: the entity's name and aliases, a keyword group's terms,
// the extra words a person gave.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Scope is one chronicle scope.
type Scope struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"` // area | dossier | entity | keywords
	Ref       string    `json:"ref"`
	Label     string    `json:"label"`
	Terms     []string  `json:"terms"`
	CreatedAt time.Time `json:"created_at"`

	resolved    bool
	words       []string // every word matched (terms, names, aliases)
	pattern     string   // a Postgres regex over the words ("" = none)
	entityIDs   []int64
	eventIDs    []int64
	docIDs      []int64
	newsIDs     []int64
	sightingIDs []int64
}

// All reports whether the scope takes every item (the whole area).
func (s *Scope) All() bool { return s.Kind == "area" }

// Kinds are the scope kinds a person may add.
var Kinds = []string{"dossier", "entity", "keywords"}

const scopeCols = "id, kind, ref, label, terms, created_at"

func scanScope(r interface{ Scan(...any) error }) (*Scope, error) {
	var s Scope
	if err := r.Scan(&s.ID, &s.Kind, &s.Ref, &s.Label, &s.Terms, &s.CreatedAt); err != nil {
		return nil, err
	}
	return &s, nil
}

// Scopes lists the scopes, the whole area first.
func Scopes(ctx context.Context, q Querier) ([]*Scope, error) {
	rows, err := q.Query(ctx, "SELECT "+scopeCols+" FROM chronicle_scopes ORDER BY kind <> 'area', lower(label), id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Scope
	for rows.Next() {
		s, err := scanScope(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetScope is one scope (nil = none).
func GetScope(ctx context.Context, q Querier, id int64) (*Scope, error) {
	s, err := scanScope(q.QueryRow(ctx, "SELECT "+scopeCols+" FROM chronicle_scopes WHERE id=$1", id))
	if err != nil {
		if strings.Contains(err.Error(), "no rows") {
			return nil, nil
		}
		return nil, err
	}
	return s, nil
}

// AreaScope is the whole area's scope (made when missing).
func AreaScope(ctx context.Context, q Querier) (*Scope, error) {
	if _, err := q.Exec(ctx, `INSERT INTO chronicle_scopes (kind, ref, label, created_by) VALUES ('area', '', 'Whole research area', 'setup')
		ON CONFLICT (kind, ref) DO NOTHING`); err != nil {
		// a read-only database: read it
		if s, err2 := scanScope(q.QueryRow(ctx, "SELECT "+scopeCols+" FROM chronicle_scopes WHERE kind='area'")); err2 == nil {
			return s, nil
		}
		return nil, err
	}
	return scanScope(q.QueryRow(ctx, "SELECT "+scopeCols+" FROM chronicle_scopes WHERE kind='area'"))
}

// ErrScope is a scope a person cannot add, with the reason.
type ErrScope struct{ Msg string }

func (e *ErrScope) Error() string { return e.Msg }

func scopeErr(f string, a ...any) error { return &ErrScope{fmt.Sprintf(f, a...)} }

// SplitTerms reads a keyword list: commas or new lines between terms, each trimmed, at least 3 characters,
// duplicates dropped, at most 20.
func SplitTerms(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range regexp.MustCompile(`[,;\n]+`).Split(s, -1) {
		t = strings.Join(strings.Fields(t), " ")
		if len([]rune(t)) < 3 || len([]rune(t)) > 80 || seen[strings.ToLower(t)] {
			continue
		}
		seen[strings.ToLower(t)] = true
		out = append(out, t)
		if len(out) == 20 {
			break
		}
	}
	return out
}

// AddScope adds a scope: a dossier (ref = its slug), an entity (ref = its id) or keywords (terms). label "" = a
// label made from what it is. It returns the new scope's id, or the existing one's for the same thing.
func AddScope(ctx context.Context, q Querier, workspace, kind, ref, label string, terms []string, by string) (int64, error) {
	ref, label = strings.TrimSpace(ref), strings.Join(strings.Fields(label), " ")
	switch kind {
	case "keywords":
		if len(terms) == 0 {
			return 0, scopeErr("give at least one keyword of three letters or more")
		}
		if label == "" {
			label = strings.Join(terms, ", ")
		}
		ref = strings.ToLower(strings.Join(terms, "|"))
	case "entity":
		id, err := strconv.ParseInt(ref, 10, 64)
		if err != nil {
			// a name: the entity with that name (programmes and organisations first)
			err = q.QueryRow(ctx, `SELECT id FROM entities WHERE lower(name)=lower($1)
				ORDER BY type IN ('program','org','event') DESC, id LIMIT 1`, ref).Scan(&id)
			if err != nil {
				return 0, scopeErr("no graph entity is called %q", ref)
			}
		}
		var name string
		if err := q.QueryRow(ctx, "SELECT name FROM entities WHERE id=$1", id).Scan(&name); err != nil {
			return 0, scopeErr("no graph entity %d", id)
		}
		ref = strconv.FormatInt(id, 10)
		if label == "" {
			label = name
		}
	case "dossier":
		d, ok := readDossier(workspace, ref)
		if !ok {
			return 0, scopeErr("no dossier %q", ref)
		}
		if label == "" {
			label = "Dossier: " + d.Label
		}
	default:
		return 0, scopeErr("a scope is a dossier, an entity or keywords")
	}
	if by == "" {
		by = "you"
	}
	var id int64
	err := q.QueryRow(ctx, `INSERT INTO chronicle_scopes (kind, ref, label, terms, created_by) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (kind, ref) DO UPDATE SET terms = EXCLUDED.terms RETURNING id`, kind, ref, cut(label, 120), nonNilS(terms), by).Scan(&id)
	return id, err
}

// DeleteScope removes a scope and its chronicle (not the whole area's).
func DeleteScope(ctx context.Context, q Querier, id int64) error {
	tag, err := q.Exec(ctx, "DELETE FROM chronicle_scopes WHERE id=$1 AND kind <> 'area'", id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("no such scope (the whole area cannot be removed)")
	}
	return nil
}

// dossier is the part of a dossier's file a scope needs.
type dossier struct {
	Label    string  `json:"label"`
	EventIDs []int64 `json:"event_ids"`
	EntityID *int64  `json:"entity_id"`
}

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,120}$`)

func readDossier(ws, slug string) (dossier, bool) {
	var d dossier
	if ws == "" || !slugRe.MatchString(slug) {
		return d, false
	}
	b, err := os.ReadFile(filepath.Join(ws, "dossiers", slug+".json"))
	if err != nil || json.Unmarshal(b, &d) != nil {
		return d, false
	}
	if d.Label == "" {
		d.Label = slug
	}
	return d, true
}

// Resolve loads what the scope matches: names and aliases, linked ids.
func (s *Scope) Resolve(ctx context.Context, q Querier, workspace string) error {
	if s.resolved {
		return nil
	}
	s.resolved = true
	words := append([]string{}, s.Terms...)
	addEntity := func(id int64) {
		var name string
		var aliases []string
		if q.QueryRow(ctx, "SELECT name, coalesce(aliases, '{}') FROM entities WHERE id=$1", id).Scan(&name, &aliases) != nil {
			return
		}
		s.entityIDs = append(s.entityIDs, id)
		words = append(words, name)
		n := 0
		for _, a := range aliases {
			if usableAlias(a) && n < 8 {
				words = append(words, a)
				n++
			}
		}
	}
	switch s.Kind {
	case "entity":
		if id, err := strconv.ParseInt(s.Ref, 10, 64); err == nil {
			addEntity(id)
		}
	case "dossier":
		d, ok := readDossier(workspace, s.Ref)
		if ok {
			s.eventIDs = d.EventIDs
			if d.EntityID != nil {
				addEntity(*d.EntityID)
			}
		}
		rows, err := q.Query(ctx, `SELECT coalesce(document_id, 0), coalesce(news_item_id, 0), coalesce(sighting_id, 0)
			FROM dossier_items WHERE dossier_slug=$1`, s.Ref)
		if err == nil {
			for rows.Next() {
				var doc, news, sg int64
				if rows.Scan(&doc, &news, &sg) == nil {
					if doc > 0 {
						s.docIDs = append(s.docIDs, doc)
					}
					if news > 0 {
						s.newsIDs = append(s.newsIDs, news)
					}
					if sg > 0 {
						s.sightingIDs = append(s.sightingIDs, sg)
					}
				}
			}
			rows.Close()
		}
	}
	s.words = dedupWords(words)
	s.pattern = wordsPattern(s.words)
	return nil
}

// Words are what the scope matches by text.
func (s *Scope) Words() []string { return s.words }

func usableAlias(a string) bool {
	n := len([]rune(a))
	return n >= 3 && n <= 60 && !strings.ContainsAny(a, "()'’\"") && !strings.Contains(strings.ToLower(a), " report")
}

func dedupWords(ws []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range ws {
		w = strings.Join(strings.Fields(w), " ")
		if len([]rune(w)) < 3 || seen[strings.ToLower(w)] {
			continue
		}
		seen[strings.ToLower(w)] = true
		out = append(out, w)
	}
	return out
}

// wordsPattern is a case-insensitive Postgres regex matching any of the words as whole words.
func wordsPattern(words []string) string {
	if len(words) == 0 {
		return ""
	}
	var alts []string
	for _, w := range words {
		alts = append(alts, regexp.QuoteMeta(w))
	}
	return `(^|[^[:alnum:]])(` + strings.Join(alts, "|") + `)($|[^[:alnum:]])`
}

// ── SQL predicates ──────────────────────────────────────────────────────────────────────────────────────────

// sqlArgs collects query parameters.
type sqlArgs struct{ v []any }

func (a *sqlArgs) add(x any) string {
	a.v = append(a.v, x)
	return "$" + strconv.Itoa(len(a.v))
}

func or(parts []string) string {
	if len(parts) == 0 {
		return "FALSE"
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

func (s *Scope) text(a *sqlArgs, expr string) []string {
	if s.pattern == "" {
		return nil
	}
	return []string{"(" + expr + ") ~* " + a.add(s.pattern)}
}

// newsPred is the predicate on rss_items i.
func (s *Scope) newsPred(a *sqlArgs) string {
	if s.All() {
		return "TRUE"
	}
	p := s.text(a, "coalesce(i.title,'') || ' ' || coalesce(i.summary,'')")
	if len(s.newsIDs) > 0 {
		p = append(p, "i.id = ANY("+a.add(s.newsIDs)+")")
	}
	if len(s.entityIDs) > 0 {
		p = append(p, "EXISTS (SELECT 1 FROM rss_item_entities x WHERE x.item_id = i.id AND x.entity_id = ANY("+a.add(s.entityIDs)+"))")
	}
	return or(p)
}

// docPred is the predicate on documents d.
func (s *Scope) docPred(a *sqlArgs) string {
	if s.All() {
		return "TRUE"
	}
	p := s.text(a, "coalesce(d.title,'') || ' ' || coalesce(d.meta->>'description','')")
	if len(s.docIDs) > 0 {
		p = append(p, "d.id = ANY("+a.add(s.docIDs)+")")
	}
	return or(p)
}

// reportPred is the predicate on sightings s.
func (s *Scope) reportPred(a *sqlArgs) string {
	if s.All() {
		return "TRUE"
	}
	p := s.text(a, "coalesce(s.summary,'') || ' ' || coalesce(s.location,'')")
	if len(s.sightingIDs) > 0 {
		p = append(p, "s.id = ANY("+a.add(s.sightingIDs)+")")
	}
	if len(s.eventIDs) > 0 {
		p = append(p, "s.id IN (SELECT sighting_id FROM event_sightings WHERE event_id = ANY("+a.add(s.eventIDs)+"))")
	}
	if len(s.docIDs) > 0 {
		p = append(p, "s.document_id = ANY("+a.add(s.docIDs)+")")
	}
	return or(p)
}

// incidentPred is the predicate on events ev (incidents).
func (s *Scope) incidentPred(a *sqlArgs) string {
	if s.All() {
		return "TRUE"
	}
	p := s.text(a, "coalesce(ev.place,'') || ' ' || coalesce(ev.summary,'')")
	if len(s.eventIDs) > 0 {
		p = append(p, "ev.id = ANY("+a.add(s.eventIDs)+")")
	}
	return or(p)
}

// flapPred is the predicate on flaps f.
func (s *Scope) flapPred(a *sqlArgs) string {
	if s.All() {
		return "TRUE"
	}
	p := s.text(a, "coalesce(f.name,'') || ' ' || coalesce(f.place,'') || ' ' || coalesce(f.description,'')")
	if len(s.eventIDs) > 0 {
		p = append(p, "EXISTS (SELECT 1 FROM flap_reports fr JOIN event_sightings es ON es.sighting_id = fr.sighting_id "+
			"WHERE fr.flap_id = f.id AND es.event_id = ANY("+a.add(s.eventIDs)+"))")
	}
	return or(p)
}

// titlePred matches a title column (claim threads, disputes).
func (s *Scope) titlePred(a *sqlArgs, col string) string {
	if s.All() {
		return "TRUE"
	}
	return or(s.text(a, "coalesce("+col+",'')"))
}
