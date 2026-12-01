package clijobs

// Jobs news.save and news.sightings (dixie/jobs_runner.py run_news_save and run_news_sightings): saving a news
// item's article into the library (rss.save_item, rag.ingest_target: a web page through trafilatura's port, a
// linked file downloaded and read like an import), and turning sighting items (classified by news.process) into
// library documents in "News reports" with their sightings extracted, placed and sky-checked
// (news_sightings.run with classify_first=False, process_item, _document, _twin, resolve_aggregator, place_rows,
// describe). Result JSON as Python's: the news page reads it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"dixie/internal/extract"
	"dixie/internal/fetcherr"
	"dixie/internal/jobs"
	"dixie/internal/news"
)

const (
	newsReports    = "News reports" // news_sightings.COLLECTION
	newsReportsAbt = "Sightings reported in news items the news reader found relevant: one document per article, with the " +
		"sightings extracted from it. Reports, not investigations."
	ragUA = "dixie-flatline/0.1 (personal research tool)"
)

var newsSourceClass = map[string]string{"new": "news report", "retelling": "news report (retelling)"}

// googleNewsBatch is where resolve_aggregator asks for the publisher's URL (tests point it elsewhere).
var googleNewsBatch = "https://news.google.com/_/DotsSplashUi/data/batchexecute"

// ── rag.ingest_target ──────────────────────────────────────────────────────────────────────────────────────

var downloadExt = map[string]string{"application/pdf": ".pdf", "video/mp4": ".mp4", "image/jpeg": ".jpg", "image/png": ".png",
	"audio/mpeg": ".mp3"}

// downloadIfFile is RAG._download_if_file: a URL that serves a file (PDF, video, image, Office...) is downloaded to
// <workspace>/downloads/web/; "" for a web page.
func (e *Env) downloadIfFile(ctx context.Context, u string, maxMB int) (string, error) {
	suffix := pySuffix(pyUnquote(urlPath(u)))
	client := &http.Client{Timeout: 60 * time.Second}
	ctype := ""
	if req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil); err == nil {
		req.Header.Set("User-Agent", ragUA)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode < 400 {
				ctype = PyLower(resp.Header.Get("Content-Type"))
			}
		}
	}
	isPage := strings.Contains(ctype, "html") || (ctype == "" && contains([]string{"", ".html", ".htm", ".php", ".asp", ".aspx"}, suffix))
	if isPage || (ctype == "" && !importSupported[suffix]) || strings.HasPrefix(ctype, "text/plain") {
		return "", nil
	}
	folder := filepath.Join(e.Workspace, "downloads", "web")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", err
	}
	name := pyBase(pyUnquote(urlPath(u)))
	if name == "" {
		name = "download"
	}
	name = safeName(name)
	if pySuffix(name) == "" && !strings.HasSuffix(name, ".") {
		ct, _, _ := strings.Cut(ctype, ";")
		name += downloadExt[ct]
	}
	target := uniquePath(folder, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", ragUA)
	resp, err := client.Do(req)
	if err != nil {
		return "", &PyError{"ConnectError", err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", httpStatusError(resp, fetcherr.Page)
	}
	if strings.Contains(PyLower(resp.Header.Get("Content-Type")), "html") {
		return "", nil
	}
	f, err := os.Create(target)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, int64(maxMB)<<20+1))
	f.Close()
	if err != nil {
		os.Remove(target)
		return "", &PyError{"ReadError", err.Error()}
	}
	if n > int64(maxMB)<<20 {
		os.Remove(target)
		return "", valueError("%s: larger than %d MB", u, maxMB)
	}
	return target, nil
}

// webFetchPublicOnly: web pages are fetched only from public addresses, as trafilatura.fetch_url's SSRF
// protection does (a feed's link can't reach the worker or another local service). Tests turn it off.
var webFetchPublicOnly = true

var nonGlobal = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"::/128", "::1/128", "::ffff:0:0/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16",
		"fc00::/7", "fe80::/10"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// isGlobalIP is ipaddress.ip_address(a).is_global, near enough.
