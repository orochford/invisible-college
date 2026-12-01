package clijobs

// The news commands that fetch or ask a model, as the shell and the agents' tools run them (dixie/rss.py,
// news_intel.py, news_sightings.py): `news add` (rss.subscribe), `news refresh` (rss.refresh: fetch, save the
// auto-collection items, score/link/watch-match the new items, then a few sighting checks), `news save`,
// `news import-opml`, `news score` and `news sightings`. The scheduled pipeline (jobs news.fetch, news.process,
// news.sightings) is the same work split over jobs; these run it inline, as Python's shell does.

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"dixie/internal/news"
)

// newsTriage is news_intel.process_items(ids): score, link and watch-match these items. A scoring failure is
// reported (as Python's progress line) and the links and watchlist still run.
func (e *Env) newsTriage(ctx context.Context, ids []int64, say bool) (scored, linked int, hits []watchHit, err error) {
	if len(ids) == 0 {
		return 0, 0, nil, nil
	}
	items, err := queryDicts(ctx, e.Pool, "SELECT i.id, i.title, i.summary, i.content, i.link, f.title AS feed_title "+
		"FROM rss_items i JOIN rss_feeds f ON f.id=i.feed_id WHERE i.id = ANY($1::int[]) ORDER BY i.id", ids)
	if err != nil {
		return 0, 0, nil, err
	}
	scored, _, serr := scoreItems(ctx, e, items)
	if serr != nil {
		scored = 0
		if say {
			e.Say("news scoring failed: " + pyExc(serr))
		}
	}
	if linked, err = linkItems(ctx, e, items); err != nil {
		return 0, 0, nil, err
	}
	hits, err = matchWatch(ctx, e.Pool, items)
	return scored, linked, hits, err
}

func hitsList(hits []watchHit) []any {
	out := make([]any, len(hits))
	for i, h := range hits {
		out[i] = h
	}
	return out
}

