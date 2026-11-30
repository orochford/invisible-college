package clijobs

// Graph extraction (graph_tools.graph_extract run as the import's operator tool, importer.extract_graph and
// mark_graphed, datasets.rebuild_graph, cli job_graph): a document's pages, five at a time, go to a cheap model
// with EXTRACT_PROMPT; the entities and relations it returns are merged into the graph (graph.GraphStore:
// upsert by name or alias within a type, links de-duplicated per triple), each relation's quote located on its
// page and stored as evidence. The prompt is copied verbatim.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"

	"dixie/internal/llm"
	"dixie/internal/modelcheck"
)

func init() {
	register(&Command{
		Name: "graph",
		Opts: []Opt{Str("--collection", nil).S("-c"), Str("--scope", nil).OneOf("pages", "marks"), Int("--max-pages", 40),
			Int("--concurrency", 4), Bool("--redo"), Str("--model", nil), Bool("--parallel-pages"), Int("--doc", nil)},
		Run: runGraph,
	})
}

var (
	entityTypes        = []string{"person", "org", "place", "event", "program", "claim", "concept", "artifact", "document", "date"}
	suggestedRelations = []string{"works_for", "member_of", "leads", "founded", "funded", "part_of", "located_in",
		"participated_in", "witnessed", "testified_to", "reported", "investigated", "authored", "cites", "mentions",
		"supports", "contradicts", "same_as", "preceded", "caused", "related_to", "affiliated_with", "owns", "accused"}
)

const extractPrompt = `Extract a knowledge graph from the text below, for a research project.

Return ONLY one JSON object:
{"entities": [{"name": "...", "type": "<one of {types}>", "aliases": ["..."], "description": "one short line"}],
  "relations": [{"src": "<entity name>", "rel": "<relation>", "dst": "<entity name>",
                 "date_from": "YYYY[-MM[-DD]] or null", "date_to": "... or null",
                 "quote": "<the exact words from the text that state this relation>"}]}

Rules:
- Only what the text states. No outside knowledge, no guesses.
- Use full names ("David Fravor", not "Fravor"); put short forms in aliases.
- Prefer these relations: {rels}. Use snake_case.
- Every relation needs a quote copied exactly from the text.
- Claims or allegations can be entities of type "claim" (name = a short statement).

TEXT:
{text}`

// ── the graph store (graph.GraphStore) ─────────────────────────────────────────────────────────────────────

type gEntity struct {
	ID      int64
	Name    string
	Aliases []string
}

func gNorm(name string) string { return strings.Join(PyFields(name), " ") }

func gDedupe(names []string, exclude string) []string {
	seen := map[string]bool{}
	if exclude != "" {
		seen[PyLower(exclude)] = true
	}
	out := []string{}
	for _, n := range names {
		if n != "" && !seen[PyLower(n)] {
			seen[PyLower(n)] = true
			out = append(out, n)
		}
	}
	return out
}

