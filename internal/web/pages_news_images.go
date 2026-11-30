package web

// The news cards' pictures: GET /news/img/<id> serves an item's cached thumbnail (internal/news ImageCache,
// filled by job news.images), so cards load pictures from this server (no hot-linking, no third-party requests,
// works offline); POST /news/images queues news.images for items still without a picture ("Fetch missing
// pictures" on the Feeds tab).

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/internal/news"
)

// newsImageCache is the cache the route reads (tests point it at a temporary folder).
var newsImageCache = news.DefaultImageCache

func (s *Server) newsImg(w http.ResponseWriter, r *http.Request) {
	id, ok := pyPathInt(strings.TrimPrefix(r.URL.Path, "/news/img/"))
	if !ok {
		stNotFound(w)
		return
	}
	if !newsIsGet(r) {
		stNoMethod(w)
		return
	}
	var name *string
	err := s.Pool.QueryRow(r.Context(), "SELECT image_thumb FROM rss_items WHERE id=$1", id).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (name == nil || *name == "")) {
		stNotFound(w)
		return
	}
	if err != nil {
		anServerErr(w, err)
		return
	}
	c := newsImageCache()
	p := c.Path(*name)
	data, err := os.ReadFile(p)
	if p == "" || err != nil {
		// evicted (or the cache was cleared): forget it, so the next picture run fetches it again
		s.Pool.Exec(r.Context(), "UPDATE rss_items SET image_thumb=NULL, image_checked=NULL, image_note=NULL WHERE id=$1 AND image_thumb=$2",
			id, *name)
		stNotFound(w)
		return
	}
	st, _ := os.Stat(p)
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=604800")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	http.ServeContent(w, r, *name, st.ModTime(), bytes.NewReader(data))
}

// POST /news/images {} -> {ok, job, missing, text}: queue a picture run for the newest items still without one
// (at most news.BackfillPerRun; never two at once).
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
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM rss_items WHERE image_thumb IS NULL
		AND (link IS NOT NULL OR image IS NOT NULL) AND (image_checked IS NULL OR image_checked < now() -
		CASE WHEN image_note = 'none' THEN make_interval(days => $1) ELSE interval '1 day' END)`,
		news.DefaultRetryDay).Scan(&missing); err != nil {
		anServerErr(w, err)
		return
	}
	id, err := s.queue().Enqueue(ctx, "news.images", map[string]any{"limit": news.BackfillPerRun, "backfill": true}, "web", true)
	if err != nil {
		anServerErr(w, err)
		return
	}
	text := fmt.Sprintf("looking for pictures for up to %d of the %d item(s) without one (job %d)",
		min(missing, int64(news.BackfillPerRun)), missing, id)
	if id == 0 { // one is queued or running already: follow that one
		if err := s.Pool.QueryRow(ctx, `SELECT id FROM jobs WHERE kind='news.images' AND status IN ('queued','running')
			ORDER BY id DESC LIMIT 1`).Scan(&id); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			anServerErr(w, err)
			return
		}
		text = fmt.Sprintf("a picture run is already under way (job %d)", id)
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"ok", true}, {"job", id}, {"missing", missing}, {"text", text}})
}