// newsSubscribe is rss.subscribe: the feed (or the feed a page advertises) stored with its current items, which
// are triaged. Returns the feed's row plus new_ids, new and (triaged) triage.
func (e *Env) newsSubscribe(ctx context.Context, url, folder string, title *string, every int, auto *string, triage bool) (map[string]any, error) {
	p, err := news.Discover(ctx, url)
	if err != nil {
		return nil, err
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
	var site any
	if p.Link != "" {
		site = p.Link
	}
	rows, err := queryDicts(ctx, e.Pool, "INSERT INTO rss_feeds(url,title,site,folder,every_minutes,auto_collection) VALUES($1,$2,$3,$4,$5,$6) "+
		"ON CONFLICT(url) DO UPDATE SET title=EXCLUDED.title, folder=EXCLUDED.folder, "+
		"every_minutes=EXCLUDED.every_minutes, auto_collection=EXCLUDED.auto_collection, enabled=true "+
		"RETURNING *", p.URL, Trunc(name, 300), site, PyStrip(folder), max(5, every), auto)
	if err != nil {
		return nil, err
	}
	feed := rows[0]
	id := asInt64(feed["id"])
	ids, err := news.Store(ctx, e.Pool, id, p.Items)
	if err != nil {
		return nil, err
	}
	newIDs := make([]any, len(ids))
	for i, x := range ids {
		newIDs[i] = x
	}
	feed["new_ids"] = newIDs
	if _, err := e.Pool.Exec(ctx, "UPDATE rss_feeds SET last_checked=now(), last_new=$2, last_error=NULL, last_error_detail=NULL, status='' WHERE id=$1", id, len(ids)); err != nil {
		return nil, err
	}
	feed["new"] = len(ids)
	if triage && len(ids) > 0 {
		scored, linked, hits, err := e.newsTriage(ctx, ids, false)
		if err != nil {
			return nil, err
		}
		feed["triage"] = map[string]any{"scored": scored, "linked": linked, "hits": hitsList(hits)}
	}
	return feed, nil
}

// NewsSubscribe is the news_subscribe tool's subscribe (triaged, no auto-collection).
func NewsSubscribe(ctx context.Context, env *Env, url, folder string, every int) (id int64, title, feedURL string, n int, err error) {
	f, err := env.newsSubscribe(ctx, url, folder, nil, every, nil, true)
	if err != nil {
		return 0, "", "", 0, err
	}
	return asInt64(f["id"]), pyStr(f["title"]), pyStr(f["url"]), asInt(f["new"]), nil
}

// newsRefresh is rss.refresh(repo, rag, feed_ids, only_due): the feeds fetched (Go's news.Refresh), each feed's
// new items saved to its auto-collection, the new items triaged, then up to news_sightings.PER_REFRESH sighting
// items processed; the summary line is said last.
func (e *Env) newsRefresh(ctx context.Context, ids []int64, onlyDue bool) (jdict, error) {
	res, err := news.Refresh(ctx, e.Pool, ids, onlyDue, 6)
	if err != nil {
		return nil, err
	}
	if res.Skipped {
		e.Say("another news refresh is running; skipped")
		return jdict{{"feeds", 0}, {"new", 0}, {"errors", []any{}}, {"skipped", true}}, nil
	}
	saved := 0
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for _, r := range res.Results {
		if r.New == 0 || r.Auto == nil || *r.Auto == "" {
			continue
		}
		wg.Add(1)
		go func(r news.FeedResult) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			rs, err := e.Pool.Query(ctx, "SELECT id FROM rss_items WHERE feed_id=$1 AND document_id IS NULL ORDER BY id DESC LIMIT $2",
				r.FeedID, r.New)
			if err != nil {
				return
			}
			var todo []int64
			for rs.Next() {
				var id int64
				rs.Scan(&id)
				todo = append(todo, id)
			}
			rs.Close()
			for _, id := range todo {
				if _, err := e.saveItem(ctx, id, *r.Auto, "you"); err != nil {
					e.Sayf("[%s] could not save item %d: %s", r.Feed, id, pyExcText(err))
					continue
				}
				mu.Lock()
				saved++
				mu.Unlock()
			}
		}(r)
	}
	wg.Wait()
	errs := make([]any, len(res.Errors))
	for i, x := range res.Errors {
		errs[i] = []any{x[0], x[1]}
	}
	byFeed := jdict{}
	for _, r := range res.Results { // in the feeds' order (list_feeds), as Python's dict is built
		if r.New > 0 {
			byFeed = append(byFeed, jkv{r.Feed, r.New})
		}
	}
	out := jdict{{"feeds", res.Feeds}, {"new", res.New}, {"saved", saved}, {"errors", errs}, {"by_feed", byFeed}, {"hits", []any{}}}
	var newIDs []int64
	for _, r := range res.Results {
		newIDs = append(newIDs, r.NewIDs...)
	}
	set := func(k string, v any) {
		for i := range out {
			if out[i].K == k {
				out[i].V = v
				return
			}
		}
		out = append(out, jkv{k, v})
	}
	if len(newIDs) > 0 {
		scored, linked, hits, err := e.newsTriage(ctx, newIDs, true)
		if err != nil {
			return nil, err
		}
		set("scored", scored)
		set("linked", linked)
		set("hits", hitsList(hits))
	}
	if on, err := e.newsSightingsOn(ctx); err == nil && on {
		sg, err := e.newsSightingsRun(ctx, nil, newsPerRefresh, false, true)
		if err != nil {
			set("sightings_error", pyExcText(err))
		} else {
			set("sightings", sg)
		}
	} else if err != nil {
		set("sightings_error", pyExcText(err))
	}
	e.Say(describeNewsRefresh(out))
	return out, nil
}

// newsSightingsOn is news_sightings.enabled (and the research area has the sightings module).
func (e *Env) newsSightingsOn(ctx context.Context) (bool, error) {
	if e.NoSightings {
		return false, nil
	}
	return getSetting(ctx, e, newsSightingKey, "on") != "off", nil
}

