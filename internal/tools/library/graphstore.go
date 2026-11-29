package library

// graph.GraphStore and format_entity_card (dixie/graph.py), as the graph tools use them.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var entityTypes = []string{"person", "org", "place", "event", "program", "claim", "concept", "artifact", "document", "date"}

type entity struct {
	ID                      int64
	Name, Type, Description string
	Aliases                 []string
	Attrs                   []byte // jsonb text, keys in Postgres order
	WikidataID              *string
	CreatedBy               string
	Degree, Sources         int64
}

func (e *entity) label() string { return e.Name + " (" + e.Type + ")" }

type edge struct {
	ID, SrcID, DstID, OtherID int64
	Rel, OtherName, OtherType string
	Direction, Note           string
	Confidence                *float32
	DateFrom, DateTo          *string
	Sources                   int64
}

// gnorm is graph._norm: whitespace runs to one space.
func gnorm(s string) string { return strings.Join(strings.FieldsFunc(s, pyIsSpace), " ") }

var nonAlnum = regexp.MustCompile(`[^a-z0-9]`)

// entityKey is graph.entity_key.
func entityKey(name string) string { return nonAlnum.ReplaceAllString(strings.ToLower(name), "") }

// gdedupe is graph._dedupe.
func gdedupe(names []string, exclude string) []string {
	seen := map[string]bool{}
	if exclude != "" {
		seen[strings.ToLower(exclude)] = true
	}
	out := []string{}
	for _, n := range names {
		if n != "" && !seen[strings.ToLower(n)] {
			seen[strings.ToLower(n)] = true
			out = append(out, n)
		}
	}
	return out
}

const entityCols = "e.id, e.name, e.type, coalesce(e.aliases, '{}'), e.description, coalesce(e.attrs, '{}'::jsonb)::text, " +
	"e.wikidata_id, e.created_by, (SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) AS degree, " +
	"(SELECT count(DISTINCT coalesce(ev.document_id::text, ev.url)) FROM evidence ev " +
	" LEFT JOIN relations r2 ON r2.id = ev.relation_id " +
	" WHERE ev.entity_id=e.id OR r2.src_id=e.id OR r2.dst_id=e.id) AS sources"

func scanEntity(row pgx.Row) (*entity, error) {
	var e entity
	var attrs string
	if err := row.Scan(&e.ID, &e.Name, &e.Type, &e.Aliases, &e.Description, &attrs, &e.WikidataID, &e.CreatedBy,
		&e.Degree, &e.Sources); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	e.Attrs = []byte(attrs)
	return &e, nil
}

type graph struct{ db *pgxpool.Pool }

func strArg(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func (g graph) find(ctx context.Context, name string, typ *string) (*entity, error) {
	name = gnorm(name)
	e, err := scanEntity(g.db.QueryRow(ctx, "SELECT "+entityCols+" FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND "+
		"(lower(e.name)=lower($1) OR lower($1) = ANY(SELECT lower(a) FROM unnest(e.aliases) a)) "+
		"ORDER BY (lower(e.name)=lower($1)) DESC, e.id LIMIT 1", name, strArg(typ)))
	if err != nil || e != nil {
		return e, err
	}
	if key := entityKey(name); len(key) >= 4 {
		return scanEntity(g.db.QueryRow(ctx, "SELECT "+entityCols+" FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND "+
			"lower(regexp_replace(e.name, '[^a-zA-Z0-9]', '', 'g'))=$1 ORDER BY e.id LIMIT 1", key, strArg(typ)))
	}
	return nil, nil
}

func (g graph) get(ctx context.Context, id int64) (*entity, error) {
	return scanEntity(g.db.QueryRow(ctx, "SELECT "+entityCols+" FROM entities e WHERE e.id=$1", id))
}

// resolve is GraphStore.resolve: an id, or a name/alias preferring the type, then any type.
func (g graph) resolve(ctx context.Context, ref string, typ *string) (*entity, error) {
	if s := strings.TrimSpace(ref); pyIsDigit(s) {
		id, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, err
		}
		return g.get(ctx, id)
	}
	e, err := g.find(ctx, ref, typ)
	if err != nil || e != nil || typ == nil {
		return e, err
	}
	return g.find(ctx, ref, nil)
}

