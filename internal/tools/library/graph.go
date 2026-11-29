package library

// The graph tools of dixie/graph_tools.py that read and edit the graph directly.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"dixie/internal/agent"
)

func init() {
	add("graph_add", params("", "name!", "type!", "aliases", "description", "document_id", "quote"), graphAddTool)
	add("graph_link", params("", "src!", "rel!", "dst!", "src_type", "dst_type", "note", "confidence", "date_from", "date_to",
		"document_id", "page", "quote"), graphLinkTool)
	add("graph_entity", params("", "entity!"), graphEntityTool)
	add("graph_search", params("", "query", "type", "limit"), graphSearchTool)
	add("graph_neighbors", params("", "entity!", "depth"), graphNeighborsTool)
	add("graph_path", params("", "a!", "b!"), graphPathTool)
	add("graph_timeline", params("", "entity"), graphTimelineTool)
	add("graph_crossref", params("", "entity!", "record"), graphCrossrefTool)
	add("graph_merge", params("", "keep!", "merge!"), graphMergeTool)
	add("graph_delete", params("", "entity!"), graphDeleteTool)
	add("graph_unlink", params("", "relation_id!"), graphUnlinkTool)
}

func (t *tc) g() graph { return graph{t.db()} }

// entityRef is graph_tools._entity.
func (t *tc) entityRef(ctx context.Context, ref string, typ *string) (*entity, error) {
	e, err := t.g().resolve(ctx, ref, typ)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, toolErr("no entity '%s'; add it with graph_add or search with graph_search", ref)
	}
	return e, nil
}

// locate is graph_tools._locate: (page idx, exact quote).
func (t *tc) locate(ctx context.Context, docID *int64, quote *string, pg *int64) (*int, string, error) {
	q := deref(quote)
	if docID == nil || *docID == 0 {
		return nil, q, nil
	}
	pages, err := getPages(ctx, t.db(), *docID)
	if err != nil {
		return nil, "", err
	}
	if len(pages) == 0 {
		return nil, "", toolErr("no document %d", *docID)
	}
	var hint *int
	if pg != nil && *pg != 0 {
		h := int(*pg - 1)
		hint = &h
	}
	if q != "" {
		if idx, s, e, ok := locateQuote(pages, q, hint); ok {
			if idx >= len(pages) {
				return nil, "", fmt.Errorf("list index out of range")
			}
			return &idx, runeSlice(pages[idx].Text, s, e), nil
		}
	}
	return hint, q, nil
}

func graphAddTool(ctx context.Context, t *tc, a *Args) (string, error) {
	name, err := a.Str("name", "")
	if err != nil {
		return "", err
	}
	typ, err := a.Str("type", "")
	if err != nil {
		return "", err
	}
	aliases, err := a.Strs("aliases")
	if err != nil {
		return "", err
	}
	desc, err := a.Str("description", "")
	if err != nil {
		return "", err
	}
	docID, err := a.IntP("document_id")
	if err != nil {
		return "", err
	}
	quote, err := a.StrP("quote")
	if err != nil {
		return "", err
	}
	e, created, err := t.g().upsert(ctx, name, typ, aliases, desc, t.agentName())
	if err != nil {
		return "", err
	}
	if docID != nil && *docID != 0 {
		idx, exact, err := t.locate(ctx, docID, quote, nil)
		if err != nil {
			return "", err
		}
		if _, err := t.g().addEvidence(ctx, evidenceIn{EntityID: &e.ID, DocumentID: docID, PageIdx: idx, Quote: exact, By: t.agentName()}); err != nil {
			return "", err
		}
	}
	verb := "updated"
	if created {
		verb = "added"
	}
	out := fmt.Sprintf("%s entity %d: %s", verb, e.ID, e.label())
	if len(e.Aliases) > 0 {
		out += " aka " + strings.Join(e.Aliases, ", ")
	}
	return out, nil
}

