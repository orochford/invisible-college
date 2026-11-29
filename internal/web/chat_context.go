package web

// What the chat tells the model besides the conversation (dixie/web_chat.py): @-mentions spelled out
// (expand_mentions, with graph.format_entity_card), the reader's Ask-panel document note (doc_context, doc_note),
// the /model command, and the small text helpers the chat's JSON needs (Python's strip, str() and json.dumps
// with indent=1).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"dixie/internal/agent"
	"dixie/internal/llm"
)

// ---- Python string helpers

func chIsSpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// chStrip is str.strip().
func chStrip(s string) string { return strings.TrimFunc(s, chIsSpace) }

// chRstrip is str.rstrip().
func chRstrip(s string) string { return strings.TrimRightFunc(s, chIsSpace) }

// chFlat is " ".join(s.split()).
func chFlat(s string) string { return strings.Join(pyFields(s), " ") }

func chLen(s string) int { return utf8.RuneCountInString(s) }

// chSlice is s[a:b] on code points (b < 0 = to the end).
func chSlice(s string, a, b int) string {
	r := []rune(s)
	if b < 0 || b > len(r) {
		b = len(r)
	}
	if a > b {
		return ""
	}
	return string(r[a:b])
}

// chFind is s.lower().find(sub.lower()) in code points.
func chFind(s, sub string) int {
	ls, lq := []rune(strings.ToLower(s)), []rune(strings.ToLower(sub))
	if len(lq) == 0 {
		return 0
	}
	for i := 0; i+len(lq) <= len(ls); i++ {
		if string(ls[i:i+len(lq)]) == string(lq) {
			return i
		}
	}
	return -1
}

// chASCII turns grDumps output into json.dumps' default ensure_ascii=True form: every character outside
// ' '..'~' as \uXXXX (structural characters are ASCII, so only string contents change).
func chASCII(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 0x20 && r <= 0x7e:
			b.WriteRune(r)
		case r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}

// chDumps is json.dumps(v, default=str): default separators, ensure_ascii.
func chDumps(v any) string { return chASCII(grDumps(v)) }

// chIndent1 is json.dumps(v, ensure_ascii=False, indent=1) for decoded JSON values (agent.OrderedArgs keep their
// key order).
func chIndent1(v any) string {
	var b strings.Builder
	chIndent(&b, v, 0)
	return b.String()
}

func chIndent(b *strings.Builder, v any, depth int) {
	nl := func(d int) { b.WriteString("\n" + strings.Repeat(" ", d)) }
	switch x := v.(type) {
	case agent.OrderedArgs:
		if len(x) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteByte('{')
		seen := map[string]bool{}
		first := true
		for _, p := range x {
			if seen[p.Key] {
				continue
			}
			seen[p.Key] = true
			if !first {
				b.WriteByte(',')
			}
			first = false
			nl(depth + 1)
			grQuote(b, p.Key)
			b.WriteString(": ")
			val, _ := x.Get(p.Key)
			chIndent(b, val, depth+1)
		}
		nl(depth)
		b.WriteByte('}')
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			nl(depth + 1)
			chIndent(b, e, depth+1)
		}
		nl(depth)
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			nl(depth + 1)
			grQuote(b, k)
			b.WriteString(": ")
			chIndent(b, x[k], depth+1)
		}
		nl(depth)
		b.WriteByte('}')
	default:
		b.WriteString(grDumps(x))
	}
}

// chCompact is json.dumps of decoded JSON values, compact, keeping OrderedArgs' key order (for re-parsing).
func chCompact(v any) string {
	switch x := v.(type) {
	case agent.OrderedArgs:
		var parts []string
		seen := map[string]bool{}
		for _, p := range x {
			if seen[p.Key] {
				continue
			}
			seen[p.Key] = true
			val, _ := x.Get(p.Key)
			parts = append(parts, grDumps(p.Key)+":"+chCompact(val))
		}
		return "{" + strings.Join(parts, ",") + "}"
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = chCompact(e)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case map[string]any:
		b, _ := json.Marshal(x)
		return string(b)
	}
	return grDumps(v)
}

