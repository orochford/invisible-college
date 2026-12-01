package web

// The news reader (/news), ported from dixie/web_news.py: the page (both tabs; they are drawn by its script),
// the reading-side JSON (GET /news/items, /news/item/<id>, /news/feeds) and the two flag POSTs that only flip
// columns (POST /news/item/<id> {read?, starred?}, POST /news/read-all). The feed-management writes, OPML, refresh
// and "save to library" are in pages_news_write.go. Template: webassets/news.html.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/webassets"
)

func (s *Server) registerNews() {
	s.Handle("/news", http.HandlerFunc(s.newsPage))
	s.Handle("/news/feeds", http.HandlerFunc(s.newsFeeds))
	s.Handle("/news/items", http.HandlerFunc(s.newsItems))
	s.Handle("/news/item/", http.HandlerFunc(s.newsItem))
	s.Handle("/news/read-all", http.HandlerFunc(s.newsReadAll))
	s.Handle("/news/img/", http.HandlerFunc(s.newsImg))
	s.Handle("/news/images", http.HandlerFunc(s.newsImages))
	s.Handle("/news/tile/", http.HandlerFunc(s.newsTile))
	s.Handle("/news/icon/", http.HandlerFunc(s.newsIcon))
	s.Handle("/news/feedicon/", http.HandlerFunc(s.newsFeedIcon))
	s.registerNewsWrite()
	s.registerSources()
}

// newsViews are web_news.VIEWS, in order (the counts object keeps it).
var newsViewKeys = []string{"sightings", "relevant", "all", "starred", "unread"}
var newsViews = map[string]string{
	"sightings": "(i.sighting_kind IN ('new', 'retelling') OR coalesce(i.sightings_rows, 0) > 0)",
	"relevant":  "coalesce(i.relevance, 3) >= 2",
	"all":       "true",
	"starred":   "i.starred",
	"unread":    "NOT i.read",
}

const (
	newsPerPage      = 40
	newsSummaryChars = 600
)

var newsItemKeys = []string{"id", "title", "link", "resolved_link", "published", "created_at", "feed_id", "feed_title",
	"feed_site", "relevance", "relevance_why", "document_id", "read", "starred", "sighting_kind", "sighting_why",
	"sightings_rows", "sightings_doc", "image", "author", "summary"}
var newsDetailKeys = append(append([]string{}, newsItemKeys...), "content", "guid")

// newsCSP is the page's policy: pyCSP (pictures only from this server: thumbnails, tiles, logos).
var newsCSP = pyCSP

