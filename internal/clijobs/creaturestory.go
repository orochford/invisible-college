package clijobs

// A creature's "how the story travelled" timeline (the folklore layer of the creatures module, docs/cryptozoology.md):
// every attestation of the creature in this research area (its traditions, its linked sighting reports grouped by
// the document that holds them, and the documents attached to its physical evidence), oldest first with undated
// oral tradition at the head, and the claim-lineage engine's citation analysis over their documents
// (clCitationEdges, clAnalyse: 'cites' links in the graph, author-and-year references and titles named on the
// pages): which record cites which, and which are independent.

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/creatures"
)

func init() { creatures.StoryBuilder = CreatureStory }

// CreatureStory builds the timeline of one creature (nil when there is no such creature).
func CreatureStory(ctx context.Context, pool *pgxpool.Pool, creatureID int64) (*creatures.Story, error) {
	c, err := creatures.Get(ctx, pool, creatureID)
	if err != nil || c == nil {
		return nil, err
	}
	trads, err := creatures.ListTraditions(ctx, pool, creatures.TraditionFilter{CreatureID: creatureID})
	if err != nil {
		return nil, err
	}
	reps, err := creatures.Reports(ctx, pool, creatureID, 5000)
	if err != nil {
		return nil, err
	}
	tiers, err := creatures.Tiers(ctx, pool, creatureID)
	if err != nil {
		return nil, err
	}
	type docInfo struct {
		title, author, published *string
		year                     *int
	}
	docs := map[int64]*docInfo{}
	pages := map[int64][]*int64{}
	var docOrder []int64
	addDoc := func(id int64, page *int64) {
		if _, ok := docs[id]; !ok {
			docs[id] = &docInfo{}
			docOrder = append(docOrder, id)
		}
		if page != nil {
			p := *page
			pages[id] = append(pages[id], &p)
		}
	}
	var entries []creatures.StoryEntry
	for _, t := range trads {
		e := creatures.StoryEntry{Year: t.RecordedYear, Uncertain: t.RecordedUncertain, Stage: t.Tier, Who: t.People,
			DocumentID: t.DocumentID, PageIdx: t.PageIdx, Link: fmt.Sprintf("/creatures/%d#traditions", creatureID)}
		e.When = "undated (oral tradition)"
		if t.Recorded != nil && *t.Recorded != "" {
			e.When = "first recorded " + *t.Recorded
		}
		what := t.People + " tradition"
		if len(t.Names) > 0 {
			what += " (" + strings.Join(t.Names, ", ") + ")"
		}
		if t.SourceTexts != "" {
			what += ": " + t.SourceTexts
		}
		e.What = what
		if t.DocumentID != nil {
			addDoc(*t.DocumentID, t.PageIdx)
		}
		entries = append(entries, e)
	}
	// reports, one entry per document
	type repGroup struct {
		doc    int64
		n      int
		y0, y1 *int
		stages map[string]int
		first  creatures.Report
		pages  []*int64
	}
	groups := map[int64]*repGroup{}
	var groupOrder []int64
	for _, r := range reps {
		g := groups[r.DocumentID]
		if g == nil {
			g = &repGroup{doc: r.DocumentID, stages: map[string]int{}, first: r}
			groups[r.DocumentID] = g
			groupOrder = append(groupOrder, r.DocumentID)
		}
		g.n++
		if r.Year != nil {
			if g.y0 == nil || *r.Year < *g.y0 {
				y := *r.Year
				g.y0 = &y
			}
			if g.y1 == nil || *r.Year > *g.y1 {
				y := *r.Year
				g.y1 = &y
			}
		}
		st := tiers[r.SightingID]
		if st == "" {
			st = "not graded"
		}
		g.stages[st]++
		g.pages = append(g.pages, r.PageIdx)
		addDoc(r.DocumentID, r.PageIdx)
	}
	// evidence items' documents
	items, err := creatures.ListEvidence(ctx, pool, creatures.EvidenceFilter{CreatureID: creatureID})
	if err != nil {
		return nil, err
	}
	type evDoc struct {
		doc  int64
		page *int64
		item creatures.EvidenceItem
	}
	var evDocs []evDoc
	for _, it := range items {
		rows, err := pool.Query(ctx, `SELECT document_id, page_idx FROM evidence_sources WHERE item_id=$1
			UNION ALL SELECT document_id, page_idx FROM evidence_tests WHERE item_id=$1 AND document_id IS NOT NULL
			UNION ALL SELECT document_id, page_idx FROM evidence_custody WHERE item_id=$1 AND document_id IS NOT NULL`, it.ID)
		if err != nil {
			return nil, err
		}
		seen := map[int64]bool{}
		for rows.Next() {
			var d int64
			var p *int64
			if err := rows.Scan(&d, &p); err != nil {
				rows.Close()
				return nil, err
			}
			addDoc(d, p)
			if !seen[d] && groups[d] == nil {
				seen[d] = true
				evDocs = append(evDocs, evDoc{d, p, it})
			}
		}
		rows.Close()
	}
	if len(docOrder) > 0 {
		rows, err := pool.Query(ctx, "SELECT id, title, author, published FROM documents WHERE id = ANY($1::int[])", docOrder)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var title, author, published *string
			if err := rows.Scan(&id, &title, &author, &published); err != nil {
				rows.Close()
				return nil, err
			}
			if d := docs[id]; d != nil {
				d.title, d.author, d.published = title, author, published
				d.year = claimYearOf(published)
				if d.year != nil && *d.year == 0 {
					d.year = nil
				}
			}
		}
		rows.Close()
	}
	for i := range entries {
		if id := entries[i].DocumentID; id != nil && docs[*id] != nil {
			entries[i].DocTitle = scDerefS(docs[*id].title)
		}
	}
	for _, id := range groupOrder {
		g, d := groups[id], docs[id]
		var stages []string
		for _, st := range append(append([]string{}, creatures.ReportTiers...), "not graded") {
			if g.stages[st] > 0 {
				stages = append(stages, st)
			}
		}
		e := creatures.StoryEntry{Stage: strings.Join(stages, ", "), Who: scDerefS(d.author), DocumentID: &id,
			DocTitle: scDerefS(d.title), PageIdx: g.first.PageIdx, Link: "/atlas?s=" + strconv.FormatInt(g.first.SightingID, 10)}
		span := ""
		if g.y0 != nil {
			span = strconv.Itoa(*g.y0)
			if *g.y1 != *g.y0 {
				span += "–" + strconv.Itoa(*g.y1)
			}
		}
		switch {
		case d.year != nil:
			e.Year = d.year
			e.When = "published " + strconv.Itoa(*d.year)
			if span != "" && span != strconv.Itoa(*d.year) {
				e.When += " (reports of " + span + ")"
			}
		case g.y0 != nil:
			e.Year = g.y0
			e.When = "reports of " + span + " (publication date not known)"
			e.Uncertain = true
		default:
			e.When = "undated"
		}
		e.What = fmt.Sprintf("%d linked report(s)", g.n)
		if g.n == 1 {
			e.What = "report: " + Trunc(g.first.Summary, 160)
		}
		entries = append(entries, e)
	}
	for _, ed := range evDocs {
		d := docs[ed.doc]
		id := ed.doc
		e := creatures.StoryEntry{Stage: "evidence", Year: d.year, Who: scDerefS(d.author), DocumentID: &id,
			DocTitle: scDerefS(d.title), PageIdx: ed.page, Link: fmt.Sprintf("/evidence/%d", ed.item.ID),
			What: "on the evidence: " + ed.item.Title}
		if d.year != nil {
			e.When = "published " + strconv.Itoa(*d.year)
		} else {
			e.When = "undated"
		}
		entries = append(entries, e)
	}
	// the claim-lineage engine over the documents
	var sources []clSource
	for _, id := range docOrder {
		d := docs[id]
		sources = append(sources, clSource{doc: id, title: d.title, author: d.author, year: d.year, pages: pages[id]})
	}
	story := &creatures.Story{Documents: len(sources)}
	if len(sources) > 0 {
		edges, err := clCitationEdges(ctx, &Env{Pool: pool}, sources)
		if err != nil {
			return nil, err
		}
		an := clAnalyse(sources, edges)
		story.Edges, story.Independent = len(edges), an.independent
		for i := range entries {
			if id := entries[i].DocumentID; id != nil {
				entries[i].Cites, entries[i].CitedBy = an.cites[*id], an.citedBy[*id]
				entries[i].Independent = len(an.cites[*id]) == 0
			}
		}
	}
	// undated oral tradition first, then by year, then the other undated records
	rank := func(e creatures.StoryEntry) int {
		switch {
		case e.Year == nil && e.Stage == "tradition":
			return 0
		case e.Year != nil:
			return 1
		}
		return 2
	}
	sort.SliceStable(entries, func(i, j int) bool {
		ri, rj := rank(entries[i]), rank(entries[j])
		if ri != rj {
			return ri < rj
		}
		if ri == 1 {
			return *entries[i].Year < *entries[j].Year
		}
		return false
	})
	story.Entries = entries
	for i := range entries {
		if entries[i].Year != nil {
			story.Earliest = &entries[i]
			break
		}
	}
	if story.Earliest == nil && len(entries) > 0 {
		story.Earliest = &entries[0]
	}
	story.Note = "Citation links are found as for a claim's lineage: a 'cites' link in the graph, an author-and-year " +
		"reference or a title named on the pages that carry the record. Records without a library document are dated " +
		"but not analysed, so 'independent' means only that no link was found."
	return story, nil
}