// gFind is GraphStore.find: exact (case-insensitive) name or alias, optionally within a type; then the
// letters-and-digits key for names of 4+ such characters.
func (e *Env) gFind(ctx context.Context, name string, typ *string) (*gEntity, error) {
	name = gNorm(name)
	var g gEntity
	err := e.Pool.QueryRow(ctx, "SELECT e.id, e.name, e.aliases FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND "+
		"(lower(e.name)=lower($1) OR lower($1) = ANY(SELECT lower(a) FROM unnest(e.aliases) a)) "+
		"ORDER BY (lower(e.name)=lower($1)) DESC, e.id LIMIT 1", name, typ).Scan(&g.ID, &g.Name, &g.Aliases)
	if err == nil {
		return &g, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	key := entityKey(name)
	if runeLen(key) < 4 {
		return nil, nil
	}
	err = e.Pool.QueryRow(ctx, "SELECT e.id, e.name, e.aliases FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND "+
		"lower(regexp_replace(e.name, '[^a-zA-Z0-9]', '', 'g'))=$1 ORDER BY e.id LIMIT 1", key, typ).Scan(&g.ID, &g.Name, &g.Aliases)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &g, nil
}

func (e *Env) gGet(ctx context.Context, id int64) (*gEntity, error) {
	var g gEntity
	err := e.Pool.QueryRow(ctx, "SELECT id, name, aliases FROM entities WHERE id=$1", id).Scan(&g.ID, &g.Name, &g.Aliases)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &g, err
}

// gResolve is GraphStore.resolve(ref): an id (all digits), or a name/alias of any type.
func (e *Env) gResolve(ctx context.Context, ref string) (*gEntity, error) {
	if isDigits(PyStrip(ref)) {
		n, _ := pyInt(PyStrip(ref))
		return e.gGet(ctx, int64(n))
	}
	return e.gFind(ctx, ref, nil)
}

// gUpsert is GraphStore.upsert: the entity with that name (or one of the aliases) in the type, gaining the
// aliases and a description if it had none, or a new one. Returns (entity, created).
func (e *Env) gUpsert(ctx context.Context, name, typ string, aliases []string, desc, by string) (*gEntity, bool, error) {
	name = gNorm(name)
	typ = PyLower(PyStrip(typ))
	if typ == "" {
		typ = "concept"
	}
	if name == "" {
		return nil, false, valueError("entity name is empty")
	}
	var al []string
	for _, a := range aliases {
		if n := gNorm(a); n != "" && PyLower(n) != PyLower(name) {
			al = append(al, n)
		}
	}
	existing, err := e.gFind(ctx, name, &typ)
	if err != nil {
		return nil, false, err
	}
	for _, a := range al {
		if existing != nil {
			break
		}
		if existing, err = e.gFind(ctx, a, &typ); err != nil {
			return nil, false, err
		}
	}
	if existing != nil {
		merged := gDedupe(append(append(append([]string{}, existing.Aliases...), al...), name), existing.Name)
		if _, err := e.Pool.Exec(ctx, "UPDATE entities SET aliases=$2, description=CASE WHEN description='' THEN $3 ELSE description END, "+
			"attrs = attrs || $4::jsonb, updated_at=now() WHERE id=$1", existing.ID, merged, desc, "{}"); err != nil {
			return nil, false, err
		}
		g, err := e.gGet(ctx, existing.ID)
		return g, false, err
	}
	var id int64
	if err := e.Pool.QueryRow(ctx, "INSERT INTO entities(name,type,aliases,description,created_by,attrs) VALUES($1,$2,$3,$4,$5,$6::jsonb) "+
		"RETURNING id", name, typ, gDedupe(al, name), desc, by, "{}").Scan(&id); err != nil {
		return nil, false, err
	}
	g, err := e.gGet(ctx, id)
	return g, true, err
}

// gLink is GraphStore.link (no note or confidence): the relation's id, and whether it is new.
func (e *Env) gLink(ctx context.Context, src int64, rel string, dst int64, dateFrom, dateTo any, by string) (int64, bool, error) {
	rel = strings.ReplaceAll(PyLower(PyStrip(rel)), " ", "_")
	if src == dst {
		return 0, false, valueError("an entity cannot be linked to itself")
	}
	for i, v := range []any{dateFrom, dateTo} {
		if v != nil {
			if _, ok := v.(string); !ok { // asyncpg refuses a non-str for a text column
				return 0, false, &PyError{"DataError", fmt.Sprintf("invalid input for query argument $%d: %s (expected str, got %s)",
					4+i, jRepr(v), pyTypeName(v))}
			}
		}
	}
	var rid int64
	err := e.Pool.QueryRow(ctx, "SELECT id FROM relations WHERE src_id=$1 AND rel=$2 AND dst_id=$3", src, rel, dst).Scan(&rid)
	if err == nil {
		_, err := e.Pool.Exec(ctx, "UPDATE relations SET note=CASE WHEN $2<>'' THEN $2 ELSE note END, confidence=coalesce($3,confidence), "+
			"date_from=coalesce($4,date_from), date_to=coalesce($5,date_to) WHERE id=$1", rid, "", nil, dateFrom, dateTo)
		return rid, false, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, false, err
	}
	err = e.Pool.QueryRow(ctx, "INSERT INTO relations(src_id,rel,dst_id,note,confidence,date_from,date_to,created_by) "+
		"VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id", src, rel, dst, "", nil, dateFrom, dateTo, by).Scan(&rid)
	return rid, err == nil, err
}

// gEvidence is GraphStore.add_evidence (entity or relation, document and page, quote): an identical row is
// reused.
func (e *Env) gEvidence(ctx context.Context, entityID, relationID *int64, docID int64, pageIdx int, quote, by string) error {
	var id int64
	err := e.Pool.QueryRow(ctx, "SELECT id FROM evidence WHERE entity_id IS NOT DISTINCT FROM $1 AND relation_id IS NOT DISTINCT FROM $2 "+
		"AND document_id IS NOT DISTINCT FROM $3 AND page_idx IS NOT DISTINCT FROM $4 AND quote=$5",
		entityID, relationID, docID, pageIdx, quote).Scan(&id)
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	_, err = e.Pool.Exec(ctx, "INSERT INTO evidence(entity_id,relation_id,document_id,page_idx,annotation_id,quote,url,created_by) "+
		"VALUES($1,$2,$3,$4,$5,$6,$7,$8)", entityID, relationID, docID, pageIdx, nil, quote, nil, by)
	return err
}

// ── pages and quotes ───────────────────────────────────────────────────────────────────────────────────────

type docPage struct {
	Idx   int
	Label string
	Text  string
}

// getPages is repo.get_pages: [(idx, label, text)]; a document stored before pages existed gets one page
// rebuilt from its chunks.
func (e *Env) getPages(ctx context.Context, docID int64) ([]docPage, error) {
	rows, err := e.Pool.Query(ctx, "SELECT idx, label, text FROM doc_pages WHERE document_id=$1 ORDER BY idx", docID)
	if err != nil {
		return nil, err
	}
	pages, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (docPage, error) {
		var p docPage
		return p, r.Scan(&p.Idx, &p.Label, &p.Text)
	})
	if err != nil || len(pages) > 0 {
		return pages, err
	}
	rows, err = e.Pool.Query(ctx, "SELECT content FROM chunks WHERE document_id=$1 ORDER BY idx", docID)
	if err != nil {
		return nil, err
	}
	parts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(parts) == 0 {
		return nil, err
	}
	return []docPage{{0, "1", strings.Join(parts, "\n\n")}}, nil
}

