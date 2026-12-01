package news

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/fetcherr"
)

// LockKey matches rss.LOCK_KEY: one news refresh at a time per database, whether Go or Python runs it.
const LockKey = 0x0D1C5EE6

// UA is the honest user agent the Python reader uses.
const UA = "dixie-flatline/0.1 (personal research tool; RSS reader)"

const accept = "application/rss+xml, application/atom+xml, application/xml;q=0.9, text/xml;q=0.8, text/html;q=0.5, */*;q=0.1"

type Feed struct {
	ID             int64
	Title          string
	URL            string
	Etag, Modified *string
	AutoCollection *string
	Site           *string
	Status         string
}

type FeedResult struct {
	Feed   string  `json:"feed"`
	FeedID int64   `json:"feed_id"` // after a move into a feed already subscribed: that feed
	New    int     `json:"new"`
	NewIDs []int64 `json:"new_ids"`
	Auto   *string `json:"auto_collection,omitempty"`
	Error  string  `json:"error,omitempty"`  // the plain sentence
	Detail string  `json:"detail,omitempty"` // the technical line behind it
	Status string  `json:"status,omitempty"` // gone, blocked
	Notice string  `json:"notice,omitempty"` // what the app did about it (switched to a new address)
}

type Result struct {
	Feeds   int            `json:"feeds"`
	New     int            `json:"new"`
	Errors  [][2]string    `json:"errors"`
	ByFeed  map[string]int `json:"by_feed"`
	Results []FeedResult   `json:"results"`
	Skipped bool           `json:"skipped,omitempty"`
}

var client = &http.Client{Timeout: 30 * time.Second} // follows redirects like httpx follow_redirects=True

// Refresh fetches the enabled feeds (only those due, or the given ids) and stores new items.
func Refresh(ctx context.Context, pool *pgxpool.Pool, feedIDs []int64, onlyDue bool, concurrency int) (Result, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return Result{}, err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", int64(LockKey)).Scan(&got); err != nil {
		return Result{}, err
	}
	if !got {
		return Result{Skipped: true, ByFeed: map[string]int{}}, nil
	}
	defer conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", int64(LockKey))

	const cols = `SELECT id, title, url, etag, modified, auto_collection, site, status FROM rss_feeds`
	q := cols + ` WHERE enabled`
	if len(feedIDs) > 0 {
		q = cols + ` WHERE id = ANY($1)`
	} else if onlyDue { // a gone or blocked feed: at most weekly
		q += fmt.Sprintf(` AND (last_checked IS NULL OR last_checked + make_interval(mins => CASE WHEN status IN ('gone', 'blocked')
			THEN greatest(every_minutes, %d) ELSE every_minutes END) <= now())`, Weekly)
	}
	q += " ORDER BY id"
	var args []any
	if len(feedIDs) > 0 {
		args = append(args, feedIDs)
	}
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return Result{}, err
	}
	var feeds []Feed
	for rows.Next() {
		var f Feed
		if err := rows.Scan(&f.ID, &f.Title, &f.URL, &f.Etag, &f.Modified, &f.AutoCollection, &f.Site, &f.Status); err != nil {
			rows.Close()
			return Result{}, err
		}
		feeds = append(feeds, f)
	}
	rows.Close()
	if concurrency < 1 {
		concurrency = 6
	}
	sem := make(chan struct{}, concurrency)
	results := make([]FeedResult, len(feeds))
	var wg sync.WaitGroup
	for i, f := range feeds {
		wg.Add(1)
		go func(i int, f Feed) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = refreshFeed(ctx, pool, f)
		}(i, f)
	}
	wg.Wait()
	out := Result{Feeds: len(feeds), ByFeed: map[string]int{}, Errors: [][2]string{}, Results: results}
	for _, r := range results {
		out.New += r.New
		if r.Error != "" {
			out.Errors = append(out.Errors, [2]string{r.Feed, r.Error})
		}
		if r.New > 0 {
			out.ByFeed[r.Feed] = r.New
		}
	}
	return out, nil
}