func graphLinkTool(ctx context.Context, t *tc, a *Args) (string, error) {
	src, err := a.Str("src", "")
	if err != nil {
		return "", err
	}
	rel, err := a.Str("rel", "")
	if err != nil {
		return "", err
	}
	dst, err := a.Str("dst", "")
	if err != nil {
		return "", err
	}
	srcType, err := a.StrP("src_type")
	if err != nil {
		return "", err
	}
	dstType, err := a.StrP("dst_type")
	if err != nil {
		return "", err
	}
	note, err := a.Str("note", "")
	if err != nil {
		return "", err
	}
	conf, err := a.FloatP("confidence")
	if err != nil {
		return "", err
	}
	from, err := a.StrP("date_from")
	if err != nil {
		return "", err
	}
	to, err := a.StrP("date_to")
	if err != nil {
		return "", err
	}
	docID, err := a.IntP("document_id")
	if err != nil {
		return "", err
	}
	pg, err := a.IntP("page")
	if err != nil {
		return "", err
	}
	quote, err := a.StrP("quote")
	if err != nil {
		return "", err
	}
	g := t.g()
	rel = strings.NewReplacer(" ", "_", "-", "_").Replace(strings.ToLower(strings.TrimSpace(rel)))
	end := func(ref string, typ *string) (*entity, error) {
		e, err := g.resolve(ctx, ref, typ)
		if err != nil || e != nil {
			return e, err
		}
		ty := "concept"
		if typ != nil && *typ != "" {
			ty = *typ
		}
		e, _, err = g.upsert(ctx, ref, ty, nil, "", t.agentName())
		return e, err
	}
	ea, err := end(src, srcType)
	if err != nil {
		return "", err
	}
	eb, err := end(dst, dstType)
	if err != nil {
		return "", err
	}
	rid, created, err := g.link(ctx, ea.ID, rel, eb.ID, note, conf, from, to, t.agentName())
	if err != nil {
		if ve, ok := err.(*ValueError); ok {
			return "", toolErr("%s", ve.Msg)
		}
		return "", err
	}
	srcNote := ""
	if (docID != nil && *docID != 0) || deref(quote) != "" {
		idx, exact, err := t.locate(ctx, docID, quote, pg)
		if err != nil {
			return "", err
		}
		var d *int64
		if docID != nil {
			d = docID
		}
		if _, err := g.addEvidence(ctx, evidenceIn{RelationID: &rid, DocumentID: d, PageIdx: idx, Quote: exact, By: t.agentName()}); err != nil {
			return "", err
		}
		if docID != nil && *docID != 0 {
			srcNote = fmt.Sprintf(" with evidence from doc %d", *docID)
		} else {
			srcNote = " with a quote"
		}
	}
	verb := "updated"
	if created {
		verb = "linked"
	}
	return fmt.Sprintf("%s rel %d: %s —%s→ %s%s", verb, rid, ea.Name, rel, eb.Name, srcNote), nil
}

func graphEntityTool(ctx context.Context, t *tc, a *Args) (string, error) {
	ref, err := a.Str("entity", "")
	if err != nil {
		return "", err
	}
	e, err := t.entityRef(ctx, ref, nil)
	if err != nil {
		return "", err
	}
	es, err := t.g().edges(ctx, e.ID)
	if err != nil {
		return "", err
	}
	ev, err := t.g().evidenceAround(ctx, e.ID)
	if err != nil {
		return "", err
	}
	card, err := formatEntityCard(e, es, ev)
	if err != nil {
		return "", err
	}
	return agent.Truncate(card, agent.MaxOutput), nil
}