var wsRunRe = pyre(`\s+`)

// toolsNorm is tools._norm.
func toolsNorm(text string) string { return PyLower(PyStrip(wsRunRe.ReplaceAllString(text, " "))) }

// runeIndex is str.find in code points.
func runeIndex(text []rune, sub []rune) int {
	if len(sub) == 0 {
		return 0
	}
outer:
	for i := 0; i+len(sub) <= len(text); i++ {
		for j := range sub {
			if text[i+j] != sub[j] {
				continue outer
			}
		}
		return i
	}
	return -1
}

// locateQuote is tools.locate_quote: (page idx, start, end) in code points, exact first, then ignoring case and
// runs of whitespace; the hinted page is tried first.
func locateQuote(pages []docPage, quote string, hint *int) (int, int, int, bool) {
	order := make([]docPage, 0, len(pages))
	if hint != nil {
		for _, p := range pages {
			if p.Idx == *hint {
				order = append(order, p)
			}
		}
	}
	for _, p := range pages {
		if hint == nil || p.Idx != *hint {
			order = append(order, p)
		}
	}
	// sorted by (not the hint, idx): pages come in idx order already, the hinted ones first
	q := []rune(quote)
	for _, p := range order {
		if pos := runeIndex([]rune(p.Text), q); pos >= 0 {
			return p.Idx, pos, pos + len(q), true
		}
	}
	target := []rune(toolsNorm(quote))
	if len(target) == 0 {
		return 0, 0, 0, false
	}
	for _, p := range order {
		var norm []rune
		var mapping []int
		prevSpace := false
		for i, ch := range []rune(p.Text) {
			if pyIsSpace(ch) {
				if prevSpace || len(norm) == 0 {
					continue
				}
				norm = append(norm, ' ')
				prevSpace = true
			} else {
				norm = append(norm, []rune(PyLower(string(ch)))...)
				prevSpace = false
			}
			mapping = append(mapping, i)
		}
		if pos := runeIndex(norm, target); pos >= 0 {
			end := pos + len(target) - 1
			if pos >= len(mapping) || end >= len(mapping) {
				return 0, 0, 0, false // Python would raise IndexError here (a lower-casing that grew); treat as unlocated
			}
			return p.Idx, mapping[pos], mapping[end] + 1, true
		}
	}
	return 0, 0, 0, false
}

func runeSlice(s string, a, b int) string {
	r := []rune(s)
	a, b = max(0, min(a, len(r))), max(0, min(b, len(r)))
	if a >= b {
		return ""
	}
	return string(r[a:b])
}

// ── graph_extract ──────────────────────────────────────────────────────────────────────────────────────────

// toolError is a ToolError: execute returns (False, "Error: <msg>").
type toolError struct{ msg string }

func (t *toolError) Error() string { return t.msg }

// pyIter is `for x in v` over a decoded JSON value: lists, a dict's keys, a string's characters; nil for
// None/empty. A number raises TypeError.
func pyIter(v any) ([]any, error) {
	if !jTruthy(v) {
		return nil, nil
	}
	switch x := v.(type) {
	case []any:
		return x, nil
	case jdict:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.K
		}
		return out, nil
	case string:
		var out []any
		for _, r := range x {
			out = append(out, string(r))
		}
		return out, nil
	}
	return nil, &PyError{"TypeError", fmt.Sprintf("'%s' object is not iterable", pyTypeName(v))}
}

func attrGet(v any) (jdict, error) {
	d, ok := v.(jdict)
	if !ok {
		return nil, &PyError{"AttributeError", fmt.Sprintf("'%s' object has no attribute 'get'", pyTypeName(v))}
	}
	return d, nil
}