// describeNewsRefresh is rss.describe_refresh.
func describeNewsRefresh(res jdict) string {
	if jTruthy(res.g("skipped")) {
		return "another news refresh is running"
	}
	s := fmt.Sprintf("news: %s feed(s) checked, %s new item(s)", jStr(res.g("feeds")), jStr(res.g("new")))
	if jTruthy(res.g("saved")) {
		s += fmt.Sprintf(", %s saved to the library", jStr(res.g("saved")))
	}
	if bf, _ := res.g("by_feed").(jdict); len(bf) > 0 {
		bf = sortedByCountDesc(bf)
		if len(bf) > 8 {
			bf = bf[:8]
		}
		parts := make([]string, len(bf))
		for i, kv := range bf {
			parts[i] = kv.K + " " + jStr(kv.V)
		}
		s += " (" + strings.Join(parts, ", ") + ")"
	}
	if v, ok := res.get("scored"); ok && v != nil && jTruthy(res.g("new")) {
		s += fmt.Sprintf("; %s scored, %s entity link(s)", jStr(v), jStr(res.g("linked")))
	}
	if h, _ := res.g("hits").([]any); len(h) > 0 {
		s += fmt.Sprintf("; %d watchlist match(es)", len(h))
	}
	sg, _ := res.g("sightings").(jdict)
	if jTruthy(sg.g("rows")) {
		s += fmt.Sprintf("; %s new sighting(s) from %s item(s)", jStr(sg.g("rows")), jStr(sg.g("processed")))
	}
	if jTruthy(sg.g("queued")) {
		s += fmt.Sprintf(" (%s item(s) queued)", jStr(sg.g("queued")))
	}
	if se := jStr(res.g("sightings_error")); jTruthy(res.g("sightings_error")) {
		s += "; sightings from news failed: " + Trunc(se, 80)
	}
	if errs, _ := res.g("errors").([]any); len(errs) > 0 {
		var parts []string
		for i, x := range errs {
			if i == 5 {
				break
			}
			p := x.([]any)
			parts = append(parts, jStr(p[0])+": "+Trunc(jStr(p[1]), 80))
		}
		s += fmt.Sprintf("; %d failed: ", len(errs)) + strings.Join(parts, "; ")
	}
	return s
}

// NewsRefresh is the news_refresh tool: rss.describe_refresh(rss.refresh(...)) for one feed or all enabled.
func NewsRefresh(ctx context.Context, env *Env, feedIDs []int64) (string, error) {
	q := *env
	q.say = nil
	res, err := q.newsRefresh(ctx, feedIDs, false)
	if err != nil {
		return "", err
	}
	return describeNewsRefresh(res), nil
}

// newsSightingsRun is news_sightings.run: classify the relevant items not asked yet (classifyFirst), then
// process up to limit (0 = all) sighting items not done yet, oldest first; with ids only those items, with
// redo again. Progress lines as Python's.
func (e *Env) newsSightingsRun(ctx context.Context, ids []int64, limit int, redo, classifyFirst bool) (jdict, error) {
	where := "i.relevance >= $1"
	args := []any{2}
	if len(ids) > 0 {
		where += " AND i.id = ANY($2::int[])"
		args = append(args, ids)
	}
	asked := 0
	if classifyFirst {
		extra := ""
		if redo && len(ids) > 0 {
			extra = " OR true"
		}
		ask, err := queryDicts(ctx, e.Pool, newsItemCols+"WHERE "+where+" AND (i.sighting_kind IS NULL"+extra+") "+
			"ORDER BY i.published NULLS LAST, i.id", args...)
		if err != nil {
			return nil, err
		}
		if len(ask) > 0 {
			n, err := classifyItems(ctx, e, ask)
			if err != nil {
				return nil, err
			}
			e.Sayf("news sightings: %d of %d relevant item(s) classified", n, len(ask))
		}
		asked = len(ask)
	}
	done := " AND i.sightings_at IS NULL"
	if redo {
		done = ""
	}
	todo, err := queryDicts(ctx, e.Pool, newsItemCols+"WHERE "+where+" AND i.sighting_kind IN ('new','retelling')"+done+
		" ORDER BY i.published NULLS LAST, i.id", args...)
	if err != nil {
		return nil, err
	}
	waiting := len(todo)
	if limit > 0 && len(todo) > limit {
		todo = todo[:limit]
	}
	results := []any{}
	newRows := 0
	for k, it := range todo {
		r := e.processNewsItem(ctx, it, "small")
		results = append(results, r)
		n, _ := r.g("rows").(int)
		newRows += n
		line := fmt.Sprintf("  [%d/%d] %s: ", k+1, len(todo), Trunc(pyStr(it["title"]), 70))
		if jTruthy(r.g("error")) {
			line += "failed: " + Trunc(jStr(r.g("error")), 120)
		} else {
			line += fmt.Sprintf("%d sighting(s) (%s)", n, jStr(r.g("text")))
		}
		e.Say(line)
	}
	var placed any
	if newRows > 0 {
		p := e.placeNewsRows(ctx)
		if err := p.g("error"); err != nil {
			e.Sayf("news sightings: placing the new rows failed: %s", jStr(err))
		}
		placed = p
	}
	return jdict{{"classified", asked}, {"processed", len(results)}, {"rows", newRows}, {"queued", max(0, waiting-len(todo))},
		{"results", results}, {"placed", placed}}, nil
}