// upsert is GraphStore.upsert(name, type, aliases, description, created_by): (entity, created).
func (g graph) upsert(ctx context.Context, name, typ string, aliases []string, desc, by string) (*entity, bool, error) {
	name = gnorm(name)
	typ = strings.ToLower(strings.TrimSpace(typ))
	if typ == "" {
		typ = "concept"
	}
	if name == "" {
		return nil, false, &ValueError{"entity name is empty"}
	}
	var al []string
	for _, a := range aliases {
		if n := gnorm(a); n != "" && strings.ToLower(n) != strings.ToLower(name) {
			al = append(al, n)
		}
	}
	existing, err := g.find(ctx, name, &typ)
	if err != nil {
		return nil, false, err
	}
	if existing == nil {
		for _, a := range al {
			if existing, err = g.find(ctx, a, &typ); err != nil {
				return nil, false, err
			} else if existing != nil {
				break
			}
		}
	}
	if existing != nil {
		merged := gdedupe(append(append(append([]string{}, existing.Aliases...), al...), name), existing.Name)
		if _, err := g.db.Exec(ctx, "UPDATE entities SET aliases=$2, description=CASE WHEN description='' THEN $3 ELSE description END, "+
			"attrs = attrs || $4::jsonb, updated_at=now() WHERE id=$1", existing.ID, merged, desc, "{}"); err != nil {
			return nil, false, err
		}
		e, err := g.get(ctx, existing.ID)
		return e, false, err
	}
	var id int64
	if err := g.db.QueryRow(ctx, "INSERT INTO entities(name,type,aliases,description,created_by,attrs) VALUES($1,$2,$3,$4,$5,$6::jsonb) "+
		"RETURNING id", name, typ, gdedupe(al, name), desc, by, "{}").Scan(&id); err != nil {
		return nil, false, err
	}
	e, err := g.get(ctx, id)
	return e, true, err
}

// link is GraphStore.link: (relation id, created).
func (g graph) link(ctx context.Context, src int64, rel string, dst int64, note string, conf *float64, from, to *string, by string) (int64, bool, error) {
	rel = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(rel)), " ", "_")
	if src == dst {
		return 0, false, &ValueError{"an entity cannot be linked to itself"}
	}
	var rid int64
	err := g.db.QueryRow(ctx, "SELECT id FROM relations WHERE src_id=$1 AND rel=$2 AND dst_id=$3", src, rel, dst).Scan(&rid)
	if err == nil {
		_, err = g.db.Exec(ctx, "UPDATE relations SET note=CASE WHEN $2<>'' THEN $2 ELSE note END, confidence=coalesce($3,confidence), "+
			"date_from=coalesce($4,date_from), date_to=coalesce($5,date_to) WHERE id=$1", rid, note, conf, strArg(from), strArg(to))
		return rid, false, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, false, err
	}
	err = g.db.QueryRow(ctx, "INSERT INTO relations(src_id,rel,dst_id,note,confidence,date_from,date_to,created_by) "+
		"VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id", src, rel, dst, note, conf, strArg(from), strArg(to), by).Scan(&rid)
	return rid, true, err
}

func (g graph) edges(ctx context.Context, id int64) ([]edge, error) {
	rows, err := g.db.Query(ctx, "SELECT r.id, r.src_id, r.rel, r.dst_id, r.note, r.confidence, r.date_from, r.date_to, "+
		"CASE WHEN r.src_id=$1 THEN 'out' ELSE 'in' END AS direction, o.id AS other_id, "+
		"o.name AS other_name, o.type AS other_type, "+
		"(SELECT count(*) FROM evidence ev WHERE ev.relation_id=r.id) AS sources "+
		"FROM relations r JOIN entities o ON o.id = CASE WHEN r.src_id=$1 THEN r.dst_id ELSE r.src_id END "+
		"WHERE (r.src_id=$1 OR r.dst_id=$1) AND ($2::text IS NULL OR r.rel=$2) "+
		"ORDER BY r.rel, direction, o.name", id, nil)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (edge, error) {
		var e edge
		return e, r.Scan(&e.ID, &e.SrcID, &e.Rel, &e.DstID, &e.Note, &e.Confidence, &e.DateFrom, &e.DateTo, &e.Direction,
			&e.OtherID, &e.OtherName, &e.OtherType, &e.Sources)
	})
}

type hop struct {
	hops int
	edge *edge
}