func isGlobalIP(a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range nonGlobal {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// webPageClient fetches web pages for ingestTarget: redirects followed, every connection's peer checked.
func webPageClient() *http.Client {
	if !webFetchPublicOnly {
		return extract.HTTPClient
	}
	d := &net.Dialer{Timeout: 30 * time.Second, Control: func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		a, err := netip.ParseAddr(strings.SplitN(host, "%", 2)[0])
		if err != nil || !isGlobalIP(a) {
			return fmt.Errorf("SSRF protection: connection to non-public address blocked: %s", host)
		}
		return nil
	}}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = d.DialContext
	tr.Proxy = nil
	return &http.Client{Timeout: 30 * time.Second, Transport: tr}
}

// ingestTarget is RAG.ingest_target: one file path or URL into the library. (doc id, chunks, title); id 0 when
// nothing could be read.
func (e *Env) ingestTarget(ctx context.Context, target string, tags []string, createdBy string, collID *int64) (int64, int, string, error) {
	p := expandUser(target)
	isURL := strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://")
	if isURL {
		dl, err := e.downloadIfFile(ctx, target, 500)
		if err != nil {
			return 0, 0, "", err
		}
		if dl == "" { // an ordinary web page
			page, err := extract.FetchHTMLClient(ctx, webPageClient(), target)
			if err != nil || page == "" {
				return 0, 0, "", valueError("could not download %s", target)
			}
			src, err := extract.ReadWebHTML(target, page)
			if err != nil {
				return 0, 0, "", valueError("%s", err.Error())
			}
			id, n, err := e.ingestSource(ctx, src, "", tags, createdBy, collID)
			return id, n, src.Title, err
		}
		p = dl
	} else if !isFile(p) {
		return 0, 0, "", &PyError{"FileNotFoundError", fmt.Sprintf("[Errno 2] No such file or directory: %s", PyRepr(target))}
	}
	sha, err := extract.SHA256File(p)
	if err != nil {
		return 0, 0, "", err
	}
	var dupID int64
	var dupTitle string
	var dupColl *int64
	err = e.Pool.QueryRow(ctx, "SELECT id, title, collection_id FROM documents WHERE meta->>'sha256'=$1 LIMIT 1", sha).
		Scan(&dupID, &dupTitle, &dupColl)
	if err == nil {
		if len(tags) > 0 {
			var have []string
			if err := e.Pool.QueryRow(ctx, "SELECT tags FROM documents WHERE id=$1", dupID).Scan(&have); err == nil {
				if _, err := e.Pool.Exec(ctx, "UPDATE documents SET title=coalesce($2,title), tags=$3, updated_at=now() WHERE id=$1",
					dupID, nil, normalizeTags(append(normalizeTags(have), tags...))); err != nil {
					return 0, 0, "", err
				}
			}
		}
		if collID != nil && dupColl == nil {
			if _, err := e.Pool.Exec(ctx, "UPDATE documents SET collection_id=$2, updated_at=now() WHERE id = ANY($1::int[])",
				[]int64{dupID}, *collID); err != nil {
				return 0, 0, "", err
			}
		}
		return dupID, 0, dupTitle, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, "", err
	}
	media := defaultMedia()
	media.FramesDir = filepath.Join(e.Workspace, "media", sha[:16])
	src, err := e.readAny(ctx, p, media)
	if err != nil {
		return 0, 0, "", err
	}
	if src.Meta == nil {
		src.Meta = map[string]any{}
	}
	st, _ := os.Stat(p)
	src.Meta["sha256"] = sha
	src.Meta["original_path"] = p
	setLibraryPaths(src.Meta)
	src.Meta["file_name"] = filepath.Base(p)
	src.Meta["size"] = st.Size()
	src.Meta["imported_at"] = pyIsoNow()
	if isURL {
		src.URL = target
		src.Meta["downloaded_from"] = target
	}
	id, n, err := e.ingestSource(ctx, src, "file:"+sha, tags, createdBy, collID)
	return id, n, src.Title, err
}

// ── rss.save_item ──────────────────────────────────────────────────────────────────────────────────────────

// saveItem is rss.save_item: the item's article into the library (tag news plus the feed's folder).
func (e *Env) saveItem(ctx context.Context, itemID int64, collection, createdBy string) (int64, error) {
	var docID *int64
	var link, folder *string
	err := e.Pool.QueryRow(ctx, "SELECT i.document_id, i.link, f.folder FROM rss_items i JOIN rss_feeds f ON f.id=i.feed_id WHERE i.id=$1",
		itemID).Scan(&docID, &link, &folder)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, valueError("no news item %d", itemID)
	}
	if err != nil {
		return 0, err
	}
	if docID != nil && *docID != 0 {
		return *docID, nil
	}
	if strp(link) == "" {
		return 0, valueError("this item has no link to fetch")
	}
	tags := []string{"news"}
	if strp(folder) != "" {
		tags = append(tags, slugify(*folder, 40))
	}
	var collID *int64
	if collection != "" {
		c, err := e.ensureCollection(ctx, PyStrip(collection), "", "")
		if err != nil {
			return 0, err
		}
		collID = &c.ID
	}
	id, _, _, err := e.ingestTarget(ctx, *link, tags, createdBy, collID)
	if err != nil {
		return 0, err
	}
	if id == 0 {
		return 0, valueError("nothing could be read from %s", *link)
	}
	if _, err := e.Pool.Exec(ctx, "UPDATE rss_items SET document_id=$2, read=true WHERE id=$1", itemID, id); err != nil {
		return 0, err
	}
	return id, nil
}