// graphExtractTool is graph_tools.graph_extract with ctx.agent.name = agent: the summary line it returns, or
// an error (ToolError: "Error: ..." in the tool's output; others: "Error: Type: msg").
func (e *Env) graphExtractTool(ctx context.Context, docID int64, scope string, start, count int, model, agent string) (string, error) {
	pages, err := e.getPages(ctx, docID)
	if err != nil {
		return "", err
	}
	if len(pages) == 0 {
		return "", &toolError{fmt.Sprintf("no document %d", docID)}
	}
	title := fmt.Sprintf("doc %d", docID)
	e.Pool.QueryRow(ctx, "SELECT title FROM documents WHERE id=$1", docID).Scan(&title)
	type unit struct {
		idx  int
		text string
	}
	var units []unit
	if scope == "marks" {
		rows, err := e.Pool.Query(ctx, "SELECT page_idx, coalesce(quote, ''), coalesce(note, '') FROM annotations WHERE document_id=$1 "+
			"ORDER BY document_id, page_idx, start_offset NULLS LAST, id LIMIT 500", docID)
		if err != nil {
			return "", err
		}
		type mark struct {
			p           int
			quote, note string
		}
		marks, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (mark, error) {
			var m mark
			return m, r.Scan(&m.p, &m.quote, &m.note)
		})
		if err != nil {
			return "", err
		}
		if len(marks) == 0 {
			return "", &toolError{"this document has no highlights or notes; use scope 'pages'"}
		}
		var order []int
		byPage := map[int][]string{}
		for _, m := range marks {
			if _, ok := byPage[m.p]; !ok {
				order = append(order, m.p)
			}
			s := m.quote
			if m.note != "" {
				s += "  [note: " + m.note + "]"
			}
			byPage[m.p] = append(byPage[m.p], s)
		}
		sortInts(order)
		for _, p := range order {
			units = append(units, unit{p, strings.Join(byPage[p], "\n")})
		}
	} else {
		from := max(start, 1) - 1
		n := max(1, min(count, 30))
		for i := from; i < len(pages) && i < from+n; i++ {
			r := []rune(pages[i].Text)
			for j := 0; j < len(r); j += 6000 {
				units = append(units, unit{pages[i].Idx, string(r[j:min(j+6000, len(r))])})
			}
		}
	}
	ref, err := e.resolve(ctx, model)
	if err != nil {
		if errors.Is(err, llm.ErrModelUnavailable) {
			return "", &toolError{err.Error()}
		}
		return "", err
	}
	byIdx := map[int]docPage{}
	for i, p := range pages {
		byIdx[i] = p // pages[page_idx] in Python indexes the list
	}
	var nEnt, nRel, nEv int
	var created []string
	var errs []string
	base := e.graphPrompt() // Python's, with the creature type and rule in an area with the creatures module
	types := e.graphTypes()
	var cr *crGraph
	if e.Creatures {
		cr = &crGraph{e: e}
	}
	for _, u := range units {
		prompt := strings.Replace(base, "{text}", "(from \""+title+"\")\n"+u.text, 1)
		raw, err := retry(ctx, 5, 20, func() (string, error) {
			res, err := e.model().Complete(ctx, ref, []llm.Message{llm.User(prompt)}, llm.Options{Temperature: llm.Temp(0.1),
				MaxTokens: 4000, Meta: llm.Meta{Kind: "graph_extract", Agent: agent}})
			return res.Text, err
		})
		var data jdict
		if err == nil {
			data, err = jsonObject(raw)
		}
		if err != nil { // one bad unit should not sink the whole extraction
			errs = append(errs, fmt.Sprintf("page %d: %s: %s", u.idx+1, excName(err), Trunc(excMsg(err), 80)))
			continue
		}
		ids := map[string]int64{}
		ents, err := pyIter(data.g("entities"))
		if err != nil {
			return "", err
		}
		for _, ev := range ents {
			ent, err := attrGet(ev)
			if err != nil {
				return "", err
			}
			name := PyStrip(jOrStr(ent.g("name")))
			if name == "" {
				continue
			}
			etype := PyLower(jOrStr(ent.g("type")))
			if etype == "" {
				etype = "concept"
			}
			if !contains(types, etype) {
				etype = "concept"
			}
			if isJunk(name, etype) {
				continue
			}
			al, err := pyIter(ent.g("aliases"))
			if err != nil {
				return "", err
			}
			var aliases []string
			for _, a := range al {
				aliases = append(aliases, jStr(a))
			}
			var g *gEntity
			isNew := false
			c, err := cr.match(ctx, name, etype, aliases) // a register creature: its own node
			if err != nil {
				return "", err
			}
			if c != nil {
				if g, err = cr.upsert(ctx, c, name, aliases, agent); err == nil && g == nil {
					continue
				}
			} else {
				g, isNew, err = e.gUpsert(ctx, name, etype, aliases, jOrStr(ent.g("description")), agent)
			}
			if err != nil {
				return "", err
			}
			ids[PyLower(name)] = g.ID
			for _, a := range g.Aliases {
				if _, ok := ids[PyLower(a)]; !ok {
					ids[PyLower(a)] = g.ID
				}
			}
			if isNew {
				nEnt++
				created = append(created, g.Name)
			}
			if err := e.gEvidence(ctx, &g.ID, nil, docID, u.idx, "", agent); err != nil {
				return "", err
			}
		}
		relsIn, err := pyIter(data.g("relations"))
		if err != nil {
			return "", err
		}
		for _, rv := range relsIn {
			r, err := attrGet(rv)
			if err != nil {
				return "", err
			}
			s, d := jOrStr(r.g("src")), jOrStr(r.g("dst"))
			rel := jOrStr(r.g("rel"))
			if rel == "" {
				rel = "related_to"
			}
			if s == "" || d == "" {
				continue
			}
			_, sKnown := ids[PyLower(s)]
			_, dKnown := ids[PyLower(d)]
			if (!sKnown && isJunk(s, "concept")) || (!dKnown && isJunk(d, "concept")) {
				continue
			}
			endpoint := func(n string) (int64, error) {
				if id, ok := ids[PyLower(n)]; ok && id != 0 {
					return id, nil
				}
				g, err := e.gResolve(ctx, n)
				if err != nil {
					return 0, err
				}
				if g == nil {
					if g, _, err = e.gUpsert(ctx, n, "concept", nil, "", agent); err != nil {
						return 0, err
					}
				}
				return g.ID, nil
			}
			sid, err := endpoint(s)
			if err != nil {
				return "", err
			}
			did, err := endpoint(d)
			if err != nil {
				return "", err
			}
			if sid == did {
				continue
			}
			orNone := func(v any) any {
				if !jTruthy(v) {
					return nil
				}
				return v
			}
			rid, isNew, err := e.gLink(ctx, sid, rel, did, orNone(r.g("date_from")), orNone(r.g("date_to")), agent)
			if err != nil {
				return "", err
			}
			if isNew {
				nRel++
			}
			quote := jOrStr(r.g("quote"))
			exact := ""
			if p, ok := byIdx[u.idx]; ok && quote != "" && u.idx < len(pages) {
				if _, a, b, found := locateQuote([]docPage{p}, quote, nil); found {
					exact = runeSlice(p.Text, a, b)
				}
			}
			if err := e.gEvidence(ctx, nil, &rid, docID, u.idx, exact, agent); err != nil {
				return "", err
			}
			if exact != "" {
				nEv++
			}
		}
	}
	out := fmt.Sprintf("Extracted from doc %d (%s, %d unit(s)) with %s: %d new entities, %d new relations, %d relations "+
		"with a located quote.", docID, scope, len(units), ref.Label(), nEnt, nRel, nEv)
	if len(created) > 0 {
		out += "\nNew: " + strings.Join(created[:min(40, len(created))], ", ")
	}
	if len(errs) > 0 {
		out += "\nSkipped: " + strings.Join(errs, "; ")
	}
	return out, nil
}

