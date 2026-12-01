package web

// Research notes (/notes, core module): one list of everything the researcher wrote or added, newest first: the
// reader's highlights and notes (annotations), the notes save_note keeps in the library (documents note://…), what
// was added to dossiers (dossier_items: notes, news, passages, sightings, links, files, sightings entered by hand),
// the chat answers filed into dossiers (dossier_attachments), and the sightings entered by hand outside a dossier.
//
//	GET /notes?kind=&tag=&dossier=&doc=&by=&q=&n=   the page (filters, text search, "show more")
//	GET /notes/export.md?…same filters              the list as Markdown
//	GET /notes/sightings.csv                        every sighting entered by hand, as CSV
//	… and the editor's routes (New note, Edit, voice notes): pages_notes_write.go

import (
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"dixie/internal/dossierchat"
	"dixie/webassets"
)

func (s *Server) registerNotes() {
	s.Handle("/notes", http.HandlerFunc(s.notesPage))
	s.Handle("/notes/", http.HandlerFunc(s.notesSub))
}

// noteKinds are the kinds the list knows, in the filter's order, with their labels.
var noteKinds = [][2]string{
	{"note", "Your note"}, {"saved-news", "News item saved to Notes"}, {"highlight", "Reader highlight"}, {"reader-note", "Reader note"}, {"saved-note", "Saved note (save_note)"},
	{"dossier-note", "Dossier note"}, {"manual-sighting", "Sighting entered by hand"}, {"news", "News item in a dossier"},
	{"passage", "Passage in a dossier"}, {"sighting", "Sighting in a dossier"}, {"link", "Link in a dossier"},
	{"file", "File in a dossier"}, {"chat-answer", "Chat answer in a dossier"},
}

func noteKindLabel(k string) string {
	for _, kv := range noteKinds {
		if kv[0] == k {
			return kv[1]
		}
	}
	return k
}

// notesSQL is the union of everything listed; every part has the same columns.
const notesSQL = `WITH n AS (
SELECT CASE WHEN a.kind = 'highlight' AND a.note = '' THEN 'highlight' ELSE 'reader-note' END AS kind, a.id, a.created_at AS at,
	CASE WHEN a.updated_at > a.created_at + interval '1 second' THEN a.updated_at END AS updated, a.created_by AS by_name,
	d.title AS title, a.quote AS quote, a.note AS body, '' AS note, coalesce(a.tags, '{}') AS tags, NULL::text AS dossier,
	a.document_id AS document_id, d.title AS doc_title, pg.label AS page_label,
	'/doc/' || a.document_id || '?p=' || a.page_idx AS href, NULL::text AS url, NULL::jsonb AS meta, NULL::text AS pic
FROM annotations a JOIN documents d ON d.id = a.document_id
	LEFT JOIN doc_pages pg ON pg.document_id = a.document_id AND pg.idx = a.page_idx
UNION ALL
SELECT 'saved-note', d.id, d.created_at, CASE WHEN d.updated_at > d.created_at + interval '1 second' THEN d.updated_at END,
	coalesce(d.created_by, 'you'), d.title, '',
	coalesce((SELECT string_agg(p.text, E'\n\n' ORDER BY p.idx) FROM doc_pages p WHERE p.document_id = d.id), ''), '',
	coalesce(d.tags, '{}'), NULL, d.id, d.title, NULL, '/doc/' || d.id, NULL, NULL, NULL
FROM documents d WHERE d.source LIKE 'note://%'
UNION ALL
SELECT CASE WHEN i.kind = 'note' AND i.dossier_slug IS NULL THEN 'note' WHEN i.kind = 'note' THEN 'dossier-note'
		WHEN i.kind = 'news' AND i.dossier_slug IS NULL THEN 'saved-news'
		WHEN i.kind = 'sighting' AND coalesce((i.meta->>'manual')::boolean, false) THEN 'manual-sighting' ELSE i.kind END,
	i.id, i.added_at, i.updated_at, i.added_by, i.title, CASE WHEN i.kind = 'passage' THEN i.body ELSE '' END,
	CASE WHEN i.kind = 'passage' THEN '' ELSE i.body END, i.note, i.tags, i.dossier_slug, i.document_id, d.title, i.page_label,
	CASE WHEN i.dossier_slug IS NOT NULL THEN '/dossier/view/' || i.dossier_slug || '#item-' || i.id
		WHEN i.news_item_id IS NOT NULL THEN '/news?item=' || i.news_item_id
		WHEN i.sighting_id IS NOT NULL THEN '/atlas?s=' || i.sighting_id
		WHEN i.document_id IS NOT NULL THEN '/doc/' || i.document_id END, i.url, i.meta,
	CASE WHEN i.kind = 'news' AND r.id IS NOT NULL THEN CASE WHEN coalesce(r.image_thumb, '') <> '' THEN '/news/img/' ELSE '/news/tile/' END || r.id END
FROM dossier_items i LEFT JOIN documents d ON d.id = i.document_id LEFT JOIN rss_items r ON r.id = i.news_item_id
UNION ALL
SELECT 'chat-answer', c.id, c.added_at, c.updated_at, c.added_by, c.question, '', c.answer, c.note, '{}'::text[], c.dossier_slug,
	c.document_id, d.title, NULL, '/dossier/view/' || c.dossier_slug || '#chat-' || c.id, NULL, NULL, NULL
FROM dossier_attachments c LEFT JOIN documents d ON d.id = c.document_id
UNION ALL
SELECT 'manual-sighting', s.id, m.added_at, m.updated_at, m.added_by,
	coalesce(s.date, 'undated') || coalesce(' · ' || s.location, ''), '', s.summary, '', '{}'::text[], m.dossier_slug, s.document_id,
	NULL, NULL, '/atlas?s=' || s.id, NULL, NULL, NULL
FROM manual_sightings m JOIN sightings s ON s.id = m.sighting_id
WHERE NOT EXISTS (SELECT 1 FROM dossier_items i WHERE i.sighting_id = m.sighting_id)
)`