// pyIntArg is int(v) for a job argument (an int, or a string of one).
func pyIntArg(v any) (int64, error) {
	if n, ok := jInt(v); ok {
		return int64(n), nil
	}
	if s, ok := v.(string); ok {
		if n, ok := pyInt(s); ok {
			return int64(n), nil
		}
	}
	if v == nil {
		return 0, &PyError{"TypeError", "int() argument must be a string, a bytes-like object or a real number, not 'NoneType'"}
	}
	return 0, valueError("invalid literal for int() with base 10: %s", jRepr(v))
}

// NewsSaveJob is the Go executor's handler for kind news.save (the news page's "Save to library").
func NewsSaveJob(s Setup) jobs.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		return NewsSave(context.WithoutCancel(ctx), s.env(), raw)
	}
}

// NewsSave is jobs_runner.run_news_save.
func NewsSave(ctx context.Context, env *Env, raw json.RawMessage) (map[string]any, error) {
	av, _ := pyLoads(string(raw))
	args, _ := av.(jdict)
	v, ok := args.get("item_id")
	if !ok {
		return nil, &PyError{"KeyError", "'item_id'"}
	}
	id, err := pyIntArg(v)
	if err != nil {
		return nil, err
	}
	coll := ""
	if pyTruthy(args.g("collection")) {
		coll = jStr(args.g("collection"))
	}
	doc, err := env.saveItem(ctx, id, coll, "you")
	if err != nil {
		return nil, err
	}
	return map[string]any{"summary": fmt.Sprintf("news item %d saved as library doc %d", id, doc), "item_id": id, "document_id": doc}, nil
}

// ── news_sightings ─────────────────────────────────────────────────────────────────────────────────────────

var nsTitleKeyRe = regexp.MustCompile(`[^a-z0-9]+`)

func isAggregator(link string) bool { return strings.Contains(link, "news.google.com/") }

// titleKey is news_sightings._title_key.
func titleKey(title string, aggregated bool) string {
	if aggregated && strings.Contains(title, " - ") {
		title = title[:strings.LastIndex(title, " - ")]
	}
	return nsTitleKeyRe.ReplaceAllString(PyLower(title), "")
}

// newsTwin is news_sightings._twin: the same article from one of our direct feeds.
func (e *Env) newsTwin(ctx context.Context, it map[string]any) (map[string]any, error) {
	key := titleKey(dbOr(it["title"]), true)
	if runeLen(key) < 20 {
		return nil, nil
	}
	rs, err := queryDicts(ctx, e.Pool, newsItemCols+"WHERE i.id <> $1 AND i.link NOT LIKE '%news.google.com/%' "+
		"AND lower(regexp_replace(i.title, '[^a-zA-Z0-9]+', '', 'g')) = $2 ORDER BY i.id LIMIT 1", asInt64(it["id"]), key)
	if err != nil || len(rs) == 0 {
		return nil, err
	}
	return rs[0], nil
}

var gnAttrRe = map[string]*regexp.Regexp{}

func init() {
	for _, k := range []string{"id", "ts", "sg"} {
		gnAttrRe[k] = regexp.MustCompile(`data-n-a-` + k + `="([^"]+)"`)
	}
}