// excMsg is str(exc).
func excMsg(err error) string {
	var pe *PyError
	if errors.As(err, &pe) {
		return pe.Msg
	}
	return err.Error()
}

func sortInts(xs []int) {
	for i := 1; i < len(xs); i++ {
		for j := i; j > 0 && xs[j] < xs[j-1]; j-- {
			xs[j], xs[j-1] = xs[j-1], xs[j]
		}
	}
}

// execGraphExtract is tools.execute(ctx, "graph_extract", ...): (ok, output).
func (e *Env) execGraphExtract(ctx context.Context, docID int64, scope string, start, count int, model string) (bool, string) {
	out, err := e.graphExtractTool(ctx, docID, scope, start, count, model, "import")
	if err != nil {
		var te *toolError
		if errors.As(err, &te) {
			return false, "Error: " + te.msg
		}
		return false, "Error: " + pyExcText(err)
	}
	return true, out
}

var unitsRe = regexp.MustCompile(`\((?:pages|marks), (\d+) unit\(s\)\)`)

// allSkipped is importer._all_skipped.
func allSkipped(out string) bool {
	m := unitsRe.FindStringSubmatch(out)
	if m == nil || !strings.Contains(out, "Skipped:") {
		return false
	}
	n, _ := strconv.Atoi(m[1])
	_, rest, _ := strings.Cut(out, "Skipped:")
	return len(strings.Split(rest, "; ")) >= n
}

