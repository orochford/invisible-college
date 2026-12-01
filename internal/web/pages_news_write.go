package web

// The news page's write routes, ported from dixie/web_news.py: subscribe by URL (a feed, or a page that
// advertises one: internal/news.Discover), edit and remove feeds, refresh (queues job news.fetch, which the Go
// executor runs), OPML import and export, and "save to library" (queues job news.save, which the Go executor
// runs: internal/clijobs/newsjobs.go fetches, parses and embeds the article). GET /news/job/<id> reports those jobs to the page.
//
// Differences from Python, on purpose: new items are scored by a queued news.process job instead of inside the
// request, so /news/add answers "scored": null and adds "process_job"; /news/refresh answers {job, text} at once
// and the page follows the job (Python waited for the whole refresh).

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/jobs"
	"dixie/internal/news"
)

const newsOPMLMax = 2 * 1024 * 1024

func (s *Server) registerNewsWrite() {
	s.Handle("/news/add", http.HandlerFunc(s.newsAdd))
	s.Handle("/news/feed/", http.HandlerFunc(s.newsFeedRoute))
	s.Handle("/news/refresh", http.HandlerFunc(s.newsRefresh))
	s.Handle("/news/opml", http.HandlerFunc(s.newsOPML))
	s.Handle("/news/job/", http.HandlerFunc(s.newsJob))
}

func (s *Server) queue() jobs.Queue { return jobs.Queue{Pool: s.Pool} }

// stNotFound and stNoMethod are Starlette's answers for a path no route matches and a method a route doesn't take.
func stNotFound(w http.ResponseWriter) { anPlain(w, http.StatusNotFound, "Not Found") }
func stNoMethod(w http.ResponseWriter) { anPlain(w, http.StatusMethodNotAllowed, "Method Not Allowed") }

// newsPublicURL is web_news.public_url: why a feed URL is refused, or "". Only http(s), and not this machine or
// link-local addresses (the server fetches the URL). A variable so tests can let httptest servers through.
var newsPublicURL = func(ctx context.Context, raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "not a URL"
	}
	host := strings.ToLower(u.Hostname())
	if (u.Scheme != "http" && u.Scheme != "https") || host == "" {
		return "only http:// and https:// feed addresses"
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		return "can't find " + host
	}
	for _, a := range addrs {
		ip := a.IP
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return host + " is a local address"
		}
	}
	return ""
}

// pyIntOf is Python's int(v) for a decoded JSON value: ok=false where int() raises TypeError or ValueError.
// Out-of-range values saturate (the callers clamp).
func pyIntOf(v any) (int64, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		return pyInt(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, ok := new(big.Float).SetString(x.String()); ok {
			if f.IsInf() {
				return 0, false
			}
			i, _ := f.Int(nil)
			if i.IsInt64() {
				return i.Int64(), true
			}
			if i.Sign() < 0 {
				return math.MinInt64, true
			}
			return math.MaxInt64, true
		}
	}
	return 0, false
}

func clampI(n, lo, hi int64) int64 { return max(lo, min(hi, n)) }

// nwStrip is str(v or "").strip() for a body value.
func nwStrip(v any) string {
	if !anJtruthy(v) {
		return ""
	}
	return strings.TrimSpace(nwStrOf(v))
}

// newsFeedRow is rss.find_feed by id: the feed as list_feeds gives it (with unread and items), or nil.
func (s *Server) newsFeedRow(ctx context.Context, id int64) (grObj, error) {
	rows, err := s.Pool.Query(ctx, "SELECT f.*, (SELECT count(*) FROM rss_items i WHERE i.feed_id=f.id AND NOT i.read) AS unread, "+
		"(SELECT count(*) FROM rss_items i WHERE i.feed_id=f.id) AS items FROM rss_feeds f WHERE f.id=$1", id)
	if err != nil {
		return nil, err
	}
	objs, err := pyRowObjs(rows, pyISOTime)
	if err != nil || len(objs) == 0 {
		return nil, err
	}
	return objs[0], nil
}

