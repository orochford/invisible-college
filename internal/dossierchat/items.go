package dossierchat

// Dossier items (table dossier_items, migration 0017): what a researcher or an agent adds to a dossier other than a
// chat answer: a note, a news item, a reader passage or highlight, a sighting, a link or a file. Each is a frozen
// copy made when it was added, with references back to where it came from, who added it ('you' or the agent's
// name) and when. Every change is written to manual_edits (the item's history). The dossier's files carry them
// in a "Notes and additions" section (ItemsSection), before the chat answers.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Kinds of dossier items, in the order the Add menus show them.
var Kinds = []string{"note", "news", "passage", "sighting", "link", "file"}

// KindLabel is a kind's name in the pages.
var KindLabel = map[string]string{"note": "Note", "news": "News item", "passage": "Passage", "sighting": "Sighting",
	"link": "Link", "file": "File"}

// Item is one thing added to a dossier.
type Item struct {
	ID                  int64
	Slug                string
	Kind                string
	Title, Body         string
	URL, Source, Date   string
	DocumentID, PageIdx *int64
	PageLabel           string
	AnnotationID        *int64
	NewsItemID          *int64
	SightingID          *int64
	Tags                []string
	Note                string
	Meta                map[string]any
	AddedBy             string
	AddedAt             time.Time
	UpdatedBy           string
	UpdatedAt           *time.Time
	Manual              *Manual // the sighting entered by hand this item stands for (nil otherwise)
	DocTitle            string  // the document's title now (passages, files)
}

// IsManual: the item is a sighting entered by hand.
func (it *Item) IsManual() bool { return it.Kind == "sighting" && it.Meta["manual"] == true }

// ByYou: added on the web pages (not by an agent).
func ByYou(by string) bool { return by == "" || by == "you" }

const itemCols = `i.id, coalesce(i.dossier_slug, ''), i.kind, i.title, i.body, coalesce(i.url, ''), coalesce(i.source, ''), coalesce(i.item_date, ''),
	i.document_id, i.page_idx, coalesce(i.page_label, ''), i.annotation_id, i.news_item_id, i.sighting_id, i.tags, i.note, i.meta,
	i.added_by, i.added_at, coalesce(i.updated_by, ''), i.updated_at, coalesce(d.title, '')`

const itemFrom = ` FROM dossier_items i LEFT JOIN documents d ON d.id = i.document_id `

func scanItem(row pgx.Row) (*Item, error) {
	it := &Item{}
	var meta []byte
	var doc, page, ann, news, sid *int32
	if err := row.Scan(&it.ID, &it.Slug, &it.Kind, &it.Title, &it.Body, &it.URL, &it.Source, &it.Date, &doc, &page, &it.PageLabel,
		&ann, &news, &sid, &it.Tags, &it.Note, &meta, &it.AddedBy, &it.AddedAt, &it.UpdatedBy, &it.UpdatedAt, &it.DocTitle); err != nil {
		return nil, err
	}
	conv := func(p *int32) *int64 {
		if p == nil {
			return nil
		}
		v := int64(*p)
		return &v
	}
	it.DocumentID, it.PageIdx, it.AnnotationID, it.NewsItemID, it.SightingID = conv(doc), conv(page), conv(ann), conv(news), conv(sid)
	it.Meta = map[string]any{}
	json.Unmarshal(meta, &it.Meta)
	if it.Tags == nil {
		it.Tags = []string{}
	}
	return it, nil
}

// Items is a dossier's items, oldest first, with the manual sightings they stand for.
func Items(ctx context.Context, q Querier, slug string) ([]*Item, error) {
	rows, err := q.Query(ctx, "SELECT "+itemCols+itemFrom+"WHERE i.dossier_slug=$1 ORDER BY i.added_at, i.id", slug)
	if missingTable(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Item, error) { return scanItem(r) })
	if err != nil {
		return nil, err
	}
	return out, fillManual(ctx, q, out)
}