var (
	totEntRe = regexp.MustCompile(`(\d+) [^,.]*new entities`)
	totRelRe = regexp.MustCompile(`(\d+) [^,.]*new relations`)
	totQRe   = regexp.MustCompile(`(\d+) [^,.]*with a located quote`)
)

// extractGraph is importer.extract_graph: the document's first maxPages pages in pieces of five; with a shared
// limiter (calls) the pieces run in parallel, else one after another. More than half the pieces failing is an
// error (the document is not marked done).
func (e *Env) extractGraph(ctx context.Context, docID int64, pages int, model string, maxPages int, calls chan struct{},
	label string) (string, error) {
	var mu sync.Mutex
	tot := map[string]int{}
	var starts []int
	for s := 1; s <= min(pages, maxPages); s += 5 {
		starts = append(starts, s)
	}
	done := 0
	piece := func(st int) {
		if calls != nil {
			calls <- struct{}{}
		}
		ok, out := e.execGraphExtract(ctx, docID, "pages", st, min(5, maxPages-st+1), model)
		if calls != nil {
			<-calls
		}
		mu.Lock()
		defer mu.Unlock()
		for _, x := range []struct {
			re  *regexp.Regexp
			key string
		}{{totEntRe, "ent"}, {totRelRe, "rel"}, {totQRe, "q"}} {
			if ok {
				if m := x.re.FindStringSubmatch(out); m != nil {
					n, _ := strconv.Atoi(m[1])
					tot[x.key] += n
				}
			}
		}
		if !ok || allSkipped(out) {
			tot["failed"]++
		}
		done++
		if len(starts) > 40 && done%40 == 0 {
			l := label
			if l == "" {
				l = fmt.Sprintf("doc %d", docID)
			}
			e.Sayf("  %s: %d/%d pieces, %d entities", l, done, len(starts), tot["ent"])
		}
	}
	if calls == nil {
		for _, st := range starts {
			piece(st)
		}
	} else {
		var wg sync.WaitGroup
		for _, st := range starts {
			wg.Add(1)
			go func(st int) { defer wg.Done(); piece(st) }(st)
		}
		wg.Wait()
	}
	if len(starts) > 0 && float64(tot["failed"]) > float64(len(starts))/2 {
		return "", &PyError{"RuntimeError", fmt.Sprintf("%d of %d pieces failed (model errors); not marked as done, "+
			"so the next run tries again", tot["failed"], len(starts))}
	}
	out := fmt.Sprintf("%d entities, %d relations, %d quoted", tot["ent"], tot["rel"], tot["q"])
	if tot["failed"] > 0 {
		out += fmt.Sprintf(", %d piece(s) failed", tot["failed"])
	}
	return out, nil
}

// markGraphed is importer.mark_graphed; it also ends the document's wait for graph extraction.
func (e *Env) markGraphed(ctx context.Context, docID int64, scope string, pages int) error {
	b, err := jdict{{"graph", jdict{{"scope", scope}, {"pages", pages}, {"at", pyIsoNow()}}}}.MarshalJSON()
	if err != nil {
		return err
	}
	_, err = e.Pool.Exec(ctx, "UPDATE documents SET meta = (meta - 'graph_pending') || $2::jsonb, updated_at=now() WHERE id=$1",
		docID, string(b))
	return err
}

// noModelNote is why a step that needs a chat model was skipped.
const noModelNote = modelcheck.NotReady

// markGraphPending records that the document waits for graph extraction (meta.graph_pending: the scope, the
// pages and why it was not done). `dixie graph` with no collection takes these; the dashboard's Get started
// counts them; markGraphed clears the mark.
func (e *Env) markGraphPending(ctx context.Context, docID int64, scope string, pages int, reason string) error {
	return e.mergeMeta(ctx, docID, jdict{{"graph_pending", jdict{{"scope", scope}, {"pages", pages}, {"reason", reason},
		{"at", pyIsoNow()}}}})
}

// modelProblem says why the model name (an alias or a model string) cannot run here ("" = it can, or the
// commands run against a test stub rather than the real client).
func (e *Env) modelProblem(ctx context.Context, name string) string {
	if _, real := e.model().(*llm.Client); !real {
		return ""
	}
	_, problem := modelcheck.State(ctx, e.Pool, name, "")
	return problem
}

// PendingGraphCount is the number of documents waiting for graph extraction (meta.graph_pending).
func PendingGraphCount(ctx context.Context, q llm.Querier) int {
	var n int
	q.QueryRow(ctx, "SELECT count(*) FROM documents WHERE meta ? 'graph_pending'").Scan(&n)
	return n
}