// newsSubscribe is rss.subscribe without the scoring: find the feed, upsert it, store its current items. It
// returns the feed row as RETURNING * gave it plus "new", and the new item ids.
func (s *Server) newsSubscribe(ctx context.Context, raw, folder string, title *string, every int64, auto *string) (grObj, []int64, error) {
	p, err := news.Discover(ctx, raw)
	if err != nil {
		return nil, nil, err
	}
	name := ""
	if title != nil {
		name = *title
	}
	if name == "" {
		name = news.ToText(p.Title)
	}
	if name == "" {
		name = p.URL
	}
	var link *string
	if p.Link != "" {
		link = &p.Link
	}
	rows, err := s.Pool.Query(ctx, `INSERT INTO rss_feeds(url,title,site,folder,every_minutes,auto_collection) VALUES($1,$2,$3,$4,$5,$6)
		ON CONFLICT(url) DO UPDATE SET title=EXCLUDED.title, folder=EXCLUDED.folder,
		every_minutes=EXCLUDED.every_minutes, auto_collection=EXCLUDED.auto_collection, enabled=true
		RETURNING *`, p.URL, anCut(name, 300), link, strings.TrimSpace(folder), max(5, every), auto)
	if err != nil {
		return nil, nil, err
	}
	objs, err := pyRowObjs(rows, pyISOTime)
	if err != nil {
		return nil, nil, err
	}
	feed := objs[0]
	id, _ := feed.get("id").(int64)
	ids, err := news.Store(ctx, s.Pool, id, p.Items)
	if err != nil {
		return nil, nil, err
	}
	if _, err := s.Pool.Exec(ctx, "UPDATE rss_feeds SET last_checked=now(), last_new=$2, last_error=NULL, last_error_detail=NULL, status='' WHERE id=$1",
		id, len(ids)); err != nil {
		return nil, nil, err
	}
	return append(feed, grKV{"new", int64(len(ids))}), ids, nil
}

// newsQueueProcess queues the scoring of new items (what rss.subscribe's triage did in the request).
func (s *Server) newsQueueProcess(ctx context.Context, ids []int64, feeds int) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	if err := news.QueueImages(ctx, s.queue(), ids, "web"); err != nil { // pictures first: a tile until then
		return 0, err
	}
	return s.queue().Enqueue(ctx, "news.process", map[string]any{"new_ids": ids, "auto": []any{},
		"by_feed": map[string]int{}, "errors": []any{}, "feeds": feeds}, "web", false)
}