// chPyStr is str(v) of a JSON value from a request body (decoded with UseNumber).
func chPyStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return "None"
	case bool, json.Number:
		return grStr(x)
	}
	return agent.PyStr(v)
}

// chTruthy is Python's truth value of a decoded JSON value.
func chTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// chPyInt is int(v) for a JSON value: ints, floats (truncated), bools, and strings of an integer.
func chPyInt(v any) (int64, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if strings.ContainsAny(string(x), ".eE") {
			f, err := x.Float64()
			if err != nil || f != f || f > 9e18 || f < -9e18 {
				return 0, false
			}
			return int64(f), true
		}
		return 0, false
	case string:
		s := strings.ReplaceAll(chStrip(x), "_", "")
		n, err := strconv.ParseInt(s, 10, 64)
		return n, err == nil
	}
	return 0, false
}

// chErrName is a Python-ish type(exc).__name__ for an error.
func chErrName(err error) string {
	var api *llm.APIError
	var conn *llm.ConnError
	switch {
	case errors.As(err, &api):
		return "APIError"
	case errors.As(err, &conn):
		return "APIConnectionError"
	}
	t := reflect.TypeOf(err)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Name() == "" || t.Name() == "errorString" || t.Name() == "wrapError" {
		return "Error"
	}
	return t.Name()
}

// ---- the agents' one-line descriptions and conversation snippets

var chSentence = regexp.MustCompile(`^(.+?[.!?])(\s|$)`)

// chAgentBlurb is web_chat.agent_blurb: the first sentence of a system prompt, cut to n characters at a word.
func chAgentBlurb(prompt string, n int) string {
	flat := chFlat(prompt)
	line := flat
	if m := chSentence.FindStringSubmatch(flat); m != nil {
		line = m[1]
	}
	if chLen(line) <= n {
		return line
	}
	cut := chSlice(line, 0, n)
	if i := strings.LastIndex(cut, " "); i >= 0 {
		cut = cut[:i]
	}
	return cut + "…"
}

// chSnippet is web_chat.snippet: width characters around the first match of q.
func chSnippet(text, q string, width int) string {
	flat := chFlat(text)
	i := chFind(flat, q)
	if i < 0 {
		return chSlice(flat, 0, width)
	}
	a := max(0, i-width/2)
	out := chSlice(flat, a, a+width)
	if a > 0 {
		out = "…" + out
	}
	if a+width < chLen(flat) {
		out += "…"
	}
	return out
}

// ---- the reader's Ask panel

const chDocPageChars = 6000

type chDocCtx struct {
	ID           int64
	Title        string
	Author       *string
	Published    *string
	Collection   *string
	CollectionID *int64
	CollDocs     int64
	Pages        int64
	Page         *struct {
		Idx   int64
		Label string
		Text  string
	}
}