// GetItem is one item (nil when there is none).
func GetItem(ctx context.Context, q Querier, id int64) (*Item, error) {
	it, err := scanItem(q.QueryRow(ctx, "SELECT "+itemCols+itemFrom+"WHERE i.id=$1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return it, fillManual(ctx, q, []*Item{it})
}

func fillManual(ctx context.Context, q Querier, items []*Item) error {
	for _, it := range items {
		if it.Kind == "sighting" && it.SightingID != nil {
			m, err := GetManual(ctx, q, *it.SightingID)
			if err != nil {
				return err
			}
			it.Manual = m
		}
	}
	return nil
}

// ItemCounts is the number of items of every dossier that has any.
func ItemCounts(ctx context.Context, q Querier) (map[string]int, error) {
	out := map[string]int{}
	rows, err := q.Query(ctx, "SELECT dossier_slug, count(*) FROM dossier_items WHERE dossier_slug IS NOT NULL GROUP BY 1")
	if missingTable(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			return nil, err
		}
		out[s] = n
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- tags and text

var reTag = regexp.MustCompile(`(?:^|[\s(])#([\p{L}\p{N}_-]+)`)

// TagsOf is the #tags written in a text, lower case, in order, once each.
func TagsOf(texts ...string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, t := range texts {
		for _, m := range reTag.FindAllStringSubmatch(t, -1) {
			tag := strings.ToLower(m[1])
			if !seen[tag] {
				seen[tag] = true
				out = append(out, tag)
			}
		}
	}
	return out
}

// NormTags lower-cases, trims '#' and spaces, drops duplicates and empties (at most 30).
func NormTags(tags []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, t := range tags {
		t = strings.ReplaceAll(strings.ToLower(strings.TrimLeft(strings.TrimSpace(t), "#")), " ", "-")
		if t != "" && !seen[t] && len(out) < 30 {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func cutRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

var (
	reHTMLTag   = regexp.MustCompile(`(?s)<[^>]*>`)
	reBlankRuns = regexp.MustCompile(`\n{3,}`)
)

// PlainText is HTML (a feed's summary) as plain text.
func PlainText(s string) string {
	s = regexp.MustCompile(`(?i)<br\s*/?>|</p>`).ReplaceAllString(s, "\n")
	s = html.UnescapeString(reHTMLTag.ReplaceAllString(s, ""))
	lines := strings.Split(strings.ReplaceAll(s, "\r", ""), "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(l), " ")
	}
	return strings.TrimSpace(reBlankRuns.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

// ValidURL is an http(s) address.
func ValidURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// ---------------------------------------------------------------- what is added

// ItemInput is what a page or an agent asks to add: the kind and the fields that kind uses. References (a news
// item, an annotation, a document page, a sighting) are looked up and copied by Prepare.
type ItemInput struct {
	Kind         string
	Title, Text  string // the note's text; a link's title; a passage's quote
	URL          string
	NewsItemID   int64
	AnnotationID int64
	DocumentID   int64
	Page         *int64 // the page index (0-based) of a passage
	SightingID   int64
	JobID        int64 // an import job (a link imported, a file uploaded) whose document is attached when it is done
	Tags         []string
	Note         string
}

// ErrInput is a mistake in what was asked (the pages answer 400, agents see the message).
type ErrInput struct{ Msg string }

func (e *ErrInput) Error() string { return e.Msg }

func bad(f string, a ...any) error { return &ErrInput{fmt.Sprintf(f, a...)} }

// Prepare turns an input into an item: the copy of what it refers to, its title and its tags.
func Prepare(ctx context.Context, q Querier, in ItemInput) (*Item, error) {
	it := &Item{Kind: in.Kind, Meta: map[string]any{}, Note: cutRunes(strings.TrimSpace(in.Note), 4000)}
	text := strings.TrimSpace(in.Text)
	title := cutRunes(strings.Join(strings.Fields(in.Title), " "), 300)
	switch in.Kind {
	case "note":
		if text == "" {
			return nil, bad("write the note")
		}
		it.Body, it.Title = cutRunes(text, 20000), title
		if in.NewsItemID > 0 { // a note about a news item (News: "Add note"), shown on the item
			var nt string
			err := q.QueryRow(ctx, "SELECT title FROM rss_items WHERE id=$1", in.NewsItemID).Scan(&nt)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, bad("no news item %d", in.NewsItemID)
			}
			if err != nil {
				return nil, err
			}
			id := in.NewsItemID
			it.NewsItemID = &id
			it.Meta["news_title"] = cutRunes(strings.TrimSpace(nt), 300)
			if it.Title == "" {
				it.Title = cutRunes("About: "+strings.Join(strings.Fields(nt), " "), 300)
			}
		}
	case "news":
		if in.NewsItemID <= 0 {
			return nil, bad("say which news item (news_item_id)")
		}
		var t, link, feed, summary, image string
		var resolved, author *string
		var pub *time.Time
		err := q.QueryRow(ctx, `SELECT i.title, coalesce(i.link, ''), i.resolved_link, i.author, i.published, i.summary,
			coalesce(nullif(f.title, ''), f.site, ''), coalesce(i.image, '') FROM rss_items i JOIN rss_feeds f ON f.id = i.feed_id WHERE i.id=$1`,
			in.NewsItemID).Scan(&t, &link, &resolved, &author, &pub, &summary, &feed, &image)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, bad("no news item %d", in.NewsItemID)
		}
		if err != nil {
			return nil, err
		}
		if resolved != nil && *resolved != "" {
			link = *resolved
		}
		id := in.NewsItemID
		it.NewsItemID, it.Title, it.URL, it.Source = &id, cutRunes(strings.TrimSpace(t), 300), link, feed
		if it.Title == "" {
			it.Title = "Untitled news item"
		}
		if pub != nil {
			it.Date = pub.UTC().Format("2006-01-02")
		}
		it.Body = cutRunes(PlainText(summary), 4000)
		if author != nil && *author != "" {
			it.Meta["author"] = *author
		}
		if ValidURL(image) {
			it.Meta["image"] = image // the item's picture (shown from this server's cache: /news/img/<id>)
		}
	case "passage":
		if in.AnnotationID > 0 {
			var doc, page int32
			var quote, note string
			err := q.QueryRow(ctx, "SELECT document_id, page_idx, quote, note FROM annotations WHERE id=$1", in.AnnotationID).
				Scan(&doc, &page, &quote, &note)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, bad("no highlight or note %d", in.AnnotationID)
			}
			if err != nil {
				return nil, err
			}
			aid, d, p := in.AnnotationID, int64(doc), int64(page)
			it.AnnotationID, it.DocumentID, it.PageIdx = &aid, &d, &p
			if text == "" {
				text = quote
			}
			if text == "" {
				text = note
			}
			if note != "" && note != text {
				it.Meta["highlight_note"] = note
			}
		} else {
			if in.DocumentID <= 0 {
				return nil, bad("say which document (document_id) and page, or which highlight (annotation_id)")
			}
			d := in.DocumentID
			it.DocumentID = &d
			if in.Page != nil {
				p := *in.Page
				it.PageIdx = &p
			}
		}
		if text == "" {
			return nil, bad("give the passage's text (quote)")
		}
		it.Body = cutRunes(text, 8000)
		var dt string
		if err := q.QueryRow(ctx, "SELECT title FROM documents WHERE id=$1", *it.DocumentID).Scan(&dt); errors.Is(err, pgx.ErrNoRows) {
			return nil, bad("no document %d", *it.DocumentID)
		} else if err != nil {
			return nil, err
		}
		it.Title = title
		if it.Title == "" {
			it.Title = dt
		}
		if it.PageIdx == nil { // find the page: the first that has the quote
			var idx int32
			if err := q.QueryRow(ctx, "SELECT idx FROM doc_pages WHERE document_id=$1 AND strpos(text, $2) > 0 ORDER BY idx LIMIT 1",
				*it.DocumentID, text).Scan(&idx); err == nil {
				p := int64(idx)
				it.PageIdx = &p
			}
		}
		if it.PageIdx != nil {
			var label, ptext string
			err := q.QueryRow(ctx, "SELECT label, text FROM doc_pages WHERE document_id=$1 AND idx=$2", *it.DocumentID, *it.PageIdx).
				Scan(&label, &ptext)
			if err == nil {
				it.PageLabel = label
				if !strings.Contains(normSpace(ptext), normSpace(text)) {
					it.Meta["quote_found"] = false
				}
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		} else {
			it.Meta["quote_found"] = false
		}
	case "sighting":
		if in.SightingID <= 0 {
			return nil, bad("say which sighting (sighting_id)")
		}
		var date, loc, country, summary, origin, dt *string
		var doc int32
		var page *int32
		err := q.QueryRow(ctx, `SELECT s.date, s.location, s.country, s.summary, s.origin, s.document_id, s.page_idx, d.title
			FROM sightings s JOIN documents d ON d.id = s.document_id WHERE s.id=$1`, in.SightingID).
			Scan(&date, &loc, &country, &summary, &origin, &doc, &page, &dt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, bad("no sighting %d", in.SightingID)
		}
		if err != nil {
			return nil, err
		}
		sid, d := in.SightingID, int64(doc)
		it.SightingID, it.DocumentID = &sid, &d
		if page != nil {
			p := int64(*page)
			it.PageIdx = &p
		}
		it.Title = SightingTitle(deref(date), deref(loc), deref(country))
		it.Body = cutRunes(deref(summary), 4000)
		if deref(origin) == "manual" {
			it.Meta["manual"] = true
		}
	case "link":
		u := strings.TrimSpace(in.URL)
		if !ValidURL(u) {
			return nil, bad("give an http(s) address")
		}
		it.URL, it.Title, it.Body = cutRunes(u, 2000), title, cutRunes(text, 4000)
		if pu, err := url.Parse(u); err == nil {
			it.Source = strings.TrimPrefix(pu.Host, "www.")
		}
		if it.Title == "" {
			it.Title = it.Source
		}
		if in.JobID > 0 {
			it.Meta["job"] = in.JobID
		}
		if in.DocumentID > 0 {
			d := in.DocumentID
			it.DocumentID = &d
		}
	case "file":
		if in.DocumentID <= 0 && in.JobID <= 0 {
			return nil, bad("say which document (document_id) or upload (job_id)")
		}
		it.Title, it.Body = title, cutRunes(text, 4000)
		if in.DocumentID > 0 {
			d := in.DocumentID
			it.DocumentID = &d
			if it.Title == "" {
				q.QueryRow(ctx, "SELECT title FROM documents WHERE id=$1", d).Scan(&it.Title)
			}
		}
		if in.JobID > 0 {
			it.Meta["job"] = in.JobID
		}
		if it.Title == "" {
			it.Title = "Uploaded file"
		}
	default:
		return nil, bad("kind must be one of %s", strings.Join(Kinds, ", "))
	}
	it.Tags = NormTags(append(append([]string{}, in.Tags...), TagsOf(it.Body, it.Note)...))
	if in.Kind != "note" && in.Kind != "link" && in.Kind != "file" {
		it.Tags = NormTags(append(append([]string{}, in.Tags...), TagsOf(it.Note)...)) // a copied text's #words aren't the researcher's tags
	}
	return it, nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func normSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

// PlaceText is "Socorro, New Mexico, USA": the place with the country when it doesn't name it.
func PlaceText(place, country string) string {
	if country != "" && !strings.Contains(strings.ToLower(place), strings.ToLower(country)) {
		if place != "" {
			place += ", "
		}
		place += country
	}
	return place
}

// SightingTitle is "1964-04-24 · Socorro, New Mexico".
func SightingTitle(date, place, country string) string {
	if date == "" {
		date = "undated"
	}
	if place = PlaceText(place, country); place == "" {
		return date
	}
	return date + " · " + place
}

// ---------------------------------------------------------------- the store

// itemJSON is the item's values as the history keeps them.
func itemJSON(it *Item) map[string]any {
	m := map[string]any{"kind": it.Kind, "title": it.Title, "body": it.Body, "note": it.Note, "tags": it.Tags}
	if it.URL != "" {
		m["url"] = it.URL
	}
	if it.Source != "" {
		m["source"] = it.Source
	}
	if it.Date != "" {
		m["date"] = it.Date
	}
	for k, p := range map[string]*int64{"document_id": it.DocumentID, "page_idx": it.PageIdx, "annotation_id": it.AnnotationID,
		"news_item_id": it.NewsItemID, "sighting_id": it.SightingID} {
		if p != nil {
			m[k] = *p
		}
	}
	return m
}

// LogEdit writes one history row.
func LogEdit(ctx context.Context, q Querier, target string, id int64, slug, action, by string, before, after any) error {
	j := func(v any) any {
		if v == nil {
			return nil
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	var s any
	if slug != "" {
		s = slug
	}
	if by == "" {
		by = "you"
	}
	_, err := q.Exec(ctx, "INSERT INTO manual_edits(target, target_id, dossier_slug, action, by_name, before, after) VALUES($1,$2,$3,$4,$5,$6::jsonb,$7::jsonb)",
		target, id, s, action, by, j(before), j(after))
	return err
}

// InsertItem stores a prepared item (its ID and AddedAt are set) and logs it.
func InsertItem(ctx context.Context, q Querier, it *Item) error {
	if it.AddedBy == "" {
		it.AddedBy = "you"
	}
	if it.Tags == nil {
		it.Tags = []string{}
	}
	meta, _ := json.Marshal(it.Meta)
	nz := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	err := q.QueryRow(ctx, `INSERT INTO dossier_items(dossier_slug, kind, title, body, url, source, item_date, document_id, page_idx,
		page_label, annotation_id, news_item_id, sighting_id, tags, note, meta, added_by) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,
		$13,$14,$15,$16::jsonb,$17) RETURNING id, added_at`, nz(it.Slug), it.Kind, it.Title, it.Body, nz(it.URL), nz(it.Source), nz(it.Date),
		it.DocumentID, it.PageIdx, nz(it.PageLabel), it.AnnotationID, it.NewsItemID, it.SightingID, it.Tags, it.Note, string(meta),
		it.AddedBy).Scan(&it.ID, &it.AddedAt)
	if err != nil {
		return err
	}
	return LogEdit(ctx, q, "item", it.ID, it.Slug, "created", it.AddedBy, nil, itemJSON(it))
}

// ItemEdit is a change to an item: the fields given (nil = unchanged).
type ItemEdit struct {
	Title, Body, Note, URL *string
	Tags                   []string // nil = from the text's #tags
}

// EditItem changes an item and logs the change; it answers the item as it is now (nil when there is none).
func EditItem(ctx context.Context, q Querier, id int64, e ItemEdit, by string) (*Item, error) {
	it, err := GetItem(ctx, q, id)
	if err != nil || it == nil {
		return nil, err
	}
	before := itemJSON(it)
	if e.Title != nil {
		it.Title = cutRunes(strings.Join(strings.Fields(*e.Title), " "), 300)
	}
	if e.Body != nil {
		b := strings.TrimSpace(*e.Body)
		if it.Kind == "note" && b == "" {
			return nil, bad("a note can't be empty: remove it instead")
		}
		it.Body = cutRunes(b, 20000)
	}
	if e.Note != nil {
		it.Note = cutRunes(strings.TrimSpace(*e.Note), 4000)
	}
	if e.URL != nil && it.Kind == "link" {
		u := strings.TrimSpace(*e.URL)
		if !ValidURL(u) {
			return nil, bad("give an http(s) address")
		}
		it.URL = u
	}
	if e.Tags != nil {
		it.Tags = NormTags(e.Tags)
	} else if it.Kind == "note" || it.Kind == "link" || it.Kind == "file" {
		it.Tags = NormTags(TagsOf(it.Body, it.Note))
	} else {
		it.Tags = NormTags(TagsOf(it.Note))
	}
	if by == "" {
		by = "you"
	}
	var url any
	if it.URL != "" {
		url = it.URL
	}
	if err := q.QueryRow(ctx, `UPDATE dossier_items SET title=$2, body=$3, note=$4, url=$5, tags=$6, updated_by=$7, updated_at=now()
		WHERE id=$1 RETURNING updated_at`, id, it.Title, it.Body, it.Note, url, it.Tags, by).Scan(&it.UpdatedAt); err != nil {
		return nil, err
	}
	it.UpdatedBy = by
	return it, LogEdit(ctx, q, "item", id, it.Slug, "updated", by, before, itemJSON(it))
}

// RemoveItem deletes an item and logs it; a sighting entered by hand that no other item refers to is deleted with
// it (and logged). It says which dossier the item was in ("" when there was none).
func RemoveItem(ctx context.Context, q Querier, id int64, by string) (string, error) {
	it, err := GetItem(ctx, q, id)
	if err != nil || it == nil {
		return "", err
	}
	if _, err := q.Exec(ctx, "DELETE FROM dossier_items WHERE id=$1", id); err != nil {
		return "", err
	}
	if err := LogEdit(ctx, q, "item", id, it.Slug, "removed", by, itemJSON(it), nil); err != nil {
		return "", err
	}
	if it.Manual != nil {
		var others int
		if err := q.QueryRow(ctx, "SELECT count(*) FROM dossier_items WHERE sighting_id=$1", it.Manual.SightingID).Scan(&others); err != nil {
			return "", err
		}
		if others == 0 {
			if err := DeleteManual(ctx, q, it.Manual.SightingID, by); err != nil {
				return "", err
			}
		}
	}
	return it.Slug, nil
}

// Edit is one row of an item's (or a manual sighting's) history.
type Edit struct {
	Action, By    string
	At            time.Time
	Before, After map[string]any
}

// History is the edits of an item and, for a manual sighting, of the sighting, oldest first.
func History(ctx context.Context, q Querier, target string, id int64) ([]Edit, error) {
	conds := "target=$1 AND target_id=$2"
	args := []any{target, id}
	if target == "item" {
		var sid *int32
		var manual bool
		err := q.QueryRow(ctx, "SELECT sighting_id, coalesce((meta->>'manual')::boolean, false) FROM dossier_items WHERE id=$1", id).
			Scan(&sid, &manual)
		if err == nil && sid != nil && manual {
			conds = "(" + conds + ") OR (target='sighting' AND target_id=$3)"
			args = append(args, int64(*sid))
		}
	}
	rows, err := q.Query(ctx, "SELECT action, by_name, at, before, after FROM manual_edits WHERE "+conds+" ORDER BY at, id", args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Edit, error) {
		var e Edit
		var b, a []byte
		err := r.Scan(&e.Action, &e.By, &e.At, &b, &a)
		if len(b) > 0 {
			json.Unmarshal(b, &e.Before)
		}
		if len(a) > 0 {
			json.Unmarshal(a, &e.After)
		}
		return e, err
	})
}

// AddItem adds a prepared item to a dossier (an existing one, or a new one titled to.NewTitle) and rewrites the
// dossier's files.
func AddItem(ctx context.Context, env Env, to Target, it *Item, by string) (*Added, error) {
	res := &Added{}
	if strings.TrimSpace(to.NewTitle) != "" {
		slug, err := CreateChatOnly(env.Workspace, to.NewTitle)
		if err != nil {
			return nil, err
		}
		res.Slug, res.Created = slug, true
	} else {
		if _, ok := ReadDossier(env.Workspace, to.Slug); !ok {
			return nil, ErrNoDossier
		}
		res.Slug = to.Slug
	}
	d, _ := ReadDossier(env.Workspace, res.Slug)
	res.Label = d.Label
	if by == "" {
		by = "you"
	}
	it.Slug, it.AddedBy = res.Slug, by
	if err := InsertItem(ctx, env.Pool, it); err != nil {
		if res.Created {
			removeDossierJSON(env.Workspace, res.Slug)
		}
		return nil, err
	}
	if it.Kind == "sighting" && it.SightingID != nil && it.IsManual() {
		env.Pool.Exec(ctx, "UPDATE manual_sightings SET dossier_slug=$2 WHERE sighting_id=$1 AND dossier_slug IS NULL", *it.SightingID, res.Slug)
	}
	res.IDs = []int64{it.ID}
	if env.By == "" {
		env.By = by
	}
	res.Refresh = DoRefresh(ctx, env, res.Slug)
	return res, nil
}

// AddItems adds several prepared items to one dossier (made once when to.NewTitle is given) in one transaction,
// and rewrites the dossier's files once (the Notes page's "Add selected to dossier").
func AddItems(ctx context.Context, env Env, to Target, items []*Item, by string) (*Added, error) {
	if len(items) == 0 {
		return nil, bad("nothing to add")
	}
	res := &Added{}
	if strings.TrimSpace(to.NewTitle) != "" {
		slug, err := CreateChatOnly(env.Workspace, to.NewTitle)
		if err != nil {
			return nil, err
		}
		res.Slug, res.Created = slug, true
	} else {
		if _, ok := ReadDossier(env.Workspace, to.Slug); !ok {
			return nil, ErrNoDossier
		}
		res.Slug = to.Slug
	}
	d, _ := ReadDossier(env.Workspace, res.Slug)
	res.Label = d.Label
	if by == "" {
		by = "you"
	}
	fail := func(err error) (*Added, error) {
		if res.Created {
			removeDossierJSON(env.Workspace, res.Slug)
		}
		return nil, err
	}
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback(ctx)
	for _, it := range items {
		it.Slug, it.AddedBy = res.Slug, by
		if err := InsertItem(ctx, tx, it); err != nil {
			return fail(err)
		}
		res.IDs = append(res.IDs, it.ID)
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	if env.By == "" {
		env.By = by
	}
	res.Refresh = DoRefresh(ctx, env, res.Slug)
	return res, nil
}

// AddLoose stores a prepared item outside any dossier (a note on the Notes page, a news item saved to Notes):
// dossier_slug stays NULL (migration 0018) and no dossier's files are rewritten.
func AddLoose(ctx context.Context, q Querier, it *Item, by string) error {
	if by == "" {
		by = "you"
	}
	it.Slug, it.AddedBy = "", by
	return InsertItem(ctx, q, it)
}

// MoveItem puts an item in another dossier, or in none (slug ""), and logs it; it answers the dossier it was in.
// The caller rewrites both dossiers' files.
func MoveItem(ctx context.Context, q Querier, id int64, slug, by string) (string, error) {
	var old *string
	if err := q.QueryRow(ctx, "SELECT dossier_slug FROM dossier_items WHERE id=$1", id).Scan(&old); err != nil {
		return "", err
	}
	was := deref(old)
	if was == slug {
		return was, nil
	}
	var to any
	if slug != "" {
		to = slug
	}
	if by == "" {
		by = "you"
	}
	if _, err := q.Exec(ctx, "UPDATE dossier_items SET dossier_slug=$2, updated_by=$3, updated_at=now() WHERE id=$1", id, to, by); err != nil {
		return "", err
	}
	return was, LogEdit(ctx, q, "item", id, slug, "updated", by, map[string]any{"dossier": was}, map[string]any{"dossier": slug})
}

// ---------------------------------------------------------------- the section in the dossier's files

// ItemsHeading opens the items' section of the dossier's Markdown.
const ItemsHeading = "## Notes and additions"

const itemsMarker = "\n" + ItemsHeading + "\n"

// mdBlock is free text as lines the dossier's renderer shows as written: no line taken for a heading or a table.
func mdBlock(s string) string {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(s), "\r\n", "\n"), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "|") || strings.HasPrefix(l, "#") {
			lines[i] = " " + l
		}
	}
	return strings.Join(lines, "\n")
}

// ItemHref is where an item came from, as a link in this site ("" when it has none).
func ItemHref(it *Item) string {
	switch {
	case it.Kind == "sighting" && it.SightingID != nil:
		return fmt.Sprintf("/atlas?s=%d", *it.SightingID)
	case it.DocumentID != nil && it.PageIdx != nil:
		return fmt.Sprintf("/doc/%d?p=%d", *it.DocumentID, *it.PageIdx)
	case it.DocumentID != nil:
		return fmt.Sprintf("/doc/%d", *it.DocumentID)
	case it.Kind == "news" && it.NewsItemID != nil && it.URL == "":
		return "/news"
	}
	return ""
}

// AddedByText is "added by you" or "added by <agent> (agent)".
func AddedByText(by string) string {
	if ByYou(by) {
		return "added by you"
	}
	return "added by " + by + " (agent)"
}

// ItemsSection is the Markdown of the items' section ("" when there are none).
func ItemsSection(items []*Item) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(itemsMarker)
	fmt.Fprintf(&b, "\n_%d item(s) added by hand or by an agent: notes, news, passages, sightings, links and files. Each is a "+
		"copy made when it was added._\n", len(items))
	for _, it := range items {
		head := KindLabel[it.Kind]
		if it.IsManual() {
			head = "Sighting entered by hand"
		}
		if it.Title != "" {
			head += ": " + oneLine(it.Title)
		}
		b.WriteString("\n### " + head + "\n\n")
		meta := []string{it.AddedAt.UTC().Format("2006-01-02"), AddedByText(it.AddedBy)}
		if it.UpdatedAt != nil {
			meta = append(meta, "edited "+it.UpdatedAt.UTC().Format("2006-01-02"))
		}
		if it.Source != "" {
			meta = append(meta, oneLine(it.Source))
		}
		if it.Date != "" {
			meta = append(meta, it.Date)
		}
		if it.PageLabel != "" && it.Kind == "passage" {
			meta = append(meta, "p. "+oneLine(it.PageLabel))
		}
		if h := ItemHref(it); h != "" {
			meta = append(meta, "[where it is]("+h+")")
		}
		if it.URL != "" && ValidURL(it.URL) {
			meta = append(meta, "<"+strings.ReplaceAll(it.URL, " ", "%20")+">")
		}
		b.WriteString("_" + strings.Join(meta, " · ") + "_\n\n")
		if it.Manual != nil {
			b.WriteString(it.Manual.Markdown())
		} else if it.Body != "" {
			if it.Kind == "passage" {
				b.WriteString("_“" + oneLine(it.Body) + "”_\n")
			} else {
				b.WriteString(mdBlock(it.Body) + "\n")
			}
		}
		if len(it.Tags) > 0 {
			b.WriteString("\n**Tags:** " + strings.Join(it.Tags, ", ") + "\n")
		}
		if n := oneLine(it.Note); n != "" {
			b.WriteString("\n**Note:** " + n + "\n")
		}
	}
	return b.String()
}

// ItemsJSON is the "items" list of the dossier's .json (key, value pairs in a fixed order).
func ItemsJSON(items []*Item) [][][2]any {
	var out [][][2]any
	opt := func(p *int64) any {
		if p == nil {
			return nil
		}
		return *p
	}
	for _, it := range items {
		tags := []any{}
		for _, t := range it.Tags {
			tags = append(tags, t)
		}
		var upd any
		if it.UpdatedAt != nil {
			upd = it.UpdatedAt.UTC().Format(time.RFC3339)
		}
		o := [][2]any{{"id", it.ID}, {"kind", it.Kind}, {"manual", it.IsManual()}, {"title", it.Title}, {"body", it.Body},
			{"url", it.URL}, {"source", it.Source}, {"date", it.Date}, {"document_id", opt(it.DocumentID)}, {"page_idx", opt(it.PageIdx)},
			{"annotation_id", opt(it.AnnotationID)}, {"news_item_id", opt(it.NewsItemID)}, {"sighting_id", opt(it.SightingID)},
			{"tags", tags}, {"note", it.Note}, {"added_by", it.AddedBy}, {"added_at", it.AddedAt.UTC().Format(time.RFC3339)},
			{"updated_at", upd}}
		out = append(out, o)
	}
	return out
}

// Appendix is everything the dossier's files carry after their generated part: the items, then the chat answers.
func Appendix(ctx context.Context, q Querier, slug string) (string, []*Item, []*Attachment, error) {
	items, err := Items(ctx, q, slug)
	if err != nil {
		return "", nil, nil, err
	}
	atts, err := List(ctx, q, slug)
	if err != nil {
		return "", nil, nil, err
	}
	return ItemsSection(items) + Section(atts), items, atts, nil
}