func newsIsGet(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

func newsView(v any) string {
	if s, ok := v.(string); ok && newsViews[s] != "" {
		return s
	}
	return "all"
}

// newsFilters is web_news._filters: a feed and every word of the search in the title or summary.
func newsFilters(feed *int64, q string, args *[]any) []string {
	arg := func(v any) string {
		*args = append(*args, v)
		return fmt.Sprintf("$%d", len(*args))
	}
	var where []string
	if feed != nil {
		where = append(where, "i.feed_id = "+arg(*feed))
	}
	words := pyFields(q)
	if len(words) > 8 {
		words = words[:8]
	}
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	for _, w := range words {
		p := arg("%" + anCut(esc.Replace(w), 100) + "%")
		where = append(where, "(i.title ILIKE "+p+" OR i.summary ILIKE "+p+")")
	}
	if len(where) == 0 {
		return []string{"true"}
	}
	return where
}

func newsPick(o grObj, keys []string, rename map[string]string) grObj {
	out := make(grObj, 0, len(keys))
	for _, k := range keys {
		src := k
		if r, ok := rename[k]; ok {
			src = r
		}
		out = append(out, grKV{k, o.get(src)})
	}
	return out
}

// newsList is web_news.list_items.
func (s *Server) newsList(ctx context.Context, view string, feed *int64, offset, limit int64, q string) (grObj, error) {
	var args []any
	where := strings.Join(newsFilters(feed, q, &args), " AND ")
	var parts []string
	for _, k := range newsViewKeys {
		parts = append(parts, "count(*) FILTER (WHERE "+newsViews[k]+") AS "+k)
	}
	crow, err := s.Pool.Query(ctx, "SELECT "+strings.Join(parts, ", ")+" FROM rss_items i WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	counts, err := pyRowObjs(crow, pyISOTime)
	if err != nil {
		return nil, err
	}
	n := len(args)
	rows, err := s.Pool.Query(ctx, fmt.Sprintf("SELECT i.*, left(i.summary, %d) AS summary_head, f.title AS feed_title, "+
		"f.site AS feed_site FROM rss_items i JOIN rss_feeds f ON f.id = i.feed_id WHERE %s AND %s "+
		"ORDER BY coalesce(i.published, i.created_at) DESC, i.id DESC LIMIT $%d OFFSET $%d",
		newsSummaryChars, where, newsViews[view], n+1, n+2), append(args, limit+1, offset)...)
	if err != nil {
		return nil, err
	}
	objs, err := pyRowObjs(rows, pyISOTime)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for i, o := range objs {
		if int64(i) < limit {
			var id int64
			if _, err := fmt.Sscan(fmt.Sprint(o.get("id")), &id); err == nil {
				ids = append(ids, id)
			}
		}
	}
	notes := s.newsNoteCounts(ctx, ids) // notes written about each item, and whether it was saved to Notes
	items := []any{}
	for i, o := range objs {
		if int64(i) >= limit {
			break
		}
		var id int64
		fmt.Sscan(fmt.Sprint(o.get("id")), &id)
		items = append(items, append(newsWithThumb(newsPick(o, newsItemKeys, map[string]string{"summary": "summary_head"}), o),
			grKV{"notes", notes[id][0]}, grKV{"kept", notes[id][1]}))
	}
	return grObj{{"view", view}, {"items", items}, {"offset", offset}, {"more", int64(len(objs)) > limit},
		{"counts", counts[0]}}, nil
}

func (s *Server) newsGet(ctx context.Context, id int64) (grObj, error) {
	rows, err := s.Pool.Query(ctx, "SELECT i.*, f.title AS feed_title, f.site AS feed_site FROM rss_items i "+
		"JOIN rss_feeds f ON f.id = i.feed_id WHERE i.id = $1", id)
	if err != nil {
		return nil, err
	}
	objs, err := pyRowObjs(rows, pyISOTime)
	if err != nil || len(objs) == 0 {
		return nil, err
	}
	return append(newsWithThumb(newsPick(objs[0], newsDetailKeys, nil), objs[0]), grKV{"notes", s.newsNotes(ctx, id)}), nil
}

// newsWithThumb adds "thumb", always a picture on this server: the item's cached card picture (/news/img/<id>),
// else its source tile (/news/tile/<id>); and "icon", its source's small logo (/news/icon/<id>).
func newsWithThumb(it, row grObj) grObj {
	thumb := fmt.Sprintf("/news/tile/%v", row.get("id"))
	if name, ok := row.get("image_thumb").(string); ok && name != "" {
		thumb = fmt.Sprintf("/news/img/%v", row.get("id"))
	}
	return append(it, grKV{"thumb", thumb}, grKV{"icon", fmt.Sprintf("/news/icon/%v", row.get("id"))})
}

func (s *Server) newsPage(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	t := pyLastQ(r, "t", "")
	cfg := strings.ReplaceAll(grDumps(grObj{{"token", t}, {"per", int64(newsPerPage)}}), "<", `\u003c`)
	html := webassets.Get("news.html")
	html = strings.ReplaceAll(html, "__STYLE__", webassets.Get("style.css"))
	html = strings.ReplaceAll(html, "__TITLE__", H(s.Title))
	html = strings.ReplaceAll(html, "__T__", H(t))
	html = strings.ReplaceAll(html, "__TOPBAR__", webassets.Get("topbar.html")+s.Nav(t, "News", "news", ""))
	html = strings.ReplaceAll(html, "__CFG__", cfg)
	html = strings.ReplaceAll(html, "__SOURCEBUILDER__", s.sourceBuilderHTML(r.Context(), t, "sb-news-url"))
	nwHTML(w, newsCSP, html+webassets.Get("dossierpick.html")+s.noteEditorHTML(t))
}

func (s *Server) newsFeeds(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	rows, err := s.Pool.Query(r.Context(), "SELECT f.*, (SELECT count(*) FROM rss_items i WHERE i.feed_id=f.id AND NOT i.read) AS unread, "+
		"(SELECT count(*) FROM rss_items i WHERE i.feed_id=f.id) AS items FROM rss_feeds f ORDER BY folder, lower(title)")
	if err != nil {
		anServerErr(w, err)
		return
	}
	objs, err := pyRowObjs(rows, pyISOTime)
	if err != nil {
		anServerErr(w, err)
		return
	}
	out := []any{}
	for _, o := range objs {
		out = append(out, o)
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// newsFeedOf is web_news.feed_of: int(v) when str(v or "") is all digits.
func newsFeedOf(v any) *int64 {
	if !anJtruthy(v) {
		return nil
	}
	if n, ok := pyDigits(nwStrOf(v)); ok {
		return &n
	}
	return nil
}

func (s *Server) newsItems(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	view := newsView(pyLastQ(r, "view", ""))
	offset, limit := int64(0), int64(newsPerPage)
	if n, ok := pyDigits(pyLastQ(r, "offset", "")); ok {
		offset = min(n, 100000)
	}
	if n, ok := pyDigits(pyLastQ(r, "limit", "")); ok {
		limit = max(1, min(n, 200))
	}
	out, err := s.newsList(r.Context(), view, newsFeedOf(pyLastQ(r, "feed", "")), offset, limit, anCut(pyLastQ(r, "q", ""), 300))
	if err != nil {
		anServerErr(w, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

func (s *Server) newsItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/news/item/")
	if seg, ok := strings.CutSuffix(rest, "/chat"); ok { // "Chat about this" (pages_notes_write.go)
		id, ok := pyPathInt(seg)
		if !ok {
			stNotFound(w)
			return
		}
		s.newsChat(w, r, id)
		return
	}
	if seg, ok := strings.CutSuffix(rest, "/save"); ok {
		id, ok := pyPathInt(seg)
		if !ok {
			stNotFound(w)
			return
		}
		s.newsSave(w, r, id)
		return
	}
	id, ok := pyPathInt(rest)
	if !ok {
		stNotFound(w)
		return
	}
	if !(newsIsGet(r) || r.Method == http.MethodPost) {
		stNoMethod(w)
		return
	}
	if r.Method == http.MethodPost {
		s.newsMark(w, r, id)
		return
	}
	it, err := s.newsGet(r.Context(), id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if it == nil {
		nwBad(w, r, http.StatusNotFound, "no such item")
		return
	}
	nwWriteJSON(w, r, http.StatusOK, it)
}

const newsGuardMsg = "needs the token, JSON and this page's origin"

// newsMark is item_mark: set read and/or starred (rss.mark: read first, then starred).
func (s *Server) newsMark(w http.ResponseWriter, r *http.Request, id int64) {
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	var flags []string
	for _, k := range []string{"read", "starred"} {
		if data.Has(k) {
			flags = append(flags, k)
		}
	}
	if len(flags) == 0 {
		nwBad(w, r, http.StatusBadRequest, "give read and/or starred")
		return
	}
	ctx := r.Context()
	var one int64
	if err := s.Pool.QueryRow(ctx, "SELECT id FROM rss_items WHERE id = $1", id).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
		nwBad(w, r, http.StatusNotFound, "no such item")
		return
	} else if err != nil {
		anServerErr(w, err)
		return
	}
	for _, k := range flags {
		if _, err := s.Pool.Exec(ctx, "UPDATE rss_items SET "+k+"=$2 WHERE id=ANY($1::int[])", []int64{id},
			anJtruthy(data.Get(k))); err != nil {
			anServerErr(w, err)
			return
		}
	}
	var read, starred bool
	if err := s.Pool.QueryRow(ctx, "SELECT id, read, starred FROM rss_items WHERE id = $1", id).Scan(&one, &read, &starred); err != nil {
		anServerErr(w, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"id", one}, {"read", read}, {"starred", starred}})
}

// newsReadAll is read_all: mark read every unread item the filters show.
func (s *Server) newsReadAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	view := newsView(data.Get("view"))
	q := ""
	if v := data.Get("q"); anJtruthy(v) {
		q = anCut(nwStrOf(v), 300)
	}
	var args []any
	where := strings.Join(newsFilters(newsFeedOf(data.Get("feed")), q, &args), " AND ")
	tag, err := s.Pool.Exec(r.Context(), "UPDATE rss_items i SET read = true WHERE "+where+" AND "+newsViews[view]+
		" AND NOT i.read", args...)
	if err != nil {
		anServerErr(w, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"marked", tag.RowsAffected()}})
}

// ---------------------------------------------------------------- helpers (also used by pages_review.go, pages_add.go)

// nwWriteJSON is Starlette's JSONResponse(v, status_code=code, headers=env.headers): compact JSON, gzipped like
// the Python UI when it's large (pyWriteMaybeGzip).
func nwWriteJSON(w http.ResponseWriter, r *http.Request, code int, v any) {
	w.Header().Set("Content-Security-Policy", pyCSP)
	w.Header().Set("Content-Type", "application/json")
	if code == http.StatusOK {
		pyWriteMaybeGzip(w, r, []byte(pyDumpsC(v, false)))
		return
	}
	w.WriteHeader(code)
	w.Write([]byte(pyDumpsC(v, false)))
}

func nwBad(w http.ResponseWriter, r *http.Request, code int, msg string) {
	nwWriteJSON(w, r, code, grObj{{"error", msg}})
}

// nwHTML writes a page as HTMLResponse(env.skeleton(html), headers=...) does.
func nwHTML(w http.ResponseWriter, csp, html string) {
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(strings.Replace(webassets.Get("skeleton.html"), "__PAGE__", html, 1)))
}

// nwStrOf is Python's str(v) for a decoded JSON body value.
func nwStrOf(v any) string {
	if n, ok := v.(json.Number); ok {
		return grNumStr(n)
	}
	return anPyStr(v)
}