// trackingClient is client with the redirects watched: *permanent stays true while every redirect followed is a
// 301 or 308.
func trackingClient(permanent *bool) *http.Client {
	c := *client
	*permanent = true
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.Response != nil && req.Response.StatusCode != http.StatusMovedPermanently &&
			req.Response.StatusCode != http.StatusPermanentRedirect {
			*permanent = false
		}
		return nil
	}
	return &c
}

// errNotFeed is an address that answers with something that isn't a feed.
func errNotFeed(ctype string) error {
	if strings.Contains(strings.ToLower(ctype), "html") {
		return errors.New("The address now returns a web page, not a feed.")
	}
	return errors.New("The address no longer returns a feed.")
}

func refreshFeed(ctx context.Context, pool *pgxpool.Pool, f Feed) FeedResult {
	res := FeedResult{Feed: f.Title, FeedID: f.ID, Auto: f.AutoCollection, NewIDs: []int64{}}
	// fail records an error; status is the feed's new status ("" keeps it, for a passing failure such as a
	// timeout, so a gone or blocked feed stays on its weekly schedule).
	fail := func(err error, status string) FeedResult {
		res.Error, res.Detail = clip(fetcherr.Plain(err), 500), clip(fetcherr.Detail(err), 1000)
		if status != "" {
			res.Status = status
			if status != f.Status {
				note := NoteFeedGone
				if status == StatusBlocked {
					note = NoteFeedBlocked
				}
				AddEvent(ctx, pool, f.ID, status, f.URL, "", note, res.Detail)
			}
		}
		pool.Exec(ctx, `UPDATE rss_feeds SET last_checked=now(), last_error=$2, last_error_detail=$3,
			status=CASE WHEN $4='' THEN status ELSE $4 END WHERE id=$1`, f.ID, res.Error, nullable(res.Detail), status)
		return res
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return fail(errors.New("The feed address isn't a valid web address."), "")
	}
	req.Header.Set("User-Agent", UA)
	req.Header.Set("Accept", accept)
	if f.Etag != nil && *f.Etag != "" {
		req.Header.Set("If-None-Match", *f.Etag)
	}
	if f.Modified != nil && *f.Modified != "" {
		req.Header.Set("If-Modified-Since", *f.Modified)
	}
	var permanent bool
	resp, err := trackingClient(&permanent).Do(req)
	if err != nil {
		return fail(fetcherr.Net(f.URL, err), "")
	}
	defer resp.Body.Close()
	final := resp.Request.URL.String()
	if resp.StatusCode == http.StatusNotModified {
		pool.Exec(ctx, `UPDATE rss_feeds SET last_checked=now(), last_new=0, last_error=NULL, last_error_detail=NULL,
			status='' WHERE id=$1`, f.ID)
		return res
	}
	if resp.StatusCode >= 400 {
		se := fetcherr.Status(resp.StatusCode, final, fetcherr.Feed, true)
		switch {
		case fetcherr.Blocked(se): // never worked around: checked weekly, shown as blocked
			return fail(se, StatusBlocked)
		case fetcherr.Gone(se):
			return rediscover(ctx, pool, f, &res, se, fail)
		}
		return fail(se, "")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
	if err != nil {
		return fail(fetcherr.Net(f.URL, err), "")
	}
	items, err := Parse(body)
	if err != nil {
		return rediscover(ctx, pool, f, &res, errNotFeed(resp.Header.Get("Content-Type")), fail)
	}
	id := f.ID
	if final != f.URL && permanent { // moved for good: the feed keeps the new address
		target, merged, err := Relocate(ctx, pool, f, final, NoteRedirected, fmt.Sprintf("permanent redirect from %s to %s", f.URL, final))
		if err != nil {
			return fail(err, "")
		}
		id, res.FeedID, res.Notice = target, target, NoteRedirected
		if merged {
			res.Notice = NoteMerged
		}
	}
	ids, err := Store(ctx, pool, id, items)
	if err != nil {
		return fail(err, "")
	}
	res.New, res.NewIDs = len(ids), ids
	etag, mod := resp.Header.Get("Etag"), resp.Header.Get("Last-Modified")
	pool.Exec(ctx, `UPDATE rss_feeds SET last_checked=now(), last_new=$2, last_error=NULL, last_error_detail=NULL, status='',
		etag=$3, modified=$4 WHERE id=$1`, id, len(ids), nullable(etag), nullable(mod))
	return res
}

// rediscover handles a feed address that is gone (404/410) or no longer a feed: the site's home page is searched
// for its new feed (FindNewFeed). One feed found: the feed switches to it (or merges into the feed that already
// has it) and its items are stored. Otherwise the feed is marked gone.
func rediscover(ctx context.Context, pool *pgxpool.Pool, f Feed, res *FeedResult, cause error,
	fail func(error, string) FeedResult) FeedResult {
	site := ""
	if f.Site != nil {
		site = *f.Site
	}
	found, ferr := FindNewFeed(ctx, f.URL, site)
	if ferr != nil || found.Feed == nil {
		return fail(cause, StatusGone)
	}
	detail := fetcherr.Detail(cause)
	if detail == "" {
		detail = cause.Error()
	}
	target, merged, err := Relocate(ctx, pool, f, found.Feed.URL, NoteSwitched, detail+"; new feed found on "+found.Home)
	if err != nil {
		return fail(err, "")
	}
	ids, err := Store(ctx, pool, target, found.Feed.Items)
	if err != nil {
		return fail(err, "")
	}
	pool.Exec(ctx, `UPDATE rss_feeds SET last_checked=now(), last_new=$2, last_error=NULL, last_error_detail=NULL,
		status='' WHERE id=$1`, target, len(ids))
	res.FeedID, res.New, res.NewIDs, res.Notice = target, len(ids), ids, NoteSwitched
	if merged {
		res.Notice = NoteMerged
	}
	return *res
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Store inserts items not seen before and returns the new item ids (rss._store). An item is seen before when the
// feed has its guid, its link, or its title with a publication time within two days: a feed that changed address
// (a new platform) often gives the same stories new guids, and they must not come in twice.
func Store(ctx context.Context, pool *pgxpool.Pool, feedID int64, items []Item) ([]int64, error) {
	if len(items) == 0 {
		return []int64{}, nil
	}
	n := len(items)
	guids, titles, summaries, contents := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	links, authors, images := make([]*string, n), make([]*string, n), make([]*string, n)
	pubs := make([]*time.Time, n)
	for i, it := range items {
		guids[i], titles[i], summaries[i], contents[i] = it.GUID, it.Title, it.Summary, it.Content
		links[i], authors[i], pubs[i], images[i] = it.Link, it.Author, it.Published, it.Image
	}
	rows, err := pool.Query(ctx, `INSERT INTO rss_items(feed_id,guid,title,link,author,published,summary,content,image)
		SELECT $1, x.guid, x.title, x.link, x.author, x.published, x.summary, x.content, x.image
		FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::timestamptz[], $7::text[], $8::text[],
		            $9::text[])
		AS x(guid,title,link,author,published,summary,content,image)
		WHERE NOT EXISTS (SELECT 1 FROM rss_items r WHERE r.feed_id=$1 AND r.guid<>x.guid AND x.link IS NOT NULL AND r.link=x.link)
		  AND NOT EXISTS (SELECT 1 FROM rss_items r WHERE r.feed_id=$1 AND r.guid<>x.guid AND x.title<>'' AND x.published IS NOT NULL
		      AND lower(r.title)=lower(x.title) AND r.published IS NOT NULL
		      AND r.published BETWEEN x.published - interval '2 days' AND x.published + interval '2 days')
		ON CONFLICT (feed_id, guid) DO NOTHING RETURNING id`,
		feedID, guids, titles, links, authors, pubs, summaries, contents, images)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