type noteRow struct {
	Kind                           string
	ID                             int64
	At                             time.Time
	Updated                        *time.Time
	By, Title, Quote, Body, Note   string
	Tags                           []string
	Dossier                        *string
	DocumentID                     *int64
	DocTitle, PageLabel, Href, URL *string
	Meta                           map[string]any // dossier_items.meta (audio kept with a note, the news item's title)
	Pic                            *string        // a news item's picture on this server
}

type notesFilter struct {
	kind, tag, dossier, by, q string
	doc                       int64
	limit, offset             int
}

func notesFilterOf(r *http.Request) notesFilter {
	f := notesFilter{kind: pyLastQ(r, "kind", ""), tag: strings.ToLower(strings.TrimLeft(strings.TrimSpace(pyLastQ(r, "tag", "")), "#")),
		dossier: pyLastQ(r, "dossier", ""), by: pyLastQ(r, "by", ""), q: strings.TrimSpace(cutRunes(pyLastQ(r, "q", ""), 200)), limit: 100}
	if n, err := strconv.ParseInt(pyLastQ(r, "doc", ""), 10, 64); err == nil && n > 0 {
		f.doc = n
	}
	if n, err := strconv.Atoi(pyLastQ(r, "n", "")); err == nil && n > 0 {
		f.limit = min(n, 5000)
	}
	return f
}