func graphSearchTool(ctx context.Context, t *tc, a *Args) (string, error) {
	query, err := a.Str("query", "")
	if err != nil {
		return "", err
	}
	typ, err := a.StrP("type")
	if err != nil {
		return "", err
	}
	limit, err := a.Int("limit", 30)
	if err != nil {
		return "", err
	}
	rows, err := t.db().Query(ctx, "SELECT "+entityCols+" FROM entities e WHERE ($2::text IS NULL OR e.type=$2) AND "+
		"($1 = '' OR e.name ILIKE '%'||$1||'%' OR e.description ILIKE '%'||$1||'%' OR "+
		" EXISTS (SELECT 1 FROM unnest(e.aliases) a WHERE a ILIKE '%'||$1||'%')) "+
		"ORDER BY (lower(e.name)=lower($1)) DESC, degree DESC, e.name LIMIT $3", gnorm(query), strArg(typ), min(max(limit, 1), 200))
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		e, err := scanEntity(rows)
		if err != nil {
			return "", err
		}
		s := fmt.Sprintf("%d: %s · %d links · %d sources", e.ID, e.label(), e.Degree, e.Sources)
		if len(e.Aliases) > 0 {
			s += " · aka " + strings.Join(e.Aliases[:min(3, len(e.Aliases))], ", ")
		}
		if e.Description != "" {
			s += " · " + cut(e.Description, 80)
		}
		lines = append(lines, s)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "No entities match.", nil
	}
	return strings.Join(lines, "\n"), nil
}