// resolveAggregator is news_sightings.resolve_aggregator: the publisher's URL behind a Google News link, as the
// Google News page finds it (no cookies kept, redirects followed by hand); "" when Google doesn't answer.
func resolveAggregator(ctx context.Context, link string) (string, error) {
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	get := func(method, u, body string) (*http.Response, string, error) {
		req, err := http.NewRequestWithContext(ctx, method, u, strings.NewReader(body))
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("User-Agent", news.UA)
		if body != "" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		return resp, string(b), err
	}
	u := link
	var resp *http.Response
	var text string
	var err error
	for i := 0; i < 6; i++ {
		resp, text, err = get(http.MethodGet, u, "")
		if err != nil {
			return "", err
		}
		loc := resp.Header.Get("Location")
		if (resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 303 || resp.StatusCode == 307 || resp.StatusCode == 308) && loc != "" {
			base, _ := url.Parse(u)
			next, err := base.Parse(loc)
			if err != nil {
				return "", err
			}
			u = next.String()
			continue
		}
		break
	}
	if resp.StatusCode != 200 || !strings.Contains(u, "news.google.com") {
		return "", nil
	}
	vals := map[string]string{}
	for k, rx := range gnAttrRe {
		m := rx.FindStringSubmatch(text)
		if m == nil {
			return "", nil
		}
		vals[k] = m[1]
	}
	inner := fmt.Sprintf(`["garturlreq",[["X","X",["X","X"],null,null,1,1,"US:en",null,1,null,null,null,null,null,0,1],`+
		`"X","X",1,[1,1,1],1,1,null,0,0,null,0],"%s",%s,"%s"]`, vals["id"], vals["ts"], vals["sg"])
	innerJS, _ := json.Marshal(inner)
	payload := `[[["Fbv4je", ` + string(innerJS) + `]]]` // json.dumps' separators
	resp, text, err = get(http.MethodPost, googleNewsBatch, "f.req="+urlQuote(payload))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != 200 {
		return "", nil
	}
	_, rest, ok := strings.Cut(text, "\n\n")
	if !ok {
		return "", nil
	}
	var parts []any
	if json.Unmarshal([]byte(rest), &parts) != nil || len(parts) < 3 {
		return "", nil
	}
	first, _ := parts[0].([]any)
	if len(first) < 3 {
		return "", nil
	}
	s, _ := first[2].(string)
	var inside []any
	if json.Unmarshal([]byte(s), &inside) != nil || len(inside) < 2 {
		return "", nil
	}
	out, _ := inside[1].(string)
	if strings.HasPrefix(out, "http") && !strings.Contains(out, "news.google.com") {
		return out, nil
	}
	return "", nil
}

