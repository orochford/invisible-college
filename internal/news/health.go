package news

// Feeds that moved, died or are blocked.
//
//   - A permanent redirect (301/308) to a feed that parses: the stored address becomes the new one, with a note in
//     the feed's history (rss_feed_events, migration 0021).
//   - 404/410, or an address that no longer returns a feed: the site's home page is read for its advertised feeds
//     (<link rel="alternate">, FeedLinks). When exactly one plausible feed on the same site is found and parses,
//     the app switches to it and says so on the feed; otherwise the feed is marked 'gone' (needs attention, a
//     "Find the new feed" button runs FindNewFeed) and checked at most weekly.
//   - 401/403: the site refuses automated access. The feed is marked 'blocked' and checked at most weekly. The
//     app never tries to get around a block.
//
// A new address that is already subscribed is never added twice: the old feed is merged into the one that has
// it (MergeFeeds). Old addresses stay mapped to the new ones (kind 'moved'), so the recommended list does not add
// the old address back (MovedTo).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/fetcherr"
)

// Statuses of a feed (rss_feeds.status).
const (
	StatusOK      = ""
	StatusGone    = "gone"
	StatusBlocked = "blocked"
)

// The notes the app leaves on a feed (rss_feeds.notice and its history).
const (
	NoteSwitched    = "The old feed address is gone. The app found the site's new feed and switched to it."
	NoteRedirected  = "The feed moved permanently to a new address. The app now uses the new address."
	NoteMerged      = "The old feed address is gone. The site's new feed was already in your feeds, so the app merged the two."
	NoteList        = "The recommended feed list gives this feed a new address. The app now uses it."
	NoteFeedGone    = "The feed is gone, and the app couldn't find a new feed on the site."
	NoteFeedBlocked = "The site refuses automated access to this feed."
)

// Weekly is how often (minutes) a gone or blocked feed is still tried.
const Weekly = 7 * 24 * 60

// DB is what the feed-move helpers need (a pool or a transaction).
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// MovedTo follows the recorded moves from u (an old feed address) to the address the feed has now; u itself when
// it never moved.
func MovedTo(ctx context.Context, db DB, u string) string {
	seen := map[string]bool{u: true}
	for range 10 {
		var next string
		if db.QueryRow(ctx, `SELECT new_url FROM rss_feed_events WHERE kind='moved' AND old_url=$1 AND new_url IS NOT NULL
			ORDER BY id DESC LIMIT 1`, u).Scan(&next) != nil || next == "" || seen[next] {
			return u
		}
		seen[next] = true
		u = next
	}
	return u
}

// AddEvent records a line in the feed's history.
func AddEvent(ctx context.Context, db DB, feedID int64, kind, oldURL, newURL, note, detail string) error {
	_, err := db.Exec(ctx, `INSERT INTO rss_feed_events(feed_id, kind, old_url, new_url, note, detail)
		VALUES($1, $2, $3, $4, $5, $6)`, feedID, kind, nullable(oldURL), nullable(newURL), note, nullable(detail))
	return err
}

// MergeFeeds moves feed from's items and history into feed into and removes from. An item into already has (same
// guid, same link, or same title published within two days) is kept once: the older row stays (it carries what
// the person did with it: read, starred, notes, documents), with the flags of both.
func MergeFeeds(ctx context.Context, db DB, from, into int64) error {
	rows, err := db.Query(ctx, `SELECT o.id, t.id FROM rss_items o JOIN LATERAL (
			SELECT t.id FROM rss_items t WHERE t.feed_id=$2 AND (t.guid=o.guid OR (o.link IS NOT NULL AND t.link=o.link)
				OR (o.title<>'' AND lower(t.title)=lower(o.title) AND o.published IS NOT NULL AND t.published IS NOT NULL
				    AND abs(extract(epoch FROM t.published-o.published)) <= 172800))
			ORDER BY t.id LIMIT 1) t ON true
		WHERE o.feed_id=$1`, from, into)
	if err != nil {
		return err
	}
	type pair struct{ old, dup int64 }
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.old, &p.dup); err != nil {
			rows.Close()
			return err
		}
		pairs = append(pairs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	done := map[int64]bool{}
	for _, p := range pairs {
		if done[p.dup] {
			continue
		}
		done[p.dup] = true
		if _, err := db.Exec(ctx, `UPDATE rss_items o SET read = o.read OR d.read, starred = o.starred OR d.starred,
				document_id = coalesce(o.document_id, d.document_id), relevance = coalesce(o.relevance, d.relevance),
				relevance_why = coalesce(o.relevance_why, d.relevance_why)
			FROM rss_items d WHERE o.id=$1 AND d.id=$2`, p.old, p.dup); err != nil {
			return err
		}
		for _, q := range []string{
			"UPDATE dossier_items SET news_item_id=$1 WHERE news_item_id=$2",
			"INSERT INTO rss_item_entities(item_id, entity_id) SELECT $1, entity_id FROM rss_item_entities WHERE item_id=$2 ON CONFLICT DO NOTHING",
			"INSERT INTO news_watch_hits(watch_id, item_id, created_at) SELECT watch_id, $1, created_at FROM news_watch_hits WHERE item_id=$2 ON CONFLICT DO NOTHING",
		} {
			if _, err := db.Exec(ctx, q, p.old, p.dup); err != nil {
				return err
			}
		}
		if _, err := db.Exec(ctx, "DELETE FROM rss_items WHERE id=$1", p.dup); err != nil {
			return err
		}
	}
	for _, q := range []string{
		"UPDATE rss_items SET feed_id=$2 WHERE feed_id=$1",
		"UPDATE rss_feed_events SET feed_id=$2 WHERE feed_id=$1",
	} {
		if _, err := db.Exec(ctx, q, from, into); err != nil {
			return err
		}
	}
	_, err = db.Exec(ctx, "DELETE FROM rss_feeds WHERE id=$1", from)
	return err
}