func graphNeighborsTool(ctx context.Context, t *tc, a *Args) (string, error) {
	ref, err := a.Str("entity", "")
	if err != nil {
		return "", err
	}
	depth, err := a.Int("depth", 1)
	if err != nil {
		return "", err
	}
	e, err := t.entityRef(ctx, ref, nil)
	if err != nil {
		return "", err
	}
	g := t.g()
	hood, order, err := g.neighbors(ctx, e.ID, int(min(max(depth, 1), 3)), 200)
	if err != nil {
		return "", err
	}
	lines := []string{fmt.Sprintf("%s: %d entities within %d hop(s)", e.label(), len(hood)-1, depth)}
	ids := append([]int64(nil), order...)
	sort.SliceStable(ids, func(i, j int) bool {
		hi, hj := hood[ids[i]].hops, hood[ids[j]].hops
		if hi != hj {
			return hi < hj
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids {
		h := hood[id]
		if h.edge == nil {
			continue
		}
		ed := h.edge
		parent := ed.DstID
		if ed.Direction == "out" {
			parent = ed.SrcID
		}
		var via *entity
		if h.hops > 1 {
			if via, err = g.get(ctx, parent); err != nil {
				return "", err
			}
		}
		arrow := "←" + ed.Rel + "—"
		if ed.Direction == "out" {
			arrow = "—" + ed.Rel + "→"
		}
		s := fmt.Sprintf("  [%d] %s %s (%s, entity %d)", h.hops, arrow, ed.OtherName, ed.OtherType, ed.OtherID)
		if via != nil && h.hops > 1 {
			s += " via " + via.Name
		}
		lines = append(lines, s)
	}
	return agent.Truncate(strings.Join(lines, "\n"), agent.MaxOutput), nil
}

func graphPathTool(ctx context.Context, t *tc, a *Args) (string, error) {
	ra, err := a.Str("a", "")
	if err != nil {
		return "", err
	}
	rb, err := a.Str("b", "")
	if err != nil {
		return "", err
	}
	ea, err := t.entityRef(ctx, ra, nil)
	if err != nil {
		return "", err
	}
	eb, err := t.entityRef(ctx, rb, nil)
	if err != nil {
		return "", err
	}
	g := t.g()
	path, ok, err := g.path(ctx, ea.ID, eb.ID, 6)
	if err != nil {
		return "", err
	}
	if !ok {
		return fmt.Sprintf("No path between %s and %s within 6 hops.", ea.Name, eb.Name), nil
	}
	if len(path) == 0 {
		return "Same entity.", nil
	}
	steps := make([]string, len(path))
	for i, ed := range path {
		s, err := g.get(ctx, ed.SrcID)
		if err != nil {
			return "", err
		}
		d, err := g.get(ctx, ed.DstID)
		if err != nil {
			return "", err
		}
		steps[i] = fmt.Sprintf("%s —%s→ %s (rel %d)", s.Name, ed.Rel, d.Name, ed.ID)
	}
	return fmt.Sprintf("%d hop(s):\n", len(path)) + strings.Join(steps, "\n"), nil
}

func graphTimelineTool(ctx context.Context, t *tc, a *Args) (string, error) {
	ref, err := a.StrP("entity")
	if err != nil {
		return "", err
	}
	var id *int64
	if ref != nil && *ref != "" {
		e, err := t.entityRef(ctx, *ref, nil)
		if err != nil {
			return "", err
		}
		id = &e.ID
	}
	rows, err := t.g().timeline(ctx, id, 200)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "No dated links. Add date_from/date_to with graph_link.", nil
	}
	lines := make([]string, len(rows))
	for i, r := range rows {
		s := pyNoneStr(r.Date)
		if deref(r.DateTo) != "" {
			s += "–" + *r.DateTo
		}
		s += "  " + r.Src + " " + r.Rel + " " + r.Dst
		if deref(r.Note) != "" {
			s += "  (" + cut(*r.Note, 80) + ")"
		}
		lines[i] = s
	}
	return strings.Join(lines, "\n"), nil
}

func graphCrossrefTool(ctx context.Context, t *tc, a *Args) (string, error) {
	ref, err := a.Str("entity", "")
	if err != nil {
		return "", err
	}
	record := a.Bool("record", false)
	e, err := t.entityRef(ctx, ref, nil)
	if err != nil {
		return "", err
	}
	g := t.g()
	hits, err := g.mentions(ctx, e, 50)
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		out := "No page in the library mentions " + e.Name
		if len(e.Aliases) > 0 {
			out += " or " + strings.Join(e.Aliases, ", ")
		}
		return out + ".", nil
	}
	if record {
		for _, h := range hits {
			d, idx := h.DocumentID, h.Idx
			if _, err := g.addEvidence(ctx, evidenceIn{EntityID: &e.ID, DocumentID: &d, PageIdx: &idx, By: t.agentName()}); err != nil {
				return "", err
			}
		}
	}
	docs := map[int64]bool{}
	for _, h := range hits {
		docs[h.DocumentID] = true
	}
	lines := []string{fmt.Sprintf("%s: mentioned on %d page(s) in %d document(s)", e.Name, len(hits), len(docs))}
	for _, h := range hits {
		ctxt := strings.Join(strings.FieldsFunc(deref(h.Context), pyIsSpace), " ")
		lines = append(lines, fmt.Sprintf("- doc %d %s, %s (%d×): …%s…", h.DocumentID, h.Title, pageWhere(h.Label), h.Hits, cut(ctxt, 240)))
	}
	return agent.Truncate(strings.Join(lines, "\n"), agent.MaxOutput), nil
}

func graphMergeTool(ctx context.Context, t *tc, a *Args) (string, error) {
	keep, err := a.Str("keep", "")
	if err != nil {
		return "", err
	}
	merge, err := a.Str("merge", "")
	if err != nil {
		return "", err
	}
	ea, err := t.entityRef(ctx, keep, nil)
	if err != nil {
		return "", err
	}
	eb, err := t.entityRef(ctx, merge, nil)
	if err != nil {
		return "", err
	}
	e, err := t.g().merge(ctx, ea.ID, eb.ID)
	if err != nil {
		if ve, ok := err.(*ValueError); ok {
			return "", toolErr("%s", ve.Msg)
		}
		return "", err
	}
	if e == nil {
		return "", fmt.Errorf("'NoneType' object has no attribute 'label'")
	}
	return fmt.Sprintf("merged %s into %s; aliases now %s", eb.label(), e.label(), strings.Join(e.Aliases, ", ")), nil
}

func graphDeleteTool(ctx context.Context, t *tc, a *Args) (string, error) {
	ref, err := a.Str("entity", "")
	if err != nil {
		return "", err
	}
	e, err := t.entityRef(ctx, ref, nil)
	if err != nil {
		return "", err
	}
	if _, err := t.db().Exec(ctx, "DELETE FROM entities WHERE id=$1", e.ID); err != nil {
		return "", err
	}
	return "deleted " + e.label(), nil
}

func graphUnlinkTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("relation_id", 0)
	if err != nil {
		return "", err
	}
	tag, err := t.db().Exec(ctx, "DELETE FROM relations WHERE id=$1", id)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", toolErr("no relation %d", id)
	}
	return fmt.Sprintf("deleted rel %d", id), nil
}