// newsDocument is news_sightings._document: (doc id, how the text was got).
func (e *Env) newsDocument(ctx context.Context, it map[string]any) (int64, string, error) {
	id := asInt64(it["id"])
	if isAggregator(dbOr(it["link"])) {
		twin, err := e.newsTwin(ctx, it)
		if err != nil {
			return 0, "", err
		}
		if twin != nil {
			doc, how, err := e.newsDocument(ctx, twin)
			if err != nil {
				return 0, "", err
			}
			ft := dbOr(twin["feed_title"])
			if ft == "" {
				ft = "direct feed"
			}
			return doc, how + " via " + ft, nil
		}
		real := dbOr(it["resolved_link"])
		if real == "" {
			real, _ = resolveAggregator(ctx, dbOr(it["link"]))
			if real != "" {
				if _, err := e.Pool.Exec(ctx, "UPDATE rss_items SET resolved_link=$2 WHERE id=$1", id, real); err != nil {
					return 0, "", err
				}
			}
		}
		if real != "" { // the publisher's page; if it refuses us, fall through to the feed's text
			coll, err := e.ensureCollection(ctx, newsReports, "records", "")
			if err != nil {
				return 0, "", err
			}
			doc, _, _, err := e.ingestTarget(ctx, real, []string{"news"}, "news sightings", &coll.ID)
			if err != nil {
				doc = 0
			}
			if doc != 0 {
				if _, err := e.Pool.Exec(ctx, "UPDATE rss_items SET document_id=$2 WHERE id=$1", id, doc); err != nil {
					return 0, "", err
				}
				return doc, "article (publisher link behind Google News)", nil
			}
		}
	}
	coll, err := e.ensureCollectionDesc(ctx, newsReports, "records", newsReportsAbt, "")
	if err != nil {
		return 0, "", err
	}
	if d := asInt64(it["document_id"]); d != 0 {
		var one int
		err := e.Pool.QueryRow(ctx, "SELECT 1 FROM documents WHERE id=$1", d).Scan(&one)
		if err == nil {
			if _, err := e.Pool.Exec(ctx, "UPDATE documents SET collection_id=$2 WHERE id=$1 AND collection_id IS NULL", d, coll.ID); err != nil {
				return 0, "", err
			}
			return d, "article", nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return 0, "", err
		}
		// the saved copy was deleted from the library: forget it and fetch again
		if _, err := e.Pool.Exec(ctx, "UPDATE rss_items SET document_id=NULL WHERE id=$1", id); err != nil {
			return 0, "", err
		}
	}
	if doc, err := e.saveItem(ctx, id, newsReports, "news sightings"); err == nil {
		return doc, "article", nil
	}
	// blocked, paywalled or gone: keep to what the feed itself carried
	body := dbOr(it["content"])
	if body == "" {
		body = dbOr(it["summary"])
	}
	text := news.ToText(body)
	if PyStrip(text) == "" {
		return 0, "", valueError("the article could not be fetched and the feed carried no text")
	}
	published := "undated"
	if s := dbOr(it["published"]); s != "" {
		published = Trunc(s, 10)
	}
	full := fmt.Sprintf("%s\n%s · %s\n%s\n(text as carried by the feed; the article itself could not be fetched)\n\n%s",
		dbOr(it["title"]), dbOr(it["feed_title"]), published, dbOr(it["link"]), text)
	src := &extract.Source{Title: dbOr(it["title"]), Kind: "text", Pages: []extract.Page{{Label: "1", Text: PyStrip(full)}}}
	doc, _, err := e.ingestSource(ctx, src, fmt.Sprintf("rss-item://%d", id), []string{"news", "feed-text"}, "news sightings", nil)
	if err != nil {
		return 0, "", err
	}
	var link any
	if l, ok := it["link"]; ok && l != nil {
		link = l
	}
	var docArg any
	if doc != 0 {
		docArg = doc
	}
	if _, err := e.Pool.Exec(ctx, "UPDATE documents SET collection_id=$2, url=$3 WHERE id=$1", docArg, coll.ID, link); err != nil {
		return 0, "", err
	}
	if _, err := e.Pool.Exec(ctx, "UPDATE rss_items SET document_id=$2 WHERE id=$1", id, docArg); err != nil {
		return 0, "", err
	}
	return doc, "feed text", nil
}

func isDeadlock(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "40P01"
}

// processNewsItem is news_sightings.process_item: the item as a document, its sightings extracted.
func (e *Env) processNewsItem(ctx context.Context, it map[string]any, model string) jdict {
	id := asInt64(it["id"])
	now := time.Now().UTC()
	var doc int64
	var how string
	var rows int
	err := func() error {
		var err error
		if doc, how, err = e.newsDocument(ctx, it); err != nil {
			return err
		}
		if doc == 0 { // Python would pass None on and fail looking up its pages
			return &PyError{"TypeError", "the document has no id"}
		}
		var errs []string
		for attempt := 0; attempt < 2; attempt++ { // another job writing at the same moment can deadlock us once
			rows, _, errs, err = e.extractDocument(ctx, doc, model, "", nil, nil)
			if err == nil || attempt > 0 || !isDeadlock(err) {
				break
			}
		}
		if err != nil {
			return err
		}
		if len(errs) > 0 && rows == 0 {
			return &PyError{"RuntimeError", Trunc(strings.Join(errs, "; "), 300)}
		}
		return nil
	}()
	if err != nil {
		msg := pyExcText(err)
		e.Pool.Exec(ctx, "UPDATE rss_items SET sightings_at=$2, sightings_error=$3, sightings_rows=0 WHERE id=$1", id, now, Trunc(msg, 400))
		return jdict{{"item", id}, {"rows", 0}, {"error", msg}}
	}
	kind := dbOr(it["sighting_kind"])
	if kind == "" {
		kind = "new"
	}
	class, ok := newsSourceClass[kind]
	if !ok {
		class = "news report"
	}
	e.Pool.Exec(ctx, "UPDATE sightings SET source_class=$2 WHERE document_id=$1", doc, class)
	e.Pool.Exec(ctx, "UPDATE rss_items SET sightings_doc=$2, sightings_rows=$3, sightings_text=$4, sightings_at=$5, "+
		"sightings_error=NULL WHERE id=$1", id, doc, rows, how, now)
	found, _ := queryDicts(ctx, e.Pool, "SELECT id, date, location, country, summary FROM sightings WHERE document_id=$1 ORDER BY id", doc)
	list := make([]any, len(found))
	for i, f := range found {
		list[i] = jdict{{"id", f["id"]}, {"date", f["date"]}, {"location", f["location"]}, {"country", f["country"]},
			{"summary", f["summary"]}}
	}
	return jdict{{"item", id}, {"title", it["title"]}, {"doc", doc}, {"rows", rows}, {"text", how}, {"sightings", list}}
}