// opmlEntry is one outline of read_opml.
type opmlEntry struct {
	URL    string
	Title  *string
	Folder string
}

type opmlOutline struct {
	XMLURL   string        `xml:"xmlUrl,attr"`
	XMLURL2  string        `xml:"xmlurl,attr"`
	Title    string        `xml:"title,attr"`
	Text     string        `xml:"text,attr"`
	Outlines []opmlOutline `xml:"outline"`
}

// readOPML is rss.read_opml: outlines with a feed URL, nested outlines as folders.
func readOPML(text string) ([]opmlEntry, error) {
	var doc struct {
		XMLName xml.Name
		Body    *struct {
			Outlines []opmlOutline `xml:"outline"`
		} `xml:"body"`
		Outlines []opmlOutline `xml:"outline"`
	}
	if err := xml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, &PyError{"ParseError", err.Error()}
	}
	var out []opmlEntry
	var walk func(os []opmlOutline, folder string)
	walk = func(os []opmlOutline, folder string) {
		for _, o := range os {
			u := o.XMLURL
			if u == "" {
				u = o.XMLURL2
			}
			title := o.Title
			if title == "" {
				title = o.Text
			}
			if u != "" {
				e := opmlEntry{URL: u, Folder: folder}
				if title != "" {
					e.Title = &title
				}
				out = append(out, e)
			} else {
				f := folder
				if title != "" {
					f = title
				}
				walk(o.Outlines, f)
			}
		}
	}
	if doc.Body != nil {
		walk(doc.Body.Outlines, "")
	} else {
		walk(doc.Outlines, "")
	}
	return out, nil
}

// newsImportOPML is rss.import_opml: every outline subscribed (and triaged); failures listed.
func (e *Env) newsImportOPML(ctx context.Context, path string) (jdict, error) {
	b, err := os.ReadFile(expandUser(path))
	if err != nil {
		return nil, &PyError{"FileNotFoundError", fmt.Sprintf("[Errno 2] No such file or directory: %s", PyRepr(expandUser(path)))}
	}
	entries, err := readOPML(strings.ToValidUTF8(string(b), "�"))
	if err != nil {
		return nil, err
	}
	ok := 0
	failed := []any{}
	for _, en := range entries {
		if _, err := e.newsSubscribe(ctx, en.URL, en.Folder, en.Title, 60, nil, true); err != nil {
			failed = append(failed, []any{en.URL, Trunc(newsExc(err), 120)})
		} else {
			ok++
		}
		if (ok+len(failed))%10 == 0 {
			e.Sayf("OPML: %d/%d", ok+len(failed), len(entries))
		}
	}
	return jdict{{"subscribed", ok}, {"failed", failed}, {"total", len(entries)}}, nil
}

// newsExc is the text of a feed reader error. news.Discover words its errors for the person (fetcherr: "Nothing
// found at this address."); those are shown as they are, without an exception name in front.
func newsExc(err error) string {
	var pe *PyError
	if errors.As(err, &pe) {
		return pe.Error()
	}
	if s := fetchErrText(err); s != "" {
		return s
	}
	return err.Error()
}

// newsBackfill is news_intel.backfill: every item not scored yet (or all with redo) scored and linked, 200 at a
// time.
func (e *Env) newsBackfill(ctx context.Context, redo bool) (jdict, error) {
	q := "SELECT id FROM rss_items WHERE relevance IS NULL ORDER BY id"
	if redo {
		q = "SELECT id FROM rss_items ORDER BY id"
	}
	rs, err := e.Pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rs.Next() {
		var id int64
		rs.Scan(&id)
		ids = append(ids, id)
	}
	rs.Close()
	e.Sayf("scoring and linking %d item(s)…", len(ids))
	scored, linked := 0, 0
	hits := []any{}
	for i := 0; i < len(ids); i += 200 {
		s, l, h, err := e.newsTriage(ctx, ids[i:min(len(ids), i+200)], true)
		if err != nil {
			return nil, err
		}
		scored += s
		linked += l
		hits = append(hits, hitsList(h)...)
	}
	return jdict{{"scored", scored}, {"linked", linked}, {"hits", hits}}, nil
}

