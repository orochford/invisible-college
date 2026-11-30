package web

// The news cards' pictures, all from this server (no hot-linking, no third-party requests, works offline):
// GET /news/img/<id> serves an item's cached thumbnail (internal/news ImageCache, filled by job news.images) or,
// when it has none (yet), its source tile; GET /news/tile/<id> the tile itself (internal/news tile.go: the
// site's logo or initial on its colour, with its name); GET /news/icon/<id> and /news/feedicon/<id> the small
// square logo of an item's or a feed's site. POST /news/images queues a catch-up of every item still without a
// picture ("Fetch missing pictures" on the Feeds tab).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/jobs"
	"dixie/internal/news"
)

// newsImageCache and newsIconCache are the caches the routes read (tests point them at a temporary folder).
var (
	newsImageCache = news.DefaultImageCache
	newsIconCache  = news.DefaultIconCache
)

// newsIconWait is how long a picture request waits for a site's logo being fetched for the first time; past it
// the initial is drawn (and not cached), the logo is kept for the next request.
var newsIconWait = 4 * time.Second

// newsItemSource reads what an item's tile needs: its cached thumbnail's name and its source (host and name).
func (s *Server) newsItemSource(ctx context.Context, id int64) (thumb, host, name string, err error) {
	var t, title, link, resolved, feedTitle, feedSite *string
	err = s.Pool.QueryRow(ctx, `SELECT i.image_thumb, i.title, i.link, i.resolved_link, f.title, f.site FROM rss_items i
		LEFT JOIN rss_feeds f ON f.id = i.feed_id WHERE i.id=$1`, id).Scan(&t, &title, &link, &resolved, &feedTitle, &feedSite)
	if err != nil {
		return "", "", "", err
	}
	d := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	host, name = news.ItemSource(d(title), d(link), d(resolved), d(feedTitle), d(feedSite))
	return d(t), host, name, nil
}

func newsPathID(w http.ResponseWriter, r *http.Request, prefix string) (int64, bool) {
	id, ok := pyPathInt(strings.TrimPrefix(r.URL.Path, prefix))
	if !ok {
		stNotFound(w)
		return 0, false
	}
	if !newsIsGet(r) {
		stNoMethod(w)
		return 0, false
	}
	return id, true
}

func newsServeImage(w http.ResponseWriter, r *http.Request, ctype, name, cache string, mod time.Time, data []byte) {
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", cache)
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	http.ServeContent(w, r, name, mod, bytes.NewReader(data))
}

// newsServeTile answers with an item's source tile (or badge). long: the address is the tile's own
// (/news/tile/<id>), so a finished tile may be kept a day; under /news/img/<id> it stands in for a picture
// that may come, so it is never kept.
func (s *Server) newsServeTile(w http.ResponseWriter, r *http.Request, host, name string, badge, long bool) {
	ctx, cancel := context.WithTimeout(r.Context(), newsIconWait)
	defer cancel()
	c := newsIconCache()
	var data []byte
	var final bool
	if badge {
		data, final = c.Badge(ctx, host, name)
	} else {
		data, final = c.Tile(ctx, host, name)
	}
	cache := "no-cache"
	if !final {
		cache = "no-store"
	} else if long {
		cache = "private, max-age=86400"
	}
	newsServeImage(w, r, "image/png", "tile.png", cache, time.Time{}, data)
}

// GET /news/img/<id>: the item's cached card picture, or its source tile when there is none (yet): never a
// 404 for an item that exists.
func (s *Server) newsImg(w http.ResponseWriter, r *http.Request) {
	id, ok := newsPathID(w, r, "/news/img/")
	if !ok {
		return
	}
	name, host, src, err := s.newsItemSource(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		stNotFound(w)
		return
	}
	if err != nil {
		anServerErr(w, err)
		return
	}
	if name != "" {
		c := newsImageCache()
		p := c.Path(name)
		data, err := os.ReadFile(p)
		if p != "" && err == nil {
			st, _ := os.Stat(p)
			newsServeImage(w, r, "image/jpeg", name, "private, max-age=604800", st.ModTime(), data)
			return
		}
		// evicted (or the cache was cleared): forget it, so the next picture run fetches it again
		s.Pool.Exec(r.Context(), "UPDATE rss_items SET image_thumb=NULL, image_checked=NULL, image_note=NULL WHERE id=$1 AND image_thumb=$2",
			id, name)
	}
	s.newsServeTile(w, r, host, src, false, false)
}