// placeNewsRows is news_sightings.place_rows: geocode and sky-check the collection's new rows, place them in
// the report families.
func (e *Env) placeNewsRows(ctx context.Context) jdict {
	q := e.quiet(nil)
	coll := newsReports
	out := jdict{}
	fail := func(err error) jdict {
		return append(out, jkv{"error", pyExcText(err)})
	}
	geo, err := geocodeSightings(ctx, q, coll, false)
	if err != nil {
		return fail(err)
	}
	out = append(out, jkv{"geocode", geo})
	if !e.NoSky { // an area without the sky module (the Bestiary) has no sky checks
		sky, err := runSkyChecks(ctx, q, &coll, false)
		if err != nil {
			return fail(err)
		}
		out = append(out, jkv{"sky", sky})
		cx, _, err := runContext(ctx, q, []string{"fireball", "balloon", "weather"}, false, &coll)
		if err != nil {
			return fail(err)
		}
		out = append(out, jkv{"context", cx["done"]})
	}
	if e.NoUAPStats { // nor report families without the uap-stats module
		return out
	}
	n, msg := e.placeFamilies(ctx)
	if n == nil {
		return fail(&PyError{"RuntimeError", msg})
	}
	return append(out, jkv{"families", *n})
}

// runNewsSightings is news_sightings.run(repo, rag, limit=limit, classify_first=False).
func (e *Env) runNewsSightings(ctx context.Context, limit int) (jdict, error) {
	todo, err := queryDicts(ctx, e.Pool, newsItemCols+"WHERE i.relevance >= $1 AND i.sighting_kind IN ('new','retelling') "+
		"AND i.sightings_at IS NULL ORDER BY i.published NULLS LAST, i.id", 2)
	if err != nil {
		return nil, err
	}
	waiting := len(todo)
	if limit > 0 && len(todo) > limit {
		todo = todo[:limit]
	}
	if len(todo) > 0 {
		if p := e.modelProblem(ctx, "small"); p != "" {
			// each item would be saved and then marked done with an error: leave them all waiting instead
			return jdict{{"classified", 0}, {"processed", 0}, {"rows", 0}, {"queued", waiting}, {"results", []any{}},
				{"placed", nil}, {"skipped", "news sightings skipped: " + noModelNote}}, nil
		}
	}
	results := []any{}
	newRows := 0
	for _, it := range todo {
		r := e.processNewsItem(ctx, it, "small")
		results = append(results, r)
		n, _ := r.g("rows").(int)
		newRows += n
	}
	var placed any
	if newRows > 0 {
		placed = e.placeNewsRows(ctx)
	}
	return jdict{{"classified", 0}, {"processed", len(results)}, {"rows", newRows}, {"queued", max(0, waiting-len(todo))},
		{"results", results}, {"placed", placed}}, nil
}

// describeNewsSightings is news_sightings.describe: one short line per new sighting.
func describeNewsSightings(res jdict, limit int) string {
	var lines []string
	results, _ := res.g("results").([]any)
	for _, rv := range results {
		r, _ := rv.(jdict)
		ss, _ := r.g("sightings").([]any)
		for i, sv := range ss {
			if i == 3 {
				break
			}
			s, _ := sv.(jdict)
			var where []string
			for _, k := range []string{"location", "country"} {
				if v := dbOr(s.g(k)); v != "" {
					where = append(where, v)
				}
			}
			w := strings.Join(where, ", ")
			if w == "" {
				w = "place not given"
			}
			date := dbOr(s.g("date"))
			if date == "" {
				date = "undated"
			}
			lines = append(lines, fmt.Sprintf("- %s · %s · %s (sighting %s, from “%s”)", date, w, Trunc(dbOr(s.g("summary")), 90),
				pyStr(s.g("id")), Trunc(dbOr(r.g("title")), 60)))
		}
	}
	more := len(lines) - limit
	out := strings.Join(lines[:min(limit, len(lines))], "\n")
	if more > 0 {
		out += fmt.Sprintf("\n- … and %d more", more)
	}
	return out
}