// Relocate gives feed f the address newURL, in one transaction: the row's address changes (conditional-request
// headers and any error state cleared, note shown on the feed), or, when another feed already has newURL, f is
// merged into it. The move is recorded (kind 'moved', note, detail). It returns the id of the feed that now has
// the address.
func Relocate(ctx context.Context, pool *pgxpool.Pool, f Feed, newURL, note, detail string) (int64, bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback(ctx)
	id, merged, err := RelocateTx(ctx, tx, f.ID, f.URL, newURL, note, detail)
	if err != nil {
		return 0, false, err
	}
	return id, merged, tx.Commit(ctx)
}

// RelocateTx is Relocate inside the caller's transaction.
func RelocateTx(ctx context.Context, tx DB, id int64, oldURL, newURL, note, detail string) (int64, bool, error) {
	var other int64
	err := tx.QueryRow(ctx, "SELECT id FROM rss_feeds WHERE url=$1 AND id<>$2", newURL, id).Scan(&other)
	switch {
	case err == nil:
		if err := MergeFeeds(ctx, tx, id, other); err != nil {
			return 0, false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE rss_feeds SET notice=$2, notice_at=now() WHERE id=$1`, other, NoteMerged); err != nil {
			return 0, false, err
		}
		return other, true, AddEvent(ctx, tx, other, "moved", oldURL, newURL, NoteMerged, detail)
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return 0, false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE rss_feeds SET url=$2, etag=NULL, modified=NULL, status='', last_error=NULL,
		last_error_detail=NULL, notice=$3, notice_at=now() WHERE id=$1`, id, newURL, note); err != nil {
		return 0, false, err
	}
	return id, false, AddEvent(ctx, tx, id, "moved", oldURL, newURL, note, detail)
}

// sameSite: a and b are the same site, give or take "www." and subdomains (thedebrief.org, www.thedebrief.org).
func sameSite(a, b string) bool {
	a, b = strings.TrimPrefix(strings.ToLower(a), "www."), strings.TrimPrefix(strings.ToLower(b), "www.")
	return a != "" && (a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a))
}

// Found is what FindNewFeed found: the feed to switch to (nil when there is not exactly one), and every address
// on the site's home page that gave a working feed.
type Found struct {
	Feed       *Parsed
	Candidates []string
	Home       string
}