func (f notesFilter) where() (string, []any) {
	var conds []string
	var args []any
	add := func(c string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(c, "?", "$"+strconv.Itoa(len(args))))
	}
	if f.kind != "" {
		add("kind = ?", f.kind)
	}
	if f.tag != "" {
		add("? = ANY(tags)", f.tag)
	}
	if f.dossier != "" {
		add("dossier = ?", f.dossier)
	}
	if f.doc > 0 {
		add("document_id = ?", f.doc)
	}
	switch f.by {
	case "you":
		conds = append(conds, "by_name IN ('you', 'web', 'web upload')")
	case "agents":
		conds = append(conds, "by_name NOT IN ('you', 'web', 'web upload')")
	}
	if f.q != "" {
		for _, w := range strings.Fields(f.q) {
			add("(coalesce(title, '') || ' ' || quote || ' ' || body || ' ' || note || ' ' || array_to_string(tags, ' ')) ILIKE ?",
				"%"+strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(w)+"%")
		}
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func (s *Server) notesQuery(ctx context.Context, f notesFilter) ([]noteRow, int64, error) {
	where, args := f.where()
	var total int64
	if err := s.Pool.QueryRow(ctx, notesSQL+" SELECT count(*) FROM n"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, f.limit, f.offset)
	rows, err := s.Pool.Query(ctx, notesSQL+` SELECT kind, id, at, updated, by_name, coalesce(title, ''), coalesce(quote, ''),
		coalesce(body, ''), coalesce(note, ''), tags, dossier, document_id, doc_title, page_label, href, url, meta, pic FROM n`+where+
		fmt.Sprintf(" ORDER BY coalesce(updated, at) DESC, at DESC, kind, id DESC LIMIT $%d OFFSET $%d", len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []noteRow
	for rows.Next() {
		var x noteRow
		var doc *int32
		if err := rows.Scan(&x.Kind, &x.ID, &x.At, &x.Updated, &x.By, &x.Title, &x.Quote, &x.Body, &x.Note, &x.Tags, &x.Dossier, &doc,
			&x.DocTitle, &x.PageLabel, &x.Href, &x.URL, &x.Meta, &x.Pic); err != nil {
			return nil, 0, err
		}
		if doc != nil {
			d := int64(*doc)
			x.DocumentID = &d
		}
		out = append(out, x)
	}
	return out, total, rows.Err()
}

// noteToDossier: a reader highlight, or a reader note with a quote, which "Add to dossier" can add as a passage.
func noteToDossier(x noteRow) bool {
	return x.Kind == "highlight" || (x.Kind == "reader-note" && x.Quote != "")
}

func noteByYou(by string) bool { return by == "you" || by == "web" || by == "web upload" || by == "" }

func noteWhere(x noteRow, labels map[string]string) string {
	var bits []string
	if x.Dossier != nil {
		l := labels[*x.Dossier]
		if l == "" {
			l = *x.Dossier
		}
		bits = append(bits, "dossier “"+l+"”")
	}
	if x.DocTitle != nil && *x.DocTitle != "" && *x.DocTitle != x.Title && x.Kind != "saved-note" && x.Kind != "highlight" &&
		x.Kind != "reader-note" && x.Kind != "manual-sighting" {
		bits = append(bits, *x.DocTitle)
	}
	if (x.Kind == "highlight" || x.Kind == "reader-note") && x.DocTitle != nil {
		d := *x.DocTitle
		if x.PageLabel != nil {
			d += ", p. " + *x.PageLabel
		}
		bits = append(bits, d)
	} else if x.PageLabel != nil && *x.PageLabel != "" {
		bits = append(bits, "p. "+*x.PageLabel)
	}
	return strings.Join(bits, " · ")
}

func (s *Server) notesLabels() map[string]string {
	out := map[string]string{}
	for _, d := range dossierchat.ListDossiers(s.Profile.Workspace) {
		out[d.Slug] = d.Label
	}
	return out
}

func notesQS(f notesFilter, t string, extra ...string) string {
	v := url.Values{}
	v.Set("t", t)
	for _, kv := range [][2]string{{"kind", f.kind}, {"tag", f.tag}, {"dossier", f.dossier}, {"by", f.by}, {"q", f.q}} {
		if kv[1] != "" {
			v.Set(kv[0], kv[1])
		}
	}
	if f.doc > 0 {
		v.Set("doc", strconv.FormatInt(f.doc, 10))
	}
	for i := 0; i+1 < len(extra); i += 2 {
		v.Set(extra[i], extra[i+1])
	}
	return v.Encode()
}

func (s *Server) notesPage(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	ctx := r.Context()
	t := pyLastQ(r, "t", "")
	f := notesFilterOf(r)
	list, total, err := s.notesQuery(ctx, f)
	if err != nil {
		anServerErr(w, err)
		return
	}
	labels := s.notesLabels()
	tq := "t=" + url.QueryEscape(t)
	// the reader highlights (and notes with a quote) shown can go to a dossier: which dossiers each is in already
	var hlIDs []int64
	for _, x := range list {
		if noteToDossier(x) {
			hlIDs = append(hlIDs, x.ID)
		}
	}
	inDos, err := s.notesInDossiers(ctx, hlIDs)
	if err != nil {
		anServerErr(w, err)
		return
	}
	// the filters' choices
	var kindCounts = map[string]int64{}
	var tags [][2]string
	var docs [][3]string
	var dossiers []string
	if rows, err := s.Pool.Query(ctx, notesSQL+" SELECT kind, count(*) FROM n GROUP BY 1"); err == nil {
		for rows.Next() {
			var k string
			var n int64
			rows.Scan(&k, &n)
			kindCounts[k] = n
		}
		rows.Close()
	}
	if rows, err := s.Pool.Query(ctx, notesSQL+" SELECT t, count(*) FROM n, unnest(tags) t WHERE t NOT LIKE 'hl-%' GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 60"); err == nil {
		for rows.Next() {
			var k string
			var n int64
			rows.Scan(&k, &n)
			tags = append(tags, [2]string{k, strconv.FormatInt(n, 10)})
		}
		rows.Close()
	}
	if rows, err := s.Pool.Query(ctx, notesSQL+` SELECT document_id, max(doc_title), count(*) FROM n WHERE document_id IS NOT NULL
		AND doc_title IS NOT NULL AND kind <> 'saved-note' GROUP BY 1 ORDER BY 3 DESC, 2 LIMIT 80`); err == nil {
		for rows.Next() {
			var id int64
			var title string
			var n int64
			rows.Scan(&id, &title, &n)
			docs = append(docs, [3]string{strconv.FormatInt(id, 10), title, strconv.FormatInt(n, 10)})
		}
		rows.Close()
	}
	if rows, err := s.Pool.Query(ctx, notesSQL+" SELECT DISTINCT dossier FROM n WHERE dossier IS NOT NULL ORDER BY 1"); err == nil {
		for rows.Next() {
			var d string
			rows.Scan(&d)
			dossiers = append(dossiers, d)
		}
		rows.Close()
	}
	var b strings.Builder
	b.WriteString(`<main class="notes"><div class="phead"><div><h1>Research notes</h1><p>Everything you (and your agents) wrote or ` +
		`added, newest first: reader highlights and notes, notes saved to the library, what was added to dossiers, and sightings ` +
		`entered by hand. Each links to where it lives.</p></div><div class="exp">`)
	b.WriteString(`<button type="button" class="btn" id="nt-new" title="Write a note, optionally into a dossier">New note</button>`)
	fmt.Fprintf(&b, `<a class="btn ghost" href="/notes/export.md?%s" title="Download the notes shown here as one Markdown file">Export Markdown</a><a class="btn ghost" href="/notes/sightings.csv?%s" title="Download every sighting entered by hand as a spreadsheet file">Manual sightings (CSV)</a></div></div>`,
		H(notesQS(f, t)), H(tq))
	// the filter bar
	b.WriteString(`<form class="filters nf" method="get" action="/notes" role="search">`)
	fmt.Fprintf(&b, `<input type="hidden" name="t" value="%s">`, H(t))
	fmt.Fprintf(&b, `<input type="search" name="q" value="%s" placeholder="Search the notes" aria-label="Search the notes" autocomplete="off">`, H(f.q))
	b.WriteString(`<select name="kind" aria-label="Kind" title="Show only one kind of note"><option value="">Every kind</option>`)
	for _, kv := range noteKinds {
		fmt.Fprintf(&b, `<option value="%s"%s>%s (%d)</option>`, kv[0], map[bool]string{true: " selected", false: ""}[f.kind == kv[0]],
			H(kv[1]), kindCounts[kv[0]])
	}
	b.WriteString(`</select><select name="tag" aria-label="Tag" title="Show only notes with this tag"><option value="">Every tag</option>`)
	for _, kv := range tags {
		fmt.Fprintf(&b, `<option value="%s"%s>#%s (%s)</option>`, H(kv[0]), map[bool]string{true: " selected", false: ""}[f.tag == kv[0]], H(kv[0]), kv[1])
	}
	if f.tag != "" && !strings.Contains(b.String(), `value="`+H(f.tag)+`" selected`) {
		fmt.Fprintf(&b, `<option value="%s" selected>#%s</option>`, H(f.tag), H(f.tag))
	}
	b.WriteString(`</select><select name="dossier" aria-label="Dossier" title="Show only what was added to this dossier"><option value="">Every dossier</option>`)
	for _, d := range dossiers {
		l := labels[d]
		if l == "" {
			l = d
		}
		fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, H(d), map[bool]string{true: " selected", false: ""}[f.dossier == d], H(cutRunes(l, 60)))
	}
	b.WriteString(`</select><select name="doc" aria-label="Document" title="Show only notes on this document"><option value="">Every document</option>`)
	for _, d := range docs {
		fmt.Fprintf(&b, `<option value="%s"%s>%s (%s)</option>`, d[0], map[bool]string{true: " selected", false: ""}[strconv.FormatInt(f.doc, 10) == d[0]],
			H(cutRunes(d[1], 60)), d[2])
	}
	b.WriteString(`</select><select name="by" aria-label="Added by" title="Show notes written by you, by agents, or by anyone">`)
	for _, kv := range [][2]string{{"", "Anyone"}, {"you", "You"}, {"agents", "Agents"}} {
		fmt.Fprintf(&b, `<option value="%s"%s>%s</option>`, kv[0], map[bool]string{true: " selected", false: ""}[f.by == kv[0]], kv[1])
	}
	b.WriteString(`</select><button class="btn" type="submit" title="Apply the search and filters">Filter</button>`)
	if f != (notesFilter{limit: f.limit}) {
		fmt.Fprintf(&b, `<a class="btn ghost" href="/notes?%s" title="Remove the search and all filters">Clear</a>`, H(tq))
	}
	b.WriteString(`</form>`)
	fmt.Fprintf(&b, `<p class="k count">%s of %s shown</p>`, N(int64(len(list))), N(total))
	if len(list) == 0 {
		b.WriteString(`<p class="empty card">Nothing here yet. Press “New note”, highlight or note a passage in the reader, add a note or a sighting on a ` +
			`dossier's page (Add), or use “Add to dossier” on a news item, a passage, a sighting or a chat answer.</p>`)
	}
	if len(hlIDs) > 0 {
		b.WriteString(`<div class="nbulk" id="nt-bulk"><label title="Tick or untick every highlight in the list"><input type="checkbox" id="nt-all"> Select all highlights shown</label>` +
			`<span class="k" id="nt-selc" aria-live="polite">None selected</span>` +
			`<button type="button" class="btn sm" id="nt-bulkadd" disabled title="Add the ticked highlights to a dossier">Add selected to dossier</button></div>`)
	}
	b.WriteString(`<ol class="nl">`)
	for _, x := range list {
		editable := x.Kind == "note" || x.Kind == "dossier-note"
		toDos := noteToDossier(x)
		switch {
		case editable:
			fmt.Fprintf(&b, `<li class="card n-%s" id="note-%d" data-id="%d">`, H(x.Kind), x.ID, x.ID)
		case toDos:
			meta := ""
			if x.DocTitle != nil {
				meta = *x.DocTitle
			}
			if x.PageLabel != nil && *x.PageLabel != "" {
				meta += " · p. " + *x.PageLabel
			}
			fmt.Fprintf(&b, `<li class="card n-%s" id="hl-%d" data-ann="%d" data-quote="%s" data-meta="%s">`, H(x.Kind), x.ID, x.ID,
				H(cutRunes(x.Quote, 300)), H(meta))
		default:
			b.WriteString(`<li class="card n-` + H(x.Kind) + `">`)
		}
		b.WriteString(`<div class="nh">`)
		if toDos {
			b.WriteString(`<input type="checkbox" class="npick" aria-label="Select this highlight" title="Select this highlight to add it to a dossier with the others">`)
		}
		fmt.Fprintf(&b, `<span class="pill kind">%s</span>`, H(noteKindLabel(x.Kind)))
		if noteByYou(x.By) {
			b.WriteString(`<span class="pill ok">by you</span>`)
		} else {
			fmt.Fprintf(&b, `<span class="pill info">by %s · agent</span>`, H(x.By))
		}
		if x.Kind == "sighting" {
			b.WriteString(`<span class="pill muted">extracted</span>`)
		}
		fmt.Fprintf(&b, `<time datetime="%s" title="added %s UTC">%s</time>`, x.At.UTC().Format(time.RFC3339), x.At.UTC().Format("2006-01-02 15:04"),
			x.At.UTC().Format("2 Jan 2006"))
		if x.Updated != nil {
			fmt.Fprintf(&b, `<span class="k">edited %s</span>`, x.Updated.UTC().Format("2 Jan 2006"))
		}
		b.WriteString(`</div>`)
		href := ""
		if x.Href != nil {
			href = *x.Href
			if i := strings.Index(href, "#"); i >= 0 {
				sep := "?"
				if strings.Contains(href[:i], "?") {
					sep = "&"
				}
				href = href[:i] + sep + tq + href[i:]
			} else {
				sep := "?"
				if strings.Contains(href, "?") {
					sep = "&"
				}
				href += sep + tq
			}
		}
		title := x.Title
		if x.Kind == "highlight" || x.Kind == "reader-note" {
			title = ""
		}
		if x.Pic != nil {
			fmt.Fprintf(&b, `<img class="npic" src="%s?%s" alt="" loading="lazy" referrerpolicy="no-referrer">`, H(*x.Pic), H(tq))
		}
		if title != "" {
			fmt.Fprintf(&b, `<h3><a href="%s">%s</a></h3>`, H(href), H(cutRunes(title, 200)))
		}
		if x.Quote != "" {
			fmt.Fprintf(&b, `<blockquote>%s</blockquote>`, H(cutRunes(x.Quote, 600)))
		}
		if x.Body != "" && editable { // Markdown, drawn by the editor's script (plain text without it)
			fmt.Fprintf(&b, `<div class="body md raw" data-md>%s</div>`, H(cutRunes(x.Body, 4000)))
		} else if x.Body != "" {
			body := cutRunes(x.Body, 700)
			if len([]rune(x.Body)) > 700 {
				body += "…"
			}
			fmt.Fprintf(&b, `<p class="body">%s</p>`, strings.ReplaceAll(H(body), "\n", "<br>"))
		}
		if x.Note != "" {
			fmt.Fprintf(&b, `<p class="nnote"><b>Note:</b> %s</p>`, H(cutRunes(x.Note, 400)))
		}
		for _, a := range notesAudioOf(x.Meta) {
			fmt.Fprintf(&b, `<audio controls preload="none" src="/notes/audio/%s?%s"></audio>`, H(a), H(tq))
		}
		b.WriteString(`<div class="nf2">`)
		for _, tg := range x.Tags {
			if strings.HasPrefix(tg, "hl-") {
				continue
			}
			fmt.Fprintf(&b, `<a class="tag" href="/notes?%s">#%s</a>`, H(notesQS(notesFilter{tag: tg}, t)), H(tg))
		}
		if w := noteWhere(x, labels); w != "" {
			fmt.Fprintf(&b, `<span class="k where">%s</span>`, H(w))
		}
		if x.URL != nil && dossierchat.ValidURL(*x.URL) && (x.Kind == "news" || x.Kind == "saved-news") {
			fmt.Fprintf(&b, `<a href="%s" rel="noreferrer" target="_blank">Read the article</a>`, H(*x.URL))
		}
		if toDos {
			b.WriteString(ntInHTML(inDos[x.ID], labels, tq))
		}
		if editable {
			b.WriteString(`<button type="button" class="btn ghost sm" data-act="edit" title="Change this note in the editor">Edit</button>`)
		}
		if toDos {
			b.WriteString(`<button type="button" class="btn ghost sm" data-act="dos" title="Add this highlight to a case dossier, with a link back to the page">Add to dossier</button>`)
		}
		if href != "" {
			fmt.Fprintf(&b, `<a class="go" href="%s" title="Go to where this item lives">Open →</a>`, H(href))
		}
		b.WriteString(`</div></li>`)
	}
	b.WriteString(`</ol>`)
	if int64(len(list)) < total {
		fmt.Fprintf(&b, `<p><a class="btn ghost" href="/notes?%s">Show more</a></p>`, H(notesQS(f, t, "n", strconv.Itoa(f.limit+200))))
	}
	b.WriteString(`</main>`)
	b.WriteString(s.noteEditorHTML(t))
	if len(hlIDs) > 0 {
		b.WriteString(webassets.Get("dossierpick.html") + notesDossierJS)
	}
	b.WriteString(`<script>(() => {
  const E = window.noteEditor; if (!E) return;
  document.querySelectorAll("ol.nl [data-md]").forEach(d => { d.innerHTML = E.render(d.textContent); d.classList.remove("raw"); });
  document.getElementById("nt-new").onclick = () => E.open({onSaved: () => location.reload()});
  document.querySelector("ol.nl").addEventListener("click", e => {
    const b = e.target.closest("[data-act=edit]"); if (!b) return;
    E.open({id: +b.closest("li").dataset.id, onSaved: () => location.reload()});
  });
  if (/^#note-\d+$/.test(location.hash)) document.querySelector(location.hash)?.classList.add("hl");
  if (new URLSearchParams(location.search).get("new") === "1") E.open({onSaved: () => location.reload()});
})();</script>`)
	s.Page(w, r, "Research notes", "Notes", "notes", notesCSS, b.String())
}

const notesCSS = `
main.notes { max-width: 1040px; margin: 0 auto; padding: 22px 24px 60px; display: grid; gap: 14px; grid-template-columns: minmax(0, 1fr) }
main.notes > * { min-width: 0 }
.notes .phead { display: flex; flex-wrap: wrap; gap: 10px 20px; align-items: flex-end; justify-content: space-between }
.notes .phead h1 { margin: 0 0 4px } .notes .phead p { margin: 0; max-width: 80ch; color: var(--ink-2) }
.notes .exp { display: flex; gap: 8px; flex-wrap: wrap }
.notes form.nf input[type=search] { flex: 1 1 220px; min-width: 0 } .notes form.nf select { max-width: 100%; flex: 0 1 auto; min-width: 0 }
.notes .count { margin: 0 } .k { font-size: 12px; color: var(--ink-3) }
ol.nl { list-style: none; margin: 0; padding: 0; display: grid; gap: 10px }
ol.nl li.card { padding: 12px 16px; display: grid; gap: 6px; min-width: 0 }
ol.nl .nh { display: flex; flex-wrap: wrap; gap: 6px 8px; align-items: center; font-size: 13px; color: var(--ink-2) }
ol.nl .pill.kind { color: var(--ink); font-weight: 600 }
ol.nl li.n-manual-sighting { border-left: 3px solid var(--accent-2) }
ol.nl h3 { margin: 0; font-size: 15px; line-height: 1.35; overflow-wrap: anywhere } ol.nl h3 a { color: var(--ink); text-decoration: none }
ol.nl h3 a:hover { color: var(--accent); text-decoration: underline }
ol.nl blockquote { margin: 0; padding: 2px 0 2px 12px; border-left: 3px solid var(--mark, #ffe08a); font-style: italic; overflow-wrap: anywhere }
ol.nl .body, ol.nl .nnote { margin: 0; font-size: 14px; overflow-wrap: anywhere }
ol.nl .nf2 { display: flex; flex-wrap: wrap; gap: 4px 10px; align-items: baseline; font-size: 13px }
ol.nl .tag { font-size: 12px; text-decoration: none } ol.nl .where { flex: 1 1 auto; overflow-wrap: anywhere } ol.nl .go { margin-left: auto; font-weight: 600 }
.notes .empty { padding: 16px; margin: 0; color: var(--ink-2) }
ol.nl .md.raw { white-space: pre-wrap } ol.nl li.n-note { border-left: 3px solid var(--accent) } ol.nl li.hl { outline: 2px solid var(--accent) }
ol.nl .md > :first-child { margin-top: 0 } ol.nl .md > :last-child { margin-bottom: 0 } ol.nl .md h2, ol.nl .md h3, ol.nl .md h4 { margin: 8px 0 4px; font-size: 15px }
ol.nl .npic { float: right; width: 112px; height: 72px; object-fit: cover; border-radius: 6px; margin: 0 0 4px 12px }
.notes .nbulk { display: flex; flex-wrap: wrap; gap: 6px 12px; align-items: center; font-size: 13.5px }
.notes .nbulk label { display: inline-flex; gap: 6px; align-items: center; cursor: pointer }
ol.nl .npick { margin: 0; width: 18px; height: 18px; cursor: pointer } ol.nl .indos { overflow-wrap: anywhere }
ol.nl audio { width: 100%; max-width: 420px; height: 32px } ol.nl .btn.sm { padding: 2px 10px; font-size: 12.5px }
@media (max-width: 600px) { main.notes { padding: 14px 16px 40px } ol.nl li.card { padding: 10px 12px }
  .notes form.nf select, .notes form.nf .btn { flex: 1 1 45% } }
`

func (s *Server) notesSub(w http.ResponseWriter, r *http.Request) {
	switch p := strings.TrimPrefix(r.URL.Path, "/notes/"); {
	case p == "export.md" && newsIsGet(r):
		s.notesExport(w, r)
	case p == "sightings.csv" && newsIsGet(r):
		s.notesSightingsCSV(w, r)
	case p == "item" && newsIsGet(r):
		s.notesItemGet(w, r)
	case p == "save" && r.Method == http.MethodPost:
		s.notesSave(w, r)
	case p == "asr" && newsIsGet(r):
		s.notesASRStatus(w, r)
	case p == "transcribe" && r.Method == http.MethodPost:
		s.notesTranscribeStart(w, r)
	case p == "transcribe" && newsIsGet(r):
		s.notesTranscribeState(w, r)
	case strings.HasPrefix(p, "audio/") && newsIsGet(r):
		s.notesAudio(w, r, strings.TrimPrefix(p, "audio/"))
	case p == "export.md" || p == "sightings.csv" || p == "item" || p == "save" || p == "asr" || p == "transcribe":
		stNoMethod(w)
	default:
		stNotFound(w)
	}
}

func notesMdLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func (s *Server) notesExport(w http.ResponseWriter, r *http.Request) {
	f := notesFilterOf(r)
	f.limit = 100000
	list, total, err := s.notesQuery(r.Context(), f)
	if err != nil {
		anServerErr(w, err)
		return
	}
	labels := s.notesLabels()
	var b strings.Builder
	b.WriteString("# Research notes — " + s.Title + "\n\n")
	var filt []string
	for _, kv := range [][2]string{{"kind", f.kind}, {"tag", f.tag}, {"dossier", f.dossier}, {"by", f.by}, {"search", f.q}} {
		if kv[1] != "" {
			filt = append(filt, kv[0]+" "+kv[1])
		}
	}
	if f.doc > 0 {
		filt = append(filt, fmt.Sprintf("document %d", f.doc))
	}
	fmt.Fprintf(&b, "Exported %s UTC · %d item(s)", time.Now().UTC().Format("2006-01-02 15:04"), total)
	if len(filt) > 0 {
		b.WriteString(" · filtered by " + strings.Join(filt, ", "))
	}
	b.WriteString(". Newest first.\n")
	for _, x := range list {
		title := x.Title
		if title == "" || x.Kind == "highlight" || x.Kind == "reader-note" {
			title = noteKindLabel(x.Kind)
			if x.DocTitle != nil {
				title += ": " + *x.DocTitle
			}
		}
		b.WriteString("\n## " + notesMdLine(title) + "\n\n")
		by := "you"
		if !noteByYou(x.By) {
			by = x.By + " (agent)"
		}
		meta := []string{noteKindLabel(x.Kind), x.At.UTC().Format("2006-01-02 15:04"), "by " + by}
		if x.Updated != nil {
			meta = append(meta, "edited "+x.Updated.UTC().Format("2006-01-02 15:04"))
		}
		if wh := noteWhere(x, labels); wh != "" {
			meta = append(meta, wh)
		}
		if x.Href != nil {
			meta = append(meta, "<"+*x.Href+">")
		}
		b.WriteString("_" + strings.Join(meta, " · ") + "_\n")
		if x.URL != nil && *x.URL != "" {
			b.WriteString("\nLink: <" + *x.URL + ">\n")
		}
		if x.Quote != "" {
			b.WriteString("\n> " + strings.ReplaceAll(strings.TrimSpace(x.Quote), "\n", "\n> ") + "\n")
		}
		if x.Body != "" {
			b.WriteString("\n" + strings.TrimSpace(x.Body) + "\n")
		}
		if x.Note != "" {
			b.WriteString("\n**Note:** " + notesMdLine(x.Note) + "\n")
		}
		var tags []string
		for _, t := range x.Tags {
			if !strings.HasPrefix(t, "hl-") {
				tags = append(tags, "#"+t)
			}
		}
		if len(tags) > 0 {
			b.WriteString("\nTags: " + strings.Join(tags, " ") + "\n")
		}
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="research-notes-`+time.Now().UTC().Format("2006-01-02")+`.md"`)
	w.Write([]byte(b.String()))
}

func (s *Server) notesSightingsCSV(w http.ResponseWriter, r *http.Request) {
	all, err := dossierchat.ListManual(r.Context(), s.Pool)
	if err != nil {
		anServerErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="manual-sightings-`+time.Now().UTC().Format("2006-01-02")+`.csv"`)
	cw := csv.NewWriter(w)
	cw.Write([]string{"sighting_id", "origin", "date", "date_precision", "time", "place", "country", "lat", "lon", "geo_precision",
		"description", "witnesses", "shape", "duration", "source", "confidence", "dossier", "added_by", "added_at", "updated_by", "updated_at"})
	f := func(p *float64) string {
		if p == nil {
			return ""
		}
		return strconv.FormatFloat(*p, 'f', 5, 64)
	}
	for _, m := range all {
		upd := ""
		if m.UpdatedAt != nil {
			upd = m.UpdatedAt.UTC().Format(time.RFC3339)
		}
		cw.Write([]string{strconv.FormatInt(m.SightingID, 10), "manual", m.Date, m.DatePrecision, m.Time, m.Place, m.Country, f(m.Lat), f(m.Lon),
			m.GeoPrecision, m.Description, m.Witnesses, m.Shape, m.Duration, m.Citation, m.Confidence, m.Dossier, m.AddedBy,
			m.AddedAt.UTC().Format(time.RFC3339), m.UpdatedBy, upd})
	}
	cw.Flush()
}