// DescribeStory is the timeline as text, for the tools.
func DescribeStory(c *creatures.Creature, s *creatures.Story, limit int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "How the story of %s travelled: %d record(s), %d library document(s), %d citation link(s) found, "+
		"%d document(s) citing none of the others.\n", c.Name, len(s.Entries), s.Documents, s.Edges, s.Independent)
	if s.Earliest != nil {
		fmt.Fprintf(&b, "Earliest attestation: %s, %s.\n", s.Earliest.When, s.Earliest.What)
	}
	for i, e := range s.Entries {
		if limit > 0 && i >= limit {
			fmt.Fprintf(&b, "(%d more)\n", len(s.Entries)-i)
			break
		}
		fmt.Fprintf(&b, "- %s [%s] %s", e.When, e.Stage, e.What)
		if e.Uncertain {
			b.WriteString(" (date uncertain)")
		}
		if e.DocumentID != nil {
			fmt.Fprintf(&b, " (doc %d %q", *e.DocumentID, e.DocTitle)
			if len(e.Cites) > 0 {
				fmt.Fprintf(&b, "; cites doc %s", joinI64(e.Cites))
			} else {
				b.WriteString("; cites none of the others")
			}
			if len(e.CitedBy) > 0 {
				fmt.Fprintf(&b, "; cited by doc %s", joinI64(e.CitedBy))
			}
			b.WriteString(")")
		}
		b.WriteString("\n")
	}
	b.WriteString(s.Note)
	return b.String()
}

func joinI64(xs []int64) string {
	var out []string
	for _, x := range xs {
		out = append(out, strconv.FormatInt(x, 10))
	}
	return strings.Join(out, ", ")
}