// chDocContext is web_chat.doc_context: the open document and the page on screen (nil when no such document).
func chDocContext(ctx context.Context, q agent.Querier, docID int64, pageIdx *int64) (*chDocCtx, error) {
	d := &chDocCtx{}
	err := q.QueryRow(ctx, `SELECT d.id, d.title, d.author, d.published, c.name AS collection,
		d.collection_id, (SELECT count(*) FROM documents x WHERE x.collection_id=d.collection_id) AS coll_docs,
		(SELECT count(*) FROM doc_pages p WHERE p.document_id=d.id) AS pages
		FROM documents d LEFT JOIN collections c ON c.id=d.collection_id WHERE d.id=$1`, docID).
		Scan(&d.ID, &d.Title, &d.Author, &d.Published, &d.Collection, &d.CollectionID, &d.CollDocs, &d.Pages)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if pageIdx != nil {
		p := &struct {
			Idx   int64
			Label string
			Text  string
		}{}
		err := q.QueryRow(ctx, "SELECT idx, label, text FROM doc_pages WHERE document_id=$1 AND idx=$2", docID, *pageIdx).
			Scan(&p.Idx, &p.Label, &p.Text)
		if err == nil {
			d.Page = p
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	return d, nil
}

func chWho(author, published *string) string {
	var parts []string
	for _, x := range []*string{author, published} {
		if x != nil && *x != "" {
			parts = append(parts, *x)
		}
	}
	return strings.Join(parts, ", ")
}

// chDocNote is web_chat.doc_note: what the Ask panel adds to the system prompt for scope doc|collection|library.
func chDocNote(d *chDocCtx, scope string) string {
	head := fmt.Sprintf(`The user is reading document %d: "%s"`, d.ID, d.Title)
	if who := chWho(d.Author, d.Published); who != "" {
		head += " (" + who + ")"
	}
	coll := "no collection"
	if d.Collection != nil && *d.Collection != "" {
		coll = *d.Collection
	}
	head += fmt.Sprintf(", %d page(s), in %s.", d.Pages, coll)
	page := ""
	if d.Page != nil {
		text := chStrip(d.Page.Text)
		if chLen(text) > chDocPageChars {
			text = chSlice(text, 0, chDocPageChars) + "\n[… page continues]"
		}
		page = fmt.Sprintf("\n\nThe page on screen is p. %s (page index %d):\n<page>\n%s\n</page>", d.Page.Label, d.Page.Idx, text)
	}
	cite := "Cite pages of this document as [p. LABEL] with the page label exactly as shown, e.g. [p. 12], and " +
		"pages of other documents as [doc ID p. LABEL], e.g. [doc 451 p. 426]."
	switch scope {
	case "collection":
		cname := "None"
		if d.Collection != nil {
			cname = *d.Collection
		}
		return fmt.Sprintf("%s%s\n\nThe user is asking about the whole collection \"%s\" "+
			"(%d documents), not just this document. search_knowledge searches that "+
			"collection by default; list_documents(collection=...) and read_pages(document_id=..., start=...) "+
			"read its documents. Answer across the collection and say which documents each point comes from. "+
			"%s Search everything with search_knowledge(collections=['*']) only when asked, and say so. "+
			"If the collection doesn't answer it, say so.", head, page, cname, d.CollDocs, cite)
	case "library":
		return fmt.Sprintf("%s%s\n\nThe user is asking about the whole library, starting from this document. "+
			"search_knowledge searches everything. Say which documents each point comes from. "+
			"%s If the library doesn't answer it, say so.", head, page, cite)
	}
	return fmt.Sprintf("%s%s\n\nAnswer from this document first. search_knowledge searches this document by "+
		"default; read_pages(document_id=%d, start=<page number>) reads other parts of it. %s When "+
		"the document doesn't answer, or the user asks about the wider library, search everything with "+
		"search_knowledge(collections=['*']) and say plainly that the answer comes from other documents. "+
		"If neither has it, say so.", head, page, d.ID, cite)
}

// ---- @-mentions

var chMention = regexp.MustCompile(`@\[(doc|entity|incident) ([0-9]{1,9})(?::[^\]\n]*)?\]`)

const (
	chMentionMax     = 8
	chEntityCardMax  = 3000
	chSideContext    = 12
	chSideNote       = "This is a side question asked next to the conversation above. Answer it briefly and directly; it is kept apart and is not added to that conversation. Use the conversation as context."
	chMentionPreface = "The user's message refers to these records with @[...] tokens; this is exactly what they mean:\n"
)

// chExpandMentions is web_chat.expand_mentions: what the records a message references with @[doc 12: Title],
// @[entity 5: Name] or @[incident 9: Place] are, for the system prompt ("" when it has none).
func chExpandMentions(ctx context.Context, q agent.Querier, text string) (string, error) {
	seen := map[string]bool{}
	var out []string
	for _, m := range chMention.FindAllStringSubmatch(text, -1) {
		kind, ridS := m[1], m[2]
		key := kind + " " + ridS
		if seen[key] || len(seen) >= chMentionMax {
			continue
		}
		seen[key] = true
		rid, _ := strconv.ParseInt(ridS, 10, 64)
		switch kind {
		case "doc":
			var title, coll string
			var author, published *string
			var pages int64
			err := q.QueryRow(ctx, `SELECT d.title, d.author, d.published, coalesce(c.name, '') AS coll,
				(SELECT count(*) FROM doc_pages p WHERE p.document_id=d.id) AS pages
				FROM documents d LEFT JOIN collections c ON c.id=d.collection_id WHERE d.id=$1`, rid).
				Scan(&title, &author, &published, &coll, &pages)
			if errors.Is(err, pgx.ErrNoRows) {
				out = append(out, fmt.Sprintf("- @[doc %d]: no such document.", rid))
				continue
			}
			if err != nil {
				return "", err
			}
			line := fmt.Sprintf(`- @[doc %d] is document %d: "%s"`, rid, rid, title)
			if who := chWho(author, published); who != "" {
				line += " (" + who + ")"
			}
			if coll == "" {
				coll = "no collection"
			}
			line += fmt.Sprintf(", %d page(s), in %s. Read it with read_pages(document_id=%d, start=1) or "+
				"read_document(document_id=%d); cite its pages as [doc %d p. LABEL].", pages, coll, rid, rid, rid)
			out = append(out, line)
		case "entity":
			card, ok, err := chEntityCard(ctx, q, rid)
			if err != nil {
				return "", err
			}
			if !ok {
				out = append(out, fmt.Sprintf("- @[entity %d]: no such graph entity.", rid))
				continue
			}
			if chLen(card) > chEntityCardMax {
				card = chSlice(card, 0, chEntityCardMax) + fmt.Sprintf("\n[… more: graph_entity(entity=\"%d\")]", rid)
			}
			out = append(out, fmt.Sprintf("- @[entity %d] is graph entity %d:\n<entity>\n%s\n</entity>", rid, rid, card))
		default:
			var has bool
			if err := q.QueryRow(ctx, "SELECT to_regclass('events') IS NOT NULL").Scan(&has); err != nil {
				return "", err
			}
			if !has {
				continue
			}
			var date, place, country, summary *string
			var nRep, nDoc int64
			var docs []*int64
			err := q.QueryRow(ctx, `SELECT date, place, country, n_reports, n_documents, summary,
				(SELECT array_agg(DISTINCT s.document_id) FROM event_sightings es JOIN sightings s
				 ON s.id=es.sighting_id WHERE es.event_id=events.id) AS docs FROM events WHERE id=$1`, rid).
				Scan(&date, &place, &country, &nRep, &nDoc, &summary, &docs)
			if errors.Is(err, pgx.ErrNoRows) {
				out = append(out, fmt.Sprintf("- @[incident %d]: no such incident.", rid))
				continue
			}
			if err != nil {
				return "", err
			}
			var ids []int64
			for _, d := range docs {
				if d != nil {
					ids = append(ids, *d)
				}
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			if len(ids) > 20 {
				ids = ids[:20]
			}
			var wp []string
			for _, x := range []*string{place, country} {
				if x != nil && *x != "" {
					wp = append(wp, *x)
				}
			}
			where := strings.Join(wp, ", ")
			if where == "" {
				where = "(no place)"
			}
			ds := "undated"
			if date != nil && *date != "" {
				ds = *date
			}
			line := fmt.Sprintf("- @[incident %d] is incident %d: %s, %s; %d report(s) in %d document(s)", rid, rid, where, ds, nRep, nDoc)
			if len(ids) > 0 {
				ss := make([]string, len(ids))
				for i, x := range ids {
					ss[i] = strconv.FormatInt(x, 10)
				}
				line += " (documents " + strings.Join(ss, ", ") + ")"
			}
			line += "."
			if summary != nil && *summary != "" {
				line += "\n  Summary: " + *summary
			}
			out = append(out, line)
		}
	}
	if len(out) == 0 {
		return "", nil
	}
	return chMentionPreface + strings.Join(out, "\n"), nil
}

// chEntityCard is graph.format_entity_card(e, edges, evidence_around) (plain text).
func chEntityCard(ctx context.Context, q agent.Querier, id int64) (string, bool, error) {
	var name, typ, desc, attrs string
	var aliases []string
	var wikidata *string
	err := q.QueryRow(ctx, "SELECT name, type, coalesce(aliases, '{}'), description, attrs::text, wikidata_id FROM entities WHERE id=$1", id).
		Scan(&name, &typ, &aliases, &desc, &attrs, &wikidata)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	head := fmt.Sprintf("%s [%s] (entity %d)", name, typ, id)
	if wikidata != nil && *wikidata != "" {
		head += " · wikidata " + *wikidata
	}
	lines := []string{head}
	if len(aliases) > 0 {
		lines = append(lines, "aka "+strings.Join(aliases, ", "))
	}
	if desc != "" {
		lines = append(lines, desc)
	}
	if o, ok := grDecode([]byte(attrs)).(grObj); ok && len(o) > 0 {
		var parts []string
		for _, kv := range o {
			switch kv.V.(type) {
			case grObj, []any:
				continue
			}
			parts = append(parts, kv.K+": "+grStr(kv.V))
		}
		lines = append(lines, chSlice(strings.Join(parts, " · "), 0, 400))
	}
	rows, err := q.Query(ctx, `SELECT r.id, r.rel, CASE WHEN r.src_id=$1 THEN 'out' ELSE 'in' END AS direction, o.id AS other_id,
		o.name AS other_name, o.type AS other_type, r.note, r.confidence, r.date_from, r.date_to,
		(SELECT count(*) FROM evidence ev WHERE ev.relation_id=r.id) AS sources
		FROM relations r JOIN entities o ON o.id = CASE WHEN r.src_id=$1 THEN r.dst_id ELSE r.src_id END
		WHERE (r.src_id=$1 OR r.dst_id=$1) ORDER BY r.rel, direction, o.name`, id)
	if err != nil {
		return "", false, err
	}
	var edges []string
	for rows.Next() {
		var rid, oid, sources int64
		var rel, dir, oname, otype, note string
		var conf *float32
		var from, to *string
		if err := rows.Scan(&rid, &rel, &dir, &oid, &oname, &otype, &note, &conf, &from, &to, &sources); err != nil {
			rows.Close()
			return "", false, err
		}
		arrow := "←" + rel + "— " + oname
		if dir == "out" {
			arrow = "—" + rel + "→ " + oname
		}
		var extra []string
		if from != nil || to != nil {
			f := "None"
			if from != nil {
				f = *from
			}
			rng := "[" + f
			if to != nil && *to != "" {
				rng += "–" + *to
			}
			rng += "]"
			if (from != nil && *from != "") || (to != nil && *to != "") {
				extra = append(extra, rng)
			}
		}
		if conf != nil {
			extra = append(extra, fmt.Sprintf("(p=%.2f)", float64(*conf)))
		}
		if sources != 0 {
			extra = append(extra, fmt.Sprintf("%d src", sources))
		}
		if n := chSlice(note, 0, 100); n != "" {
			extra = append(extra, n)
		}
		edges = append(edges, chRstrip(fmt.Sprintf("  %s (%s, entity %d, rel %d) %s", arrow, otype, oid, rid, strings.Join(extra, " "))))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	if len(edges) > 0 {
		lines = append(lines, "", fmt.Sprintf("%d links", len(edges)))
		lines = append(lines, edges...)
	}
	rows, err = q.Query(ctx, `SELECT ev.document_id, ev.quote, ev.url, d.title AS document_title, pg.label AS page_label,
		CASE WHEN ev.relation_id IS NULL THEN NULL ELSE s.name || ' ' || r.rel || ' ' || t.name END AS about
		FROM evidence ev LEFT JOIN relations r ON r.id=ev.relation_id
		LEFT JOIN entities s ON s.id=r.src_id LEFT JOIN entities t ON t.id=r.dst_id
		LEFT JOIN documents d ON d.id=ev.document_id
		LEFT JOIN doc_pages pg ON pg.document_id=ev.document_id AND pg.idx=ev.page_idx
		WHERE ev.entity_id=$1 OR r.src_id=$1 OR r.dst_id=$1
		ORDER BY (ev.quote <> '') DESC, ev.document_id NULLS LAST, ev.page_idx`, id)
	if err != nil {
		return "", false, err
	}
	var evid []string
	for rows.Next() {
		var docID *int64
		var quote string
		var u, dtitle, label, about *string
		if err := rows.Scan(&docID, &quote, &u, &dtitle, &label, &about); err != nil {
			rows.Close()
			return "", false, err
		}
		if len(evid) >= 20 {
			continue
		}
		where := ""
		if label != nil {
			if chIsDigits(*label) {
				where = "p. " + *label
			} else {
				where = *label
			}
		}
		src := ""
		if docID != nil && *docID != 0 {
			t := ""
			if dtitle != nil {
				t = *dtitle
			}
			src = chStrip(fmt.Sprintf("doc %d %s %s", *docID, t, where))
		} else if u != nil {
			src = *u
		}
		q := ""
		if quote != "" {
			q = ` "` + chSlice(quote, 0, 200) + `"`
		}
		a := ""
		if about != nil && *about != "" {
			a = " [" + *about + "]"
		}
		evid = append(evid, "  "+src+q+a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	if len(evid) > 0 {
		lines = append(lines, "", "evidence")
		lines = append(lines, evid...)
	}
	return strings.Join(lines, "\n"), true, nil
}

// chIsDigits is str.isdigit().
func chIsDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// ---- /model

// chModelCommand is web_chat.model_command: `/model` lists the aliases, `/model <alias>` sets the default model.
func (s *Server) chModelCommand(ctx context.Context, cfg *chatCfg, arg string) (string, error) {
	if arg != "" {
		ref, err := llm.Resolve(ctx, s.Pool, arg, agent.DefaultModel())
		if err != nil {
			var mu *llm.ModelUnavailableError
			if errors.As(err, &mu) {
				return fmt.Sprintf("Can't use `%s`: %s", arg, err.Error()), nil
			}
			return "", err
		}
		if _, err := s.Pool.Exec(ctx, "INSERT INTO settings(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value",
			"default_model", arg); err != nil {
			return "", err
		}
		return fmt.Sprintf("Default model set to **%s** (`%s`). The terminal picks this up when it next starts "+
			"(or use `/model` there).", arg, ref.Model), nil
	}
	lines := []string{"Current default model: **" + cfg.defaultModel + "**", "", "Choose with `/model <name>`:"}
	als, err := chAliases(ctx, s.Pool)
	if err != nil {
		return "", err
	}
	for _, a := range als {
		where, extra := "hosted", ""
		if a.APIBase != "" || llm.IsLocalModel(a.Model) {
			where = "local"
		}
		if !a.OK {
			extra = ", not set up"
		}
		lines = append(lines, fmt.Sprintf("- **%s** (%s%s): %s", a.Alias, where, extra, a.Desc))
	}
	return strings.Join(lines, "\n"), nil
}

type chAlias struct {
	Alias, Model, APIBase, Desc string
	OK                          bool
}

// chAliases is repo.list_aliases (ORDER BY alias) with whether each one's endpoint is set up.
func chAliases(ctx context.Context, q agent.Querier) ([]chAlias, error) {
	rows, err := q.Query(ctx, "SELECT alias, model, coalesce(api_base, ''), coalesce(description, '') FROM model_aliases ORDER BY alias")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []chAlias
	for rows.Next() {
		var a chAlias
		if err := rows.Scan(&a.Alias, &a.Model, &a.APIBase, &a.Desc); err != nil {
			return nil, err
		}
		a.OK = a.APIBase == "" || llm.ExpandAPIBase(a.APIBase) != ""
		out = append(out, a)
	}
	return out, rows.Err()
}