// POST /news/add {url, folder, every_minutes, auto_collection}
func (s *Server) newsAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	ctx := r.Context()
	u := anCut(nwStrip(data.Get("url")), 2000)
	why := "give a feed or page address"
	if u != "" {
		why = newsPublicURL(ctx, u)
	}
	if why != "" {
		nwBad(w, r, http.StatusBadRequest, why)
		return
	}
	every := int64(60)
	if v := data.Get("every_minutes"); anJtruthy(v) {
		n, ok := pyIntOf(v)
		if !ok {
			nwBad(w, r, http.StatusBadRequest, "every_minutes must be a number")
			return
		}
		every = n
	}
	every = clampI(every, 5, 10080)
	var auto *string
	if a := anCut(nwStrip(data.Get("auto_collection")), 120); a != "" {
		auto = &a
	}
	feed, ids, err := s.newsSubscribe(ctx, u, anCut(nwStrip(data.Get("folder")), 80), nil, every, auto)
	if err != nil {
		nwBad(w, r, http.StatusUnprocessableEntity, anCut("Couldn't subscribe. "+err.Error(), 300))
		return
	}
	out := grObj{{"feed", feed}, {"new", feed.get("new")}, {"scored", nil}, {"found_at", feed.get("url")}, {"asked", u}}
	if pid, err := s.newsQueueProcess(ctx, ids, 1); err != nil {
		anServerErr(w, err)
		return
	} else if pid > 0 {
		out = append(out, grKV{"process_job", pid})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// /news/feed/<id> (POST: edit), /news/feed/<id>/remove (POST), /news/feed/<id>/find (POST: "Find the new feed",
// news.FindFor) and /news/feed/<id>/history (GET: the feed's address changes and states, rss_feed_events).
func (s *Server) newsFeedRoute(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/news/feed/")
	seg, remove := rest, false
	if strings.HasSuffix(rest, "/remove") {
		seg, remove = strings.TrimSuffix(rest, "/remove"), true
	}
	if id, ok := pyDigits(strings.TrimSuffix(rest, "/history")); ok && strings.HasSuffix(rest, "/history") {
		s.newsFeedHistory(w, r, id)
		return
	}
	find := false
	if strings.HasSuffix(rest, "/find") {
		seg, find = strings.TrimSuffix(rest, "/find"), true
	}
	id, ok := pyDigits(seg)
	if !ok {
		stNotFound(w)
		return
	}
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	ctx := r.Context()
	if id > 1<<31-1 { // asyncpg refuses the value: Python answers 500
		anServerErr(w, errors.New("value out of int32 range"))
		return
	}
	if find {
		s.newsFeedFind(w, r, id)
		return
	}
	if remove {
		tag, err := s.Pool.Exec(ctx, "DELETE FROM rss_feeds WHERE id=$1", id)
		if err != nil {
			anServerErr(w, err)
			return
		}
		nwWriteJSON(w, r, http.StatusOK, grObj{{"removed", tag.RowsAffected() == 1}})
		return
	}
	if f, err := s.newsFeedRow(ctx, id); err != nil {
		anServerErr(w, err)
		return
	} else if f == nil {
		nwBad(w, r, http.StatusNotFound, "no such feed")
		return
	}
	var cols []string
	var vals []any
	set := func(k string, v any) { cols = append(cols, k); vals = append(vals, v) }
	if data.Has("title") {
		if t := anCut(strings.TrimSpace(nwStrOf(data.Get("title"))), 300); t != "" {
			set("title", t)
		}
	}
	if data.Has("folder") {
		set("folder", anCut(nwStrip(data.Get("folder")), 80))
	}
	if data.Has("every_minutes") {
		n, ok := pyIntOf(data.Get("every_minutes"))
		if !ok {
			nwBad(w, r, http.StatusBadRequest, "every_minutes must be a number")
			return
		}
		set("every_minutes", clampI(n, 5, 10080))
	}
	if data.Has("enabled") {
		set("enabled", anJtruthy(data.Get("enabled")))
	}
	if data.Has("auto_collection") {
		var a *string
		if v := anCut(nwStrip(data.Get("auto_collection")), 120); v != "" {
			a = &v
		}
		set("auto_collection", a)
	}
	if len(cols) > 0 {
		parts := make([]string, len(cols))
		for i, c := range cols {
			parts[i] = fmt.Sprintf("%s=$%d", c, i+2)
		}
		if _, err := s.Pool.Exec(ctx, "UPDATE rss_feeds SET "+strings.Join(parts, ", ")+" WHERE id=$1",
			append([]any{id}, vals...)...); err != nil {
			anServerErr(w, err)
			return
		}
	}
	f, err := s.newsFeedRow(ctx, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"feed", f}})
}

// newsRefreshIDs is [int(i) for i in (data.get("ids") or []) if str(i).isdigit()][:500].
func newsRefreshIDs(v any) []int64 {
	var elems []any
	switch x := v.(type) {
	case []any:
		elems = x
	case string: // Python iterates the characters
		for _, c := range x {
			elems = append(elems, string(c))
		}
	case *anObj: // ... or the keys
		for _, k := range x.Keys {
			elems = append(elems, k)
		}
	}
	var out []int64
	for _, e := range elems {
		if _, isBool := e.(bool); isBool {
			continue
		}
		if n, ok := pyDigits(nwStrOf(e)); ok {
			out = append(out, n)
		}
		if len(out) == 500 {
			break
		}
	}
	return out
}

// POST /news/refresh {ids?} -> {ok, job, text}: queues news.fetch for those feeds, or for every enabled feed.
func (s *Server) newsRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	ids := newsRefreshIDs(data.Get("ids"))
	args := map[string]any{"all": true}
	what := "every enabled feed"
	if len(ids) > 0 {
		args = map[string]any{"feed_ids": ids}
		what = fmt.Sprintf("%d feed(s)", len(ids))
	}
	id, err := s.queue().Enqueue(r.Context(), "news.fetch", args, "web", false)
	if err != nil {
		anServerErr(w, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"job", id},
		{"text", fmt.Sprintf("refresh of %s queued as job %d", what, id)}, {"new", int64(0)}, {"errors", []any{}},
		{"skipped", false}})
}