// ── rebuild_graph and the graph command ────────────────────────────────────────────────────────────────────

type collDoc struct {
	ID        int64
	Title     string
	Meta      map[string]any
	PageCount int
}

// collectionDocs is repo.list_documents(collection_id=..., limit=100000, order="title").
func (e *Env) collectionDocs(ctx context.Context, collID int64) ([]collDoc, error) {
	rows, err := e.Pool.Query(ctx, "SELECT d.id, d.title, d.meta::text, (SELECT count(*) FROM doc_pages pg WHERE pg.document_id=d.id) "+
		"FROM documents d WHERE d.collection_id=$1 ORDER BY lower(d.title) LIMIT 100000", collID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (collDoc, error) {
		var d collDoc
		var meta string
		err := r.Scan(&d.ID, &d.Title, &meta, &d.PageCount)
		d.Meta, _ = jsonDecodePy(meta).(map[string]any)
		if d.Meta == nil {
			d.Meta = map[string]any{}
		}
		return d, err
	})
}

func metaAt(meta map[string]any, key string) map[string]any {
	m, _ := meta[key].(map[string]any)
	return m
}

// rebuildGraph is datasets.rebuild_graph. With no usable model nothing is called: the documents that need
// pages extracted are marked as waiting (graph_pending) and the line says so.
func (e *Env) rebuildGraph(ctx context.Context, c *collection, scope string, maxPages, concurrency int, redo bool,
	model string, parallelPages bool) (string, error) {
	if scope == "" {
		scope = "pages"
		if c.Kind == "books" {
			scope = "marks"
		}
	}
	docs, err := e.collectionDocs(ctx, c.ID)
	if err != nil {
		return "", err
	}
	var todo []collDoc
	for _, d := range docs {
		if redo || !pyTruthy(metaAt(d.Meta, "graph")["at"]) {
			todo = append(todo, d)
		}
	}
	if len(todo) > 0 {
		if problem := e.modelProblem(ctx, model); problem != "" {
			return e.graphSkipped(ctx, todo, scope, maxPages, problem), nil
		}
	}
	counts := e.graphDocs(ctx, todo, scope, maxPages, concurrency, model, parallelPages)
	counts["skipped"] = len(docs) - len(todo)
	out := fmt.Sprintf("graph from %s of %d document(s) in %s", scope, counts["done"], c.Name)
	if counts["skipped"] > 0 {
		out += fmt.Sprintf("; %d already done", counts["skipped"])
	}
	if counts["no_marks"] > 0 {
		out += fmt.Sprintf("; %d without highlights", counts["no_marks"])
	}
	if counts["failed"] > 0 {
		out += fmt.Sprintf("; %d failed", counts["failed"])
	}
	return out, nil
}

// graphSkipped marks the documents as waiting for graph extraction (pages only: highlights come later, by
// hand) and is the line saying why nothing was extracted.
func (e *Env) graphSkipped(ctx context.Context, todo []collDoc, scope string, maxPages int, problem string) string {
	marked := 0
	if scope == "pages" {
		for _, d := range todo {
			if e.markGraphPending(ctx, d.ID, scope, min(max(d.PageCount, 1), maxPages), problem) == nil {
				marked++
			}
		}
	}
	out := fmt.Sprintf("graph extraction skipped for %d document(s): %s", len(todo), noModelNote)
	if marked > 0 {
		out += fmt.Sprintf("; %d waiting for it", marked)
	}
	return out
}

// graphDocs extracts the graph of each document (concurrency documents at a time, or with parallelPages that
// many model calls across all pieces) and marks it done. Counts: done, failed, no_marks.
func (e *Env) graphDocs(ctx context.Context, todo []collDoc, scope string, maxPages, concurrency int, model string,
	parallelPages bool) map[string]int {
	docSem := make(chan struct{}, max(1, concurrency))
	var calls chan struct{}
	if parallelPages {
		docSem = make(chan struct{}, 10000)
		calls = make(chan struct{}, max(1, concurrency))
	}
	var mu sync.Mutex
	counts := map[string]int{}
	var wg sync.WaitGroup
	for _, d := range todo {
		wg.Add(1)
		go func(d collDoc) {
			defer wg.Done()
			docSem <- struct{}{}
			defer func() { <-docSem }()
			fail := func(err error) {
				mu.Lock()
				counts["failed"]++
				mu.Unlock()
				e.Sayf("doc %d: failed %s: %s", d.ID, excName(err), Trunc(excMsg(err), 120))
			}
			var out string
			pages := 0
			if scope == "marks" {
				var one int
				err := e.Pool.QueryRow(ctx, "SELECT 1 FROM annotations WHERE document_id=$1 LIMIT 1", d.ID).Scan(&one)
				if errors.Is(err, pgx.ErrNoRows) {
					mu.Lock()
					counts["no_marks"]++
					mu.Unlock()
					return
				}
				if err != nil {
					fail(err)
					return
				}
				_, out = e.execGraphExtract(ctx, d.ID, "marks", 1, 5, "small")
			} else {
				pages = d.PageCount
				if pages == 0 {
					ps, err := e.getPages(ctx, d.ID)
					if err != nil {
						fail(err)
						return
					}
					pages = len(ps)
				}
				pages = min(pages, maxPages)
				var err error
				out, err = e.extractGraph(ctx, d.ID, pages, model, maxPages, calls, fmt.Sprintf("doc %d %s", d.ID, Trunc(d.Title, 30)))
				if err != nil {
					fail(err)
					return
				}
			}
			if err := e.markGraphed(ctx, d.ID, scope, pages); err != nil {
				fail(err)
				return
			}
			mu.Lock()
			counts["done"]++
			n := counts["done"]
			mu.Unlock()
			e.Sayf("[%d/%d] doc %d %s: %s", n, len(todo), d.ID, Trunc(d.Title, 50), Trunc(out, 120))
		}(d)
	}
	wg.Wait()
	return counts
}