// GET /news/tile/<id>: the item's source tile (its site's logo or initial, its colour, its name).
func (s *Server) newsTile(w http.ResponseWriter, r *http.Request) {
	id, ok := newsPathID(w, r, "/news/tile/")
	if !ok {
		return
	}
	_, host, src, err := s.newsItemSource(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		stNotFound(w)
		return
	}
	if err != nil {
		anServerErr(w, err)
		return
	}
	s.newsServeTile(w, r, host, src, false, true)
}

// GET /news/icon/<id>: the item's source as a small square (its site's logo, or the initial on its colour).
func (s *Server) newsIcon(w http.ResponseWriter, r *http.Request) {
	id, ok := newsPathID(w, r, "/news/icon/")
	if !ok {
		return
	}
	_, host, src, err := s.newsItemSource(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		stNotFound(w)
		return
	}
	if err != nil {
		anServerErr(w, err)
		return
	}
	s.newsServeTile(w, r, host, src, true, true)
}

// GET /news/feedicon/<id>: a feed's small square (its site's logo, or the initial of its title).
func (s *Server) newsFeedIcon(w http.ResponseWriter, r *http.Request) {
	id, ok := newsPathID(w, r, "/news/feedicon/")
	if !ok {
		return
	}
	var title, site, feedURL *string
	err := s.Pool.QueryRow(r.Context(), "SELECT title, site, url FROM rss_feeds WHERE id=$1", id).Scan(&title, &site, &feedURL)
	if errors.Is(err, pgx.ErrNoRows) {
		stNotFound(w)
		return
	}
	if err != nil {
		anServerErr(w, err)
		return
	}
	var host, name string
	if site != nil {
		host = news.HostOf(*site)
	}
	if host == "" && feedURL != nil {
		host = news.HostOf(*feedURL)
	}
	if title != nil {
		name = *title
	}
	s.newsServeTile(w, r, host, name, true, true)
}

// POST /news/images {} -> {ok, job, missing, text}: queue a catch-up of every item still without a picture
// (newest first, a page of news.BackfillPerRun per job; never two catch-ups at once).
func (s *Server) newsImages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	if s.jsonPost(r) == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	ctx := r.Context()
	var missing int64
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM rss_items WHERE `+news.PendingSQL, news.DefaultRetryDay).Scan(&missing); err != nil {
		anServerErr(w, err)
		return
	}
	var id int64
	err := s.Pool.QueryRow(ctx, `SELECT id FROM jobs WHERE kind='news.images' AND status IN ('queued','running')
		AND (args->>'all' = 'true' OR args->>'backfill' = 'true') ORDER BY id DESC LIMIT 1`).Scan(&id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		anServerErr(w, err)
		return
	}
	if id != 0 { // one is queued or running already: follow that one
		nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"job", id}, {"missing", missing},
			{"text", fmt.Sprintf("a picture run is already under way (job %d)", id)}})
		return
	}
	id, err = s.queue().EnqueueOpts(ctx, "news.images", map[string]any{"all": true}, "web",
		jobs.Opts{Priority: news.ImagesBackfillPriority})
	if err != nil {
		anServerErr(w, err)
		return
	}
	text := fmt.Sprintf("looking for pictures for the %d item(s) without one, %d at a time (job %d)",
		missing, news.BackfillPerRun, id)
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"job", id}, {"missing", missing}, {"text", text}})
}