// ------------------------------------------------------------------ OPML

type opmlEntry struct {
	URL    string
	Title  *string
	Folder string
}

type opmlNode struct {
	Name     string
	Attrs    map[string]string
	Children []*opmlNode
}

// readOPML is rss.read_opml: outlines with an xmlUrl, nested outlines becoming folders.
func readOPML(text string) ([]opmlEntry, error) {
	d := xml.NewDecoder(strings.NewReader(text))
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil } // the text is decoded already
	var root *opmlNode
	var stack []*opmlNode
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &opmlNode{Name: t.Name.Local, Attrs: map[string]string{}}
			for _, a := range t.Attr {
				n.Attrs[a.Name.Local] = a.Value
			}
			if len(stack) == 0 {
				if root != nil {
					return nil, errors.New("junk after document element")
				}
				root = n
			} else {
				p := stack[len(stack)-1]
				p.Children = append(p.Children, n)
			}
			stack = append(stack, n)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) == 0 && strings.TrimSpace(string(t)) != "" {
				return nil, errors.New("junk after document element")
			}
		}
	}
	if root == nil {
		return nil, errors.New("no element found")
	}
	var out []opmlEntry
	var walk func(n *opmlNode, folder string)
	walk = func(n *opmlNode, folder string) {
		for _, o := range n.Children {
			if o.Name != "outline" {
				continue
			}
			u := o.Attrs["xmlUrl"]
			if u == "" {
				u = o.Attrs["xmlurl"]
			}
			title := o.Attrs["title"]
			if title == "" {
				title = o.Attrs["text"]
			}
			if u != "" {
				e := opmlEntry{URL: u, Folder: folder}
				if title != "" {
					e.Title = &title
				}
				out = append(out, e)
			} else if title != "" {
				walk(o, title)
			} else {
				walk(o, folder)
			}
		}
	}
	body := root
	for _, c := range root.Children {
		if c.Name == "body" {
			body = c
			break
		}
	}
	walk(body, "")
	return out, nil
}

var opmlEsc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