// graphTargetDocs is the documents waiting for graph extraction (or, with ids, those documents), as collDocs
// with their pending scope ("" = pages).
func (e *Env) graphTargetDocs(ctx context.Context, ids []int64) ([]collDoc, error) {
	q := "SELECT d.id, d.title, d.meta::text, (SELECT count(*) FROM doc_pages pg WHERE pg.document_id=d.id) FROM documents d "
	var args []any
	if ids != nil {
		q += "WHERE d.id = ANY($1::bigint[]) ORDER BY d.id"
		args = append(args, ids)
	} else {
		q += "WHERE d.meta ? 'graph_pending' ORDER BY d.id"
	}
	rows, err := e.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (collDoc, error) {
		var d collDoc
		var meta string
		err := r.Scan(&d.ID, &d.Title, &meta, &d.PageCount)
		d.Meta, _ = jsonDecodePy(meta).(map[string]any)
		if d.Meta == nil {
			d.Meta = map[string]any{}
		}
		return d, err
	})
}

// graphPending is `graph` without --collection: the documents waiting for graph extraction (an import that
// had no usable model, or whose extraction failed), or the one document of --doc (the reader's Build graph).
func (e *Env) graphPending(ctx context.Context, a Args, model string) (string, error) {
	var ids []int64
	if a.Has("doc") {
		ids = []int64{int64(a.Int("doc"))}
	}
	docs, err := e.graphTargetDocs(ctx, ids)
	if err != nil {
		return "", err
	}
	if ids != nil && len(docs) == 0 {
		return "", valueError("no document %d", ids[0])
	}
	if len(docs) == 0 {
		return "graph: no documents are waiting for graph extraction", nil
	}
	scope := a.Str("scope")
	if scope == "" {
		scope = "pages"
	}
	if problem := e.modelProblem(ctx, model); problem != "" {
		return e.graphSkipped(ctx, docs, scope, a.Int("max_pages"), problem), nil
	}
	counts := e.graphDocs(ctx, docs, scope, a.Int("max_pages"), a.Int("concurrency"), model, a.Bool("parallel_pages"))
	what := "waiting document(s)"
	if ids != nil {
		what = fmt.Sprintf("document(s): doc %d", ids[0])
	}
	out := fmt.Sprintf("graph from %s of %d %s", scope, counts["done"], what)
	if counts["no_marks"] > 0 {
		out += fmt.Sprintf("; %d without highlights", counts["no_marks"])
	}
	if counts["failed"] > 0 {
		out += fmt.Sprintf("; %d failed", counts["failed"])
	}
	return out, nil
}

// runGraph is cli.job_graph.
func runGraph(ctx context.Context, env *Env, a Args) (any, error) {
	if !a.Has("collection") { // the documents waiting for graph extraction, or --doc
		model := a.Str("model")
		if model == "" {
			model = "role:extraction"
		}
		out, err := env.graphPending(ctx, a, model)
		if err != nil {
			return nil, err
		}
		env.Say(out)
		return out, nil
	}
	c, err := env.getCollection(ctx, a.Str("collection"))
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, valueError("no collection '%s'", a.Str("collection"))
	}
	model := a.Str("model")
	if model == "" {
		model = "role:extraction"
	}
	out, err := env.rebuildGraph(ctx, c, a.Str("scope"), a.Int("max_pages"), a.Int("concurrency"), a.Bool("redo"), model,
		a.Bool("parallel_pages"))
	if err != nil {
		return nil, err
	}
	env.Say(out)
	return out, nil
}
