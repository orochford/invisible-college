package clijobs

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dixie/internal/news"
)

// news.images on a Google News item: the wrapper page and Google's batchexecute answer are faked, the publisher's
// page gives an og:image, the picture is cached and the publisher's URL kept in resolved_link.
func TestNewsImagesGoogleNews(t *testing.T) {
	news.ImageFetchPublicOnly = false
	t.Cleanup(func() { news.ImageFetchPublicOnly = true })
	var batchAsked atomic.Int64
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/news.google.com/rss/articles/CBMiabc":
			fmt.Fprint(w, `<html><body><c-wiz><div jscontroller="x" data-n-a-id="CBMiabc" data-n-a-ts="1764500000" data-n-a-sg="AZ5r"></div></c-wiz></body></html>`)
		case "/batch":
			batchAsked.Add(1)
			b, _ := io.ReadAll(r.Body)
			form, _ := url.ParseQuery(string(b))
			if r.Method != http.MethodPost || !strings.Contains(form.Get("f.req"), "CBMiabc") || !strings.Contains(form.Get("f.req"), "AZ5r") {
				http.Error(w, "bad request", 400)
				return
			}
			inner, _ := json.Marshal([]any{"garturlres", srv.URL + "/publisher/2026/ufo-story", 1})
			outer, _ := json.Marshal([]any{[]any{"wrb.fr", "Fbv4je", string(inner), nil, nil, nil, "generic"},
				[]any{"di", 10}, []any{"af.httprm", 10, "-1", 3}})
			fmt.Fprint(w, ")]}'\n\n"+string(outer))
		case "/publisher/2026/ufo-story":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head><meta property="og:image" content="../img/lead.png"></head><body>story</body></html>`)
		case "/publisher/img/lead.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(niPNG(400, 300))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := googleNewsBatch
	googleNewsBatch = srv.URL + "/batch"
	t.Cleanup(func() { googleNewsBatch = old })
	d := newDB(t)
	d.exec(t, `INSERT INTO rss_feeds(id, url, title) VALUES (1, 'http://gn/rss', 'Google News')`)
	d.exec(t, `INSERT INTO rss_items(id, feed_id, guid, title, link) VALUES
		(1, 1, 'g1', 'Lights over the lake - The Outlet', $1 || '/news.google.com/rss/articles/CBMiabc'),
		(2, 1, 'g2', 'Unresolvable - Somewhere', $1 || '/news.google.com/rss/articles/nothere')`, srv.URL)
	dir := t.TempDir()
	f := &news.ImageFetcher{Cache: news.ImageCache{Dir: dir}, HostGap: time.Millisecond}
	run, err := NewsImages(context.Background(), Setup{Pool: d.Pool}, json.RawMessage(`{"ids": [1, 2]}`), f)
	if err != nil {
		t.Fatal(err)
	}
	if run.Checked != 2 || run.Resolved != 1 || run.Cached != 1 || run.Failed != 1 || batchAsked.Load() != 1 {
		t.Fatalf("run %+v, batchexecute asked %d times", run, batchAsked.Load())
	}
	var img, resolved, thumb string
	if err := d.Pool.QueryRow(context.Background(), "SELECT image, resolved_link, image_thumb FROM rss_items WHERE id=1").
		Scan(&img, &resolved, &thumb); err != nil {
		t.Fatal(err)
	}
	if resolved != srv.URL+"/publisher/2026/ufo-story" || img != srv.URL+"/publisher/img/lead.png" || !f.Cache.Has(thumb) {
		t.Fatalf("item 1: image %s resolved %s thumb %s", img, resolved, thumb)
	}
	var note string
	d.Pool.QueryRow(context.Background(), "SELECT image_note FROM rss_items WHERE id=2").Scan(&note)
	if !strings.Contains(note, "could not be resolved") {
		t.Errorf("item 2 note: %q", note)
	}
}

// a backfill job is bounded: a larger limit is cut to news.BackfillPerRun, newest first.
func TestNewsImagesBounded(t *testing.T) {
	news.ImageFetchPublicOnly = false
	t.Cleanup(func() { news.ImageFetchPublicOnly = true })
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<p>no picture</p>")
	}))
	t.Cleanup(srv.Close)
	d := newDB(t)
	d.exec(t, `INSERT INTO rss_feeds(id, url, title) VALUES (1, 'http://f/rss', 'F')`)
	d.exec(t, `INSERT INTO rss_items(id, feed_id, guid, title, link, published)
		SELECT n, 1, 'g' || n, 't', $1 || '/p' || n, timestamptz '2026-01-01' + n * interval '1 hour' FROM generate_series(1, 130) n`, srv.URL)
	f := &news.ImageFetcher{Cache: news.ImageCache{Dir: t.TempDir()}, HostGap: time.Microsecond}
	run, err := NewsImages(context.Background(), Setup{Pool: d.Pool}, json.RawMessage(`{"limit": 5000, "backfill": true}`), f)
	if err != nil {
		t.Fatal(err)
	}
	if run.Checked != news.BackfillPerRun || hits.Load() != int64(news.BackfillPerRun) {
		t.Fatalf("run %+v, %d requests", run, hits.Load())
	}
	var oldest int64
	d.Pool.QueryRow(context.Background(), "SELECT min(id) FROM rss_items WHERE image_checked IS NOT NULL").Scan(&oldest)
	if oldest != 31 {
		t.Fatalf("oldest checked item %d, want 31 (newest first)", oldest)
	}
	// no args: a small default run
	run, _ = NewsImages(context.Background(), Setup{Pool: d.Pool}, json.RawMessage(`{}`), f)
	if run.Checked != min(30, news.NewItemsPerRun) {
		t.Fatalf("default run %+v", run)
	}
}

func niPNG(w, h int) []byte {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			m.Set(x, y, color.RGBA{uint8(x), uint8(y), 150, 255})
		}
	}
	var b bytes.Buffer
	png.Encode(&b, m)
	return b.Bytes()
}