// exportOPML is rss.export_opml.
func (s *Server) exportOPML(ctx context.Context) (string, error) {
	rows, err := s.Pool.Query(ctx, "SELECT folder, title, url, site FROM rss_feeds f ORDER BY folder, lower(title)")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type feed struct{ title, url, site string }
	by := map[string][]feed{}
	for rows.Next() {
		var folder, title, u string
		var site *string
		if err := rows.Scan(&folder, &title, &u, &site); err != nil {
			return "", err
		}
		by[folder] = append(by[folder], feed{title, u, anSp(site)})
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	lines := []string{`<?xml version="1.0" encoding="UTF-8"?>`, `<opml version="2.0">`,
		"<head><title>Dixie news feeds</title><dateCreated>" + time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05") +
			" GMT</dateCreated></head>", "<body>"}
	outline := func(f feed) string {
		t := opmlEsc.Replace(f.title)
		o := `<outline type="rss" text="` + t + `" title="` + t + `" xmlUrl="` + opmlEsc.Replace(f.url) + `"`
		if f.site != "" {
			o += ` htmlUrl="` + opmlEsc.Replace(f.site) + `"`
		}
		return o + "/>"
	}
	folders := make([]string, 0, len(by))
	for k := range by {
		folders = append(folders, k)
	}
	sort.Strings(folders)
	for _, folder := range folders {
		if folder != "" {
			fq := opmlEsc.Replace(folder)
			lines = append(lines, `<outline text="`+fq+`" title="`+fq+`">`)
			for _, f := range by[folder] {
				lines = append(lines, "  "+outline(f))
			}
			lines = append(lines, "</outline>")
		} else {
			for _, f := range by[folder] {
				lines = append(lines, outline(f))
			}
		}
	}
	lines = append(lines, "</body>", "</opml>")
	return strings.Join(lines, "\n") + "\n", nil
}

// GET /news/opml (download) and POST /news/opml (body: an OPML file)
func (s *Server) newsOPML(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		text, err := s.exportOPML(ctx)
		if err != nil {
			anServerErr(w, err)
			return
		}
		w.Header().Set("Content-Security-Policy", pyCSP)
		w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="feeds.opml"`)
		w.Write([]byte(text))
		return
	case http.MethodPost:
	default:
		stNoMethod(w)
		return
	}
	if !nwSameOrigin(r) {
		nwBad(w, r, http.StatusForbidden, "needs the token and this page's origin")
		return
	}
	if r.ContentLength < 0 {
		nwBad(w, r, http.StatusLengthRequired, "the size must be given (Content-Length)")
		return
	}
	const big = "an OPML file over 2 MB is not a feed list"
	if r.ContentLength > newsOPMLMax {
		nwBad(w, r, http.StatusRequestEntityTooLarge, big)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, newsOPMLMax+1))
	if err != nil {
		nwBad(w, r, http.StatusBadRequest, "the upload was cut short")
		return
	}
	if len(raw) > newsOPMLMax {
		nwBad(w, r, http.StatusRequestEntityTooLarge, big)
		return
	}
	entries, err := readOPML(strings.ToValidUTF8(string(raw), "�"))
	if err != nil {
		nwBad(w, r, http.StatusBadRequest, "not an OPML file: ParseError")
		return
	}
	if len(entries) == 0 {
		nwBad(w, r, http.StatusBadRequest, "no feeds found in that OPML file")
		return
	}
	ok, failed := int64(0), []any{}
	var newIDs []int64
	for i, e := range entries {
		if i == 500 {
			break
		}
		if why := newsPublicURL(ctx, e.URL); why != "" {
			failed = append(failed, []any{e.URL, why})
			continue
		}
		_, ids, err := s.newsSubscribe(ctx, e.URL, e.Folder, e.Title, 60, nil)
		if err != nil {
			failed = append(failed, []any{e.URL, anCut(err.Error(), 160)})
			continue
		}
		ok++
		newIDs = append(newIDs, ids...)
	}
	out := grObj{{"subscribed", ok}, {"failed", failed}, {"total", int64(len(entries))}}
	if pid, err := s.newsQueueProcess(ctx, newIDs, int(ok)); err != nil {
		anServerErr(w, err)
		return
	} else if pid > 0 {
		out = append(out, grKV{"process_job", pid})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// ------------------------------------------------------------------ save to library, job status

// newsSave is POST /news/item/<id>/save {collection?}: queue job news.save (rss.save_item, internal/clijobs.NewsSave).
// An item already in the library answers its document at once.
func (s *Server) newsSave(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	ctx := r.Context()
	var doc *int64
	var link *string
	err := s.Pool.QueryRow(ctx, "SELECT document_id, link FROM rss_items WHERE id=$1", id).Scan(&doc, &link)
	if errors.Is(err, pgx.ErrNoRows) {
		nwBad(w, r, http.StatusNotFound, "no such item")
		return
	} else if err != nil {
		anServerErr(w, err)
		return
	}
	if doc != nil {
		nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"document_id", *doc}})
		return
	}
	if link == nil || *link == "" {
		nwBad(w, r, http.StatusBadRequest, "this item has no link to fetch")
		return
	}
	var coll any
	if c := anCut(nwStrip(data.Get("collection")), 120); c != "" {
		coll = c
	}
	jid, err := s.queue().EnqueueOpts(ctx, "news.save", map[string]any{"item_id": id, "collection": coll}, "web",
		jobs.Opts{MaxAttempts: 1})
	if err != nil {
		anServerErr(w, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"job", jid}})
}

// newsJobKinds are the jobs the news page follows.
var newsJobKinds = []string{"news.fetch", "news.process", "news.save", "news.images"}

// GET /news/job/<id> -> {id, kind, status, summary, error, result}
func (s *Server) newsJob(w http.ResponseWriter, r *http.Request) {
	id, ok := pyPathInt(strings.TrimPrefix(r.URL.Path, "/news/job/"))
	if !ok {
		stNotFound(w)
		return
	}
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	o, err := s.jobObj(r.Context(), id, newsJobKinds)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if o == nil {
		nwBad(w, r, http.StatusNotFound, "no such job")
		return
	}
	nwWriteJSON(w, r, http.StatusOK, o)
}

// jobObj is one job of the given kinds as the pages poll it, or nil.
func (s *Server) jobObj(ctx context.Context, id int64, kinds []string) (grObj, error) {
	var kind, status string
	var summary, jerr *string
	var result []byte
	var progress []byte
	err := s.Pool.QueryRow(ctx, `SELECT kind, status, result->>'summary', error, result, progress FROM jobs
		WHERE id=$1 AND kind = ANY($2)`, id, kinds).Scan(&kind, &status, &summary, &jerr, &result, &progress)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return grObj{{"id", id}, {"kind", kind}, {"status", status}, {"summary", anSp(summary)}, {"error", anSp(jerr)},
		{"progress", jobLastLine(progress)}, {"result", anToGr(anJparse(result))}}, nil
}

// jobLastLine is the newest of a job's progress lines ({"lines": [...]}, as the Python runner writes them).
func jobLastLine(progress []byte) string {
	lines := anJlist(anJobj(anJparse(progress)).Get("lines"))
	if len(lines) == 0 {
		return ""
	}
	return nwStrOf(lines[len(lines)-1])
}

// anToGr turns decoded JSON (*anObj objects) into values the JSON writers print in order.
func anToGr(v any) any {
	switch x := v.(type) {
	case *anObj:
		o := make(grObj, 0, len(x.Keys))
		for _, k := range x.Keys {
			o = append(o, grKV{k, anToGr(x.Vals[k])})
		}
		return o
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = anToGr(e)
		}
		return out
	}
	return v
}

// newsFeedFind is the "Find the new feed" button of a feed whose address is gone: the site's home page is searched
// for its feed (news.FindFor); one found, the feed switches to it and its new items are queued for scoring.
func (s *Server) newsFeedFind(w http.ResponseWriter, r *http.Request, id int64) {
	ctx := r.Context()
	if f, err := s.newsFeedRow(ctx, id); err != nil {
		anServerErr(w, err)
		return
	} else if f == nil {
		nwBad(w, r, http.StatusNotFound, "no such feed")
		return
	}
	res, err := news.FindFor(ctx, s.Pool, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	cands := []any{}
	for _, c := range res.Candidates {
		cands = append(cands, c)
	}
	out := grObj{{"switched", res.Switched}, {"feed_id", res.FeedID}, {"url", res.URL}, {"new", int64(res.New)},
		{"candidates", cands}, {"message", res.Message}}
	if pid, err := s.newsQueueProcess(ctx, res.NewIDs, 1); err != nil {
		anServerErr(w, err)
		return
	} else if pid > 0 {
		out = append(out, grKV{"process_job", pid})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// newsFeedHistory is the feed's history, newest first: address changes and the times it was found gone or blocked.
func (s *Server) newsFeedHistory(w http.ResponseWriter, r *http.Request, id int64) {
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	if id > 1<<31-1 {
		nwBad(w, r, http.StatusNotFound, "no such feed")
		return
	}
	rows, err := s.Pool.Query(r.Context(), `SELECT at, kind, coalesce(old_url, ''), coalesce(new_url, ''), note,
		coalesce(detail, '') FROM rss_feed_events WHERE feed_id=$1 ORDER BY id DESC LIMIT 100`, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		var at time.Time
		var kind, oldURL, newURL, note, detail string
		if err := rows.Scan(&at, &kind, &oldURL, &newURL, &note, &detail); err != nil {
			anServerErr(w, err)
			return
		}
		out = append(out, grObj{{"at", at.UTC().Format(time.RFC3339)}, {"kind", kind}, {"old_url", oldURL},
			{"new_url", newURL}, {"note", note}, {"detail", detail}})
	}
	if err := rows.Err(); err != nil {
		anServerErr(w, err)
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"events", out}})
}