// neighbors is GraphStore.neighbors: breadth-first, the ids in the order they were reached.
func (g graph) neighbors(ctx context.Context, id int64, depth, limit int) (map[int64]hop, []int64, error) {
	seen := map[int64]hop{id: {0, nil}}
	order := []int64{id}
	frontier := []int64{id}
	for len(frontier) > 0 && len(seen) < limit {
		cur := frontier[0]
		frontier = frontier[1:]
		h := seen[cur].hops
		if h >= depth {
			continue
		}
		es, err := g.edges(ctx, cur)
		if err != nil {
			return nil, nil, err
		}
		for i := range es {
			if _, ok := seen[es[i].OtherID]; !ok {
				seen[es[i].OtherID] = hop{h + 1, &es[i]}
				order = append(order, es[i].OtherID)
				frontier = append(frontier, es[i].OtherID)
			}
		}
	}
	return seen, order, nil
}

// path is GraphStore.path: the shortest undirected path as edges; nil, false when there is none.
func (g graph) path(ctx context.Context, a, b int64, maxDepth int) ([]edge, bool, error) {
	type prevT struct {
		parent int64
		edge   edge
	}
	prev := map[int64]*prevT{a: nil}
	type fr struct {
		id int64
		d  int
	}
	frontier := []fr{{a, 0}}
	for len(frontier) > 0 {
		cur := frontier[0]
		frontier = frontier[1:]
		if cur.id == b {
			break
		}
		if cur.d >= maxDepth {
			continue
		}
		es, err := g.edges(ctx, cur.id)
		if err != nil {
			return nil, false, err
		}
		for _, e := range es {
			if _, ok := prev[e.OtherID]; !ok {
				prev[e.OtherID] = &prevT{cur.id, e}
				frontier = append(frontier, fr{e.OtherID, cur.d + 1})
			}
		}
	}
	if _, ok := prev[b]; !ok {
		return nil, false, nil
	}
	var out []edge
	for node := b; prev[node] != nil; node = prev[node].parent {
		out = append(out, prev[node].edge)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, true, nil
}

type evidenceIn struct {
	EntityID, RelationID, DocumentID *int64
	PageIdx                          *int
	Quote                            string
	URL                              *string
	By                               string
}

func (g graph) addEvidence(ctx context.Context, ev evidenceIn) (int64, error) {
	var id int64
	err := g.db.QueryRow(ctx, "SELECT id FROM evidence WHERE entity_id IS NOT DISTINCT FROM $1 AND relation_id IS NOT DISTINCT FROM $2 "+
		"AND document_id IS NOT DISTINCT FROM $3 AND page_idx IS NOT DISTINCT FROM $4 AND quote=$5",
		ev.EntityID, ev.RelationID, ev.DocumentID, ev.PageIdx, ev.Quote).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	err = g.db.QueryRow(ctx, "INSERT INTO evidence(entity_id,relation_id,document_id,page_idx,annotation_id,quote,url,created_by) "+
		"VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id", ev.EntityID, ev.RelationID, ev.DocumentID, ev.PageIdx, nil, ev.Quote,
		strArg(ev.URL), ev.By).Scan(&id)
	return id, err
}

type evRow struct {
	DocumentID *int64
	DocTitle   *string
	PageLabel  *string
	Quote      string
	URL        *string
	About      *string
}

func (g graph) evidenceAround(ctx context.Context, id int64) ([]evRow, error) {
	rows, err := g.db.Query(ctx, "SELECT ev.document_id, d.title AS document_title, pg.label AS page_label, ev.quote, ev.url, "+
		"CASE WHEN ev.relation_id IS NULL THEN NULL ELSE s.name || ' ' || r.rel || ' ' || t.name END AS about "+
		"FROM evidence ev LEFT JOIN relations r ON r.id=ev.relation_id "+
		"LEFT JOIN entities s ON s.id=r.src_id LEFT JOIN entities t ON t.id=r.dst_id "+
		"LEFT JOIN documents d ON d.id=ev.document_id "+
		"LEFT JOIN doc_pages pg ON pg.document_id=ev.document_id AND pg.idx=ev.page_idx "+
		"WHERE ev.entity_id=$1 OR r.src_id=$1 OR r.dst_id=$1 "+
		"ORDER BY (ev.quote <> '') DESC, ev.document_id NULLS LAST, ev.page_idx", id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (evRow, error) {
		var e evRow
		return e, r.Scan(&e.DocumentID, &e.DocTitle, &e.PageLabel, &e.Quote, &e.URL, &e.About)
	})
}

func pyFmt2(f float32) string { return fmt.Sprintf("%.2f", float64(f)) }

// formatEntityCard is graph.format_entity_card (plain text).
func formatEntityCard(e *entity, edges []edge, evidence []evRow) (string, error) {
	head := fmt.Sprintf("%s [%s] (entity %d)", e.Name, e.Type, e.ID)
	if deref(e.WikidataID) != "" {
		head += " · wikidata " + *e.WikidataID
	}
	lines := []string{head}
	if len(e.Aliases) > 0 {
		lines = append(lines, "aka "+strings.Join(e.Aliases, ", "))
	}
	if e.Description != "" {
		lines = append(lines, e.Description)
	}
	av, err := decodeOrdered(e.Attrs)
	if err != nil {
		return "", err
	}
	if obj, ok := av.(orderedObj); ok && len(obj) > 0 {
		var parts []string
		for _, x := range obj {
			switch x.v.(type) {
			case orderedObj, []any:
				continue
			}
			parts = append(parts, x.k+": "+pyStrJSON(x.v))
		}
		lines = append(lines, cut(strings.Join(parts, " · "), 400))
	}
	if len(edges) > 0 {
		lines = append(lines, "", fmt.Sprintf("%d links", len(edges)))
		for _, ed := range edges {
			arrow := "←" + ed.Rel + "— " + ed.OtherName
			if ed.Direction == "out" {
				arrow = "—" + ed.Rel + "→ " + ed.OtherName
			}
			var extra []string
			if deref(ed.DateFrom) != "" || deref(ed.DateTo) != "" {
				s := "[" + pyNoneStr(ed.DateFrom)
				if deref(ed.DateTo) != "" {
					s += "–" + *ed.DateTo
				}
				extra = append(extra, s+"]")
			}
			if ed.Confidence != nil {
				extra = append(extra, "(p="+pyFmt2(*ed.Confidence)+")")
			}
			if ed.Sources != 0 {
				extra = append(extra, fmt.Sprintf("%d src", ed.Sources))
			}
			if n := cut(ed.Note, 100); n != "" {
				extra = append(extra, n)
			}
			lines = append(lines, strings.TrimRightFunc(fmt.Sprintf("  %s (%s, entity %d, rel %d) %s", arrow, ed.OtherType, ed.OtherID,
				ed.ID, strings.Join(extra, " ")), pyIsSpace))
		}
	}
	if len(evidence) > 0 {
		lines = append(lines, "", "evidence")
		for i, ev := range evidence {
			if i == 20 {
				break
			}
			where := deref(ev.PageLabel)
			if pyIsDigit(where) {
				where = "p. " + where
			}
			src := deref(ev.URL)
			if ev.DocumentID != nil && *ev.DocumentID != 0 {
				src = strings.TrimFunc(fmt.Sprintf("doc %d %s %s", *ev.DocumentID, deref(ev.DocTitle), where), pyIsSpace)
			}
			quote, about := "", ""
			if ev.Quote != "" {
				quote = ` "` + cut(ev.Quote, 200) + `"`
			}
			if deref(ev.About) != "" {
				about = " [" + *ev.About + "]"
			}
			lines = append(lines, "  "+src+quote+about)
		}
	}
	return strings.Join(lines, "\n"), nil
}

// pyNoneStr is f"{x}" of an optional string ("None" for None).
func pyNoneStr(p *string) string {
	if p == nil {
		return "None"
	}
	return *p
}

// reEscape is Python's re.escape.
func reEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune("()[]{}?*+-|^$\\.&~# \t\n\r\v\f", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

type mention struct {
	DocumentID int64
	Idx        int
	Label      string
	Title      string
	Context    *string
	Hits       int64
}

// mentions is GraphStore.mentions.
func (g graph) mentions(ctx context.Context, e *entity, limit int) ([]mention, error) {
	var names []string
	for _, n := range append([]string{e.Name}, e.Aliases...) {
		if runeLen(n) >= 3 {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	esc := make([]string, len(names))
	for i, n := range names {
		esc[i] = reEscape(n)
	}
	pattern := `\m(` + strings.Join(esc, "|") + `)\M`
	rows, err := g.db.Query(ctx, "SELECT pg.document_id, pg.idx, pg.label, d.title, "+
		"substring(pg.text from greatest(1, position(lower($3) in lower(pg.text)) - 160) for 360) AS context, "+
		"(SELECT count(*) FROM regexp_matches(pg.text, $1, 'gi')) AS hits "+
		"FROM doc_pages pg JOIN documents d ON d.id=pg.document_id WHERE pg.text ~* $1 "+
		"ORDER BY hits DESC, pg.document_id, pg.idx LIMIT $2", pattern, limit, e.Name)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (mention, error) {
		var m mention
		return m, r.Scan(&m.DocumentID, &m.Idx, &m.Label, &m.Title, &m.Context, &m.Hits)
	})
}

type tlRow struct {
	Date, DateTo  *string
	Src, Rel, Dst string
	Note          *string
}

func (g graph) timeline(ctx context.Context, id *int64, limit int) ([]tlRow, error) {
	rows, err := g.db.Query(ctx, "SELECT r.id, coalesce(r.date_from, r.date_to) AS date, r.date_to, s.name AS src, r.rel, d.name AS dst, "+
		"r.note FROM relations r JOIN entities s ON s.id=r.src_id JOIN entities d ON d.id=r.dst_id "+
		"WHERE coalesce(r.date_from, r.date_to) IS NOT NULL AND ($1::int IS NULL OR $1 IN (r.src_id, r.dst_id)) "+
		"UNION ALL "+
		"SELECT NULL, e.attrs->>'date', NULL, e.name, 'event', '', e.description FROM entities e "+
		"WHERE e.attrs ? 'date' AND ($1::int IS NULL OR e.id=$1 OR EXISTS (SELECT 1 FROM relations r "+
		"  WHERE (r.src_id=e.id AND r.dst_id=$1) OR (r.dst_id=e.id AND r.src_id=$1))) "+
		"ORDER BY 2 LIMIT $2", id, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (tlRow, error) {
		var x tlRow
		var rid *int64
		return x, r.Scan(&rid, &x.Date, &x.DateTo, &x.Src, &x.Rel, &x.Dst, &x.Note)
	})
}

// merge is GraphStore.merge.
func (g graph) merge(ctx context.Context, keepID, mergeID int64) (*entity, error) {
	if keepID == mergeID {
		return nil, &ValueError{"cannot merge an entity into itself"}
	}
	keep, err := g.get(ctx, keepID)
	if err != nil {
		return nil, err
	}
	gone, err := g.get(ctx, mergeID)
	if err != nil || keep == nil || gone == nil {
		return nil, err
	}
	tx, err := g.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	for _, p := range [][2]string{{"src_id", "dst_id"}, {"dst_id", "src_id"}} {
		col, other := p[0], p[1]
		if _, err := tx.Exec(ctx, "UPDATE evidence ev SET relation_id = x.id FROM relations r, relations x "+
			"WHERE ev.relation_id=r.id AND r."+col+"=$2 AND x."+col+"=$1 AND x."+other+"=r."+other+" AND x.rel=r.rel", keepID, mergeID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM relations r WHERE r."+col+"=$2 AND (r."+other+"=$1 OR EXISTS (SELECT 1 FROM relations x "+
			"WHERE x."+col+"=$1 AND x."+other+"=r."+other+" AND x.rel=r.rel))", keepID, mergeID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, "UPDATE relations SET "+col+"=$1 WHERE "+col+"=$2", keepID, mergeID); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE evidence SET entity_id=$1 WHERE entity_id=$2", keepID, mergeID); err != nil {
		return nil, err
	}
	aliases := gdedupe(append(append(append([]string{}, keep.Aliases...), gone.Name), gone.Aliases...), keep.Name)
	if _, err := tx.Exec(ctx, "UPDATE entities SET aliases=$2, description=CASE WHEN description='' THEN $3 ELSE description END, "+
		"attrs = $4::jsonb || attrs, wikidata_id=coalesce(wikidata_id,$5), updated_at=now() WHERE id=$1",
		keepID, aliases, gone.Description, string(gone.Attrs), strArg(gone.WikidataID)); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM entities WHERE id=$1", mergeID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return g.get(ctx, keepID)
}

var _ = json.Marshal
var _ = sort.Strings