// NewsSightingsJob is the Go executor's handler for kind news.sightings (queued by news.process).
func NewsSightingsJob(s Setup) jobs.Handler {
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		return NewsSightings(context.WithoutCancel(ctx), s.env(), raw)
	}
}

// NewsSightings is jobs_runner.run_news_sightings: save the new items of feeds with an auto-collection, then turn
// up to `limit` sighting items into documents with their sightings.
func NewsSightings(ctx context.Context, env *Env, raw json.RawMessage) (map[string]any, error) {
	av, _ := pyLoads(string(raw))
	args, _ := av.(jdict)
	saved := 0
	errs := []any{}
	autos, _ := args.g("auto").([]any)
	for _, av := range autos {
		a, _ := av.(jdict)
		ids, _ := a.g("ids").([]any)
		for _, iv := range ids {
			err := func() error {
				id, err := pyIntArg(iv)
				if err != nil {
					return err
				}
				cv, ok := a.get("collection")
				if !ok {
					return &PyError{"KeyError", "'collection'"}
				}
				coll := ""
				if pyTruthy(cv) {
					coll = jStr(cv)
				}
				_, err = env.saveItem(ctx, id, coll, "you")
				return err
			}()
			if err != nil {
				feed := "?"
				if v, ok := a.get("feed"); ok {
					feed = jStr(v)
				}
				errs = append(errs, []any{feed, fmt.Sprintf("could not save item %s: %s", jStr(iv), pyExcText(err))})
				continue
			}
			saved++
		}
	}
	out := jdict{{"saved", saved}, {"errors", errs}}
	var sg jdict
	sgErr := ""
	var setting *string
	env.Pool.QueryRow(ctx, "SELECT value FROM settings WHERE key=$1", newsSightingKey).Scan(&setting)
	if !pyTruthy(args.g("_no_sightings")) && !env.NoSightings && (setting == nil || *setting != "off") {
		limit := newsPerRefresh
		if v := args.g("limit"); pyTruthy(v) {
			n, err := pyIntArg(v)
			if err != nil {
				sgErr = pyExcText(err)
			}
			limit = int(n)
		}
		if sgErr == "" {
			var err error
			if sg, err = env.runNewsSightings(ctx, limit); err != nil {
				sgErr = pyExcText(err)
			} else {
				out = append(out, jkv{"sightings", sg})
			}
		}
	}
	if sgErr != "" {
		out = append(out, jkv{"sightings_error", sgErr})
	}
	var parts []string
	if saved > 0 {
		parts = append(parts, fmt.Sprintf("news: %d saved to the library", saved))
	}
	rows, _ := sg.g("rows").(int)
	processed, _ := sg.g("processed").(int)
	p := fmt.Sprintf("%d new sighting(s) from %d item(s)", rows, processed)
	if q, _ := sg.g("queued").(int); q > 0 {
		p += fmt.Sprintf(" (%d item(s) queued)", q)
	}
	parts = append(parts, p)
	if sk, _ := sg.g("skipped").(string); sk != "" {
		parts = append(parts, sk)
	}
	if sgErr != "" {
		parts = append(parts, "sightings from news failed: "+Trunc(sgErr, 80))
	}
	if len(errs) > 0 {
		var es []string
		for i, ev := range errs {
			if i == 5 {
				break
			}
			e := ev.([]any)
			es = append(es, e[0].(string)+": "+Trunc(e[1].(string), 80))
		}
		parts = append(parts, fmt.Sprintf("%d failed: ", len(errs))+strings.Join(es, "; "))
	}
	res := map[string]any{"summary": "news sightings: " + strings.Join(parts, "; ")}
	if rows > 0 {
		res["sightings"] = describeNewsSightings(sg, 10)
	}
	res["raw"] = jsonRound(out)
	return res, nil
}