// FindNewFeed reads the home page of the site a dead feed address belongs to (site, the feed's own link, when it is
// on the same site) for the feeds it advertises. Comment feeds and the dead address are left out; each other
// candidate is fetched, and those that parse with items count. Candidates that share items (an RSS and an Atom
// version of the same feed) are one feed: the first advertised is taken. Exactly one feed → Found.Feed.
func FindNewFeed(ctx context.Context, deadURL, site string) (Found, error) {
	old, err := url.Parse(deadURL)
	if err != nil || old.Host == "" {
		return Found{}, fmt.Errorf("the feed address isn't a valid web address")
	}
	home := old.Scheme + "://" + old.Host + "/"
	if s, err := url.Parse(site); err == nil && s.Host != "" && sameSite(s.Host, old.Host) &&
		(s.Scheme == "http" || s.Scheme == "https") {
		home = s.Scheme + "://" + s.Host + "/"
	}
	out := Found{Home: home}
	code, final, body, err := fetch(ctx, home)
	if err != nil {
		return out, err
	}
	if code >= 400 {
		return out, fetcherr.Status(code, final, fetcherr.Page, true)
	}
	var groups [][]*Parsed
	for _, cand := range FeedLinks(string(body), final) {
		cu, err := url.Parse(cand)
		if err != nil || !sameSite(cu.Host, old.Host) || cand == deadURL || strings.Contains(strings.ToLower(cand), "comment") {
			continue
		}
		c2, f2, b2, err := fetch(ctx, cand)
		if err != nil || c2 != http.StatusOK {
			continue
		}
		p, ok := parseFeed(f2, b2)
		if !ok || len(p.Items) == 0 || f2 == deadURL {
			continue
		}
		out.Candidates = append(out.Candidates, p.URL)
		placed := false
		for i, g := range groups {
			if shareItems(g[0], p) {
				groups[i] = append(g, p)
				placed = true
				break
			}
		}
		if !placed {
			groups = append(groups, []*Parsed{p})
		}
	}
	if len(groups) == 1 {
		out.Feed = groups[0][0]
	}
	return out, nil
}

// shareItems: two parsed feeds carry the same stories (a guid, a link or a title in common).
func shareItems(a, b *Parsed) bool {
	keys := map[string]bool{}
	for _, it := range a.Items {
		keys["g:"+it.GUID] = true
		if it.Link != nil {
			keys["l:"+*it.Link] = true
		}
		if t := strings.ToLower(strings.TrimSpace(it.Title)); t != "" {
			keys["t:"+t] = true
		}
	}
	for _, it := range b.Items {
		if keys["g:"+it.GUID] || (it.Link != nil && keys["l:"+*it.Link]) || keys["t:"+strings.ToLower(strings.TrimSpace(it.Title))] {
			return true
		}
	}
	return false
}

// Rediscovered is the result of FindFor: what happened, in a sentence for the person.
type Rediscovered struct {
	Switched   bool     `json:"switched"`
	FeedID     int64    `json:"feed_id"`
	URL        string   `json:"url,omitempty"`
	New        int      `json:"new"`
	NewIDs     []int64  `json:"new_ids"`
	Candidates []string `json:"candidates"`
	Message    string   `json:"message"`
}

// FindFor is the "Find the new feed" button: FindNewFeed for feed id; when one feed is found the feed switches to
// it (or merges into the feed that already has it) and its current items are stored.
func FindFor(ctx context.Context, pool *pgxpool.Pool, id int64) (Rediscovered, error) {
	var f Feed
	var site *string
	if err := pool.QueryRow(ctx, "SELECT id, title, url, site FROM rss_feeds WHERE id=$1", id).Scan(&f.ID, &f.Title, &f.URL, &site); err != nil {
		return Rediscovered{}, err
	}
	s := ""
	if site != nil {
		s = *site
	}
	out := Rediscovered{FeedID: id, NewIDs: []int64{}, Candidates: []string{}}
	found, err := FindNewFeed(ctx, f.URL, s)
	if err != nil {
		out.Message = "The app couldn't read the site's home page: " + fetcherr.Plain(err)
		return out, nil
	}
	if found.Candidates != nil {
		out.Candidates = found.Candidates
	}
	if found.Feed == nil {
		if len(found.Candidates) == 0 {
			out.Message = "The site's home page doesn't advertise a feed. Look on the site for a feed link and subscribe to it."
		} else {
			out.Message = "The site advertises more than one feed, so the app didn't choose. Subscribe to the one you want, then remove this one."
		}
		return out, nil
	}
	if found.Feed.URL == f.URL {
		out.Message = "The feed works at its current address."
		return out, nil
	}
	target, merged, err := Relocate(ctx, pool, f, found.Feed.URL, NoteSwitched, "found on "+found.Home)
	if err != nil {
		return out, err
	}
	ids, err := Store(ctx, pool, target, found.Feed.Items)
	if err != nil {
		return out, err
	}
	pool.Exec(ctx, `UPDATE rss_feeds SET last_checked=now(), last_new=$2, last_error=NULL, last_error_detail=NULL,
		status='' WHERE id=$1`, target, len(ids))
	out.Switched, out.FeedID, out.URL, out.New, out.NewIDs = true, target, found.Feed.URL, len(ids), ids
	out.Message = NoteSwitched
	if merged {
		out.Message = NoteMerged
	}
	return out, nil
}