// runNewsModel runs the news actions ported here: add, refresh, save, import-opml, score, sightings (not on/off).
func runNewsModel(ctx context.Context, env *Env, a Args, act string, args []string) (any, error) {
	need := func(n int, usage string) error {
		if len(args) != n {
			return valueError("usage: news %s", usage)
		}
		return nil
	}
	switch act {
	case "add":
		if err := need(1, "add URL [--folder F] [--every MIN] [--auto COLLECTION]"); err != nil {
			return nil, err
		}
		var auto *string
		if a.Has("auto") {
			s := a.Str("auto")
			auto = &s
		}
		f, err := env.newsSubscribe(ctx, args[0], a.Str("folder"), nil, a.Int("every"), auto, true)
		if err != nil {
			if s := fetchErrText(err); s != "" { // already plain words
				return nil, err
			}
			return nil, &PyError{newsExcType(err), newsExcMsg(err)}
		}
		env.Sayf("subscribed [%d] %s (%s): %d item(s)", asInt(f["id"]), pyStr(f["title"]), pyStr(f["url"]), asInt(f["new"]))
		return asInt(f["id"]), nil
	case "refresh":
		var ids []int64
		for _, x := range args {
			f, err := findRSSFeed(ctx, env, x)
			if err != nil {
				return nil, err
			}
			if f == nil {
				return nil, valueError("no feed %s", x)
			}
			ids = append(ids, f.ID)
		}
		return env.newsRefresh(ctx, ids, a.Bool("due"))
	case "save":
		if err := need(1, "save ITEM_ID [-c COLLECTION]"); err != nil {
			return nil, err
		}
		id, ok := pyInt(args[0])
		if !ok {
			return nil, valueError("invalid literal for int() with base 10: %s", PyRepr(args[0]))
		}
		doc, err := env.saveItem(ctx, int64(id), a.Str("collection"), "you")
		if err != nil {
			return nil, err
		}
		env.Sayf("item %s saved as library doc %d", args[0], doc)
		return doc, nil
	case "import-opml":
		if err := need(1, "import-opml FILE"); err != nil {
			return nil, err
		}
		res, err := env.newsImportOPML(ctx, args[0])
		if err != nil {
			return nil, err
		}
		line := fmt.Sprintf("OPML: %s of %s subscribed", jStr(res.g("subscribed")), jStr(res.g("total")))
		failed, _ := res.g("failed").([]any)
		for i, f := range failed {
			if i == 20 {
				break
			}
			p := f.([]any)
			line += fmt.Sprintf("\n- failed %s: %s", jStr(p[0]), jStr(p[1]))
		}
		env.Say(line)
		return res, nil
	case "score":
		if len(args) > 0 && args[0] == "links" {
			n, err := relinkAllNews(ctx, env)
			if err != nil {
				return nil, err
			}
			env.Sayf("%d entity link(s) rebuilt", n)
			return n, nil
		}
		res, err := env.newsBackfill(ctx, a.Bool("redo"))
		if err != nil {
			return nil, err
		}
		h, _ := res.g("hits").([]any)
		env.Sayf("%s item(s) scored, %s entity link(s), %d new watchlist match(es)", jStr(res.g("scored")), jStr(res.g("linked")), len(h))
		return res, nil
	}
	// sightings [IDS] [--backfill] [--redo] [--limit N]
	var ids []int64
	for _, x := range args {
		if pyIsDigit(x) {
			n, _ := pyInt(x)
			ids = append(ids, int64(n))
		}
	}
	limit := a.Int("limit")
	if a.Bool("backfill") {
		limit = 0
	}
	res, err := env.newsSightingsRun(ctx, ids, limit, a.Bool("redo"), true)
	if err != nil {
		return nil, err
	}
	line := fmt.Sprintf("news sightings: %s item(s) classified, %s processed, %s sighting(s) extracted", jStr(res.g("classified")),
		jStr(res.g("processed")), jStr(res.g("rows")))
	if jTruthy(res.g("queued")) {
		line += fmt.Sprintf(", %s still queued", jStr(res.g("queued")))
	}
	env.Say(line)
	if jTruthy(res.g("rows")) {
		env.Say(describeNewsSightings(res, 30))
	}
	return res, nil
}

// newsExcType/newsExcMsg split newsExc into the exception's name and message.
func newsExcType(err error) string { t, _, _ := strings.Cut(newsExc(err), ": "); return t }
func newsExcMsg(err error) string  { _, m, _ := strings.Cut(newsExc(err), ": "); return m }

var _ = sort.Strings
