package news

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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
}

type FeedResult struct {
	Feed   string  `json:"feed"`
	FeedID int64   `json:"feed_id"`
	New    int     `json:"new"`
	NewIDs []int64 `json:"new_ids"`
	Auto   *string `json:"auto_collection,omitempty"`
	Error  string  `json:"error,omitempty"`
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

	q := `SELECT id, title, url, etag, modified, auto_collection FROM rss_feeds WHERE enabled`
	if len(feedIDs) > 0 {
		q = `SELECT id, title, url, etag, modified, auto_collection FROM rss_feeds WHERE id = ANY($1)`
	} else if onlyDue {
		q += ` AND (last_checked IS NULL OR last_checked + make_interval(mins => every_minutes) <= now())`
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
		if err := rows.Scan(&f.ID, &f.Title, &f.URL, &f.Etag, &f.Modified, &f.AutoCollection); err != nil {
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

func refreshFeed(ctx context.Context, pool *pgxpool.Pool, f Feed) FeedResult {
	res := FeedResult{Feed: f.Title, FeedID: f.ID, Auto: f.AutoCollection, NewIDs: []int64{}}
	fail := func(err error) FeedResult {
		res.Error = clip(err.Error(), 500)
		pool.Exec(ctx, "UPDATE rss_feeds SET last_checked=now(), last_error=$2 WHERE id=$1", f.ID, res.Error)
		return res
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return fail(err)
	}
	req.Header.Set("User-Agent", UA)
	req.Header.Set("Accept", accept)
	if f.Etag != nil && *f.Etag != "" {
		req.Header.Set("If-None-Match", *f.Etag)
	}
	if f.Modified != nil && *f.Modified != "" {
		req.Header.Set("If-Modified-Since", *f.Modified)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fail(fmt.Errorf("ConnectError: %w", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		pool.Exec(ctx, "UPDATE rss_feeds SET last_checked=now(), last_new=0, last_error=NULL WHERE id=$1", f.ID)
		return res
	}
	if resp.StatusCode >= 400 {
		return fail(fmt.Errorf("HTTPStatusError: Client error '%d %s' for url '%s'", resp.StatusCode,
			http.StatusText(resp.StatusCode), resp.Request.URL))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
	if err != nil {
		return fail(err)
	}
	items, err := Parse(body)
	if err != nil {
		return fail(fmt.Errorf("ValueError: not a feed any more (HTTP %d, %s)", resp.StatusCode,
			resp.Header.Get("Content-Type")))
	}
	ids, err := Store(ctx, pool, f.ID, items)
	if err != nil {
		return fail(err)
	}
	res.New, res.NewIDs = len(ids), ids
	etag, mod := resp.Header.Get("Etag"), resp.Header.Get("Last-Modified")
	pool.Exec(ctx, `UPDATE rss_feeds SET last_checked=now(), last_new=$2, last_error=NULL, etag=$3, modified=$4
		WHERE id=$1`, f.ID, len(ids), nullable(etag), nullable(mod))
	return res
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Store inserts items not seen before (by feed and guid) and returns the new item ids (rss._store).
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
