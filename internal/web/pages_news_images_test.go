package web

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"strings"
	"testing"

	"dixie/internal/news"
)

func TestNewsImagesRoutes(t *testing.T) {
	dir := t.TempDir()
	old := newsImageCache
	newsImageCache = func() news.ImageCache { return news.ImageCache{Dir: dir, MaxTotal: 1 << 20} }
	t.Cleanup(func() { newsImageCache = old })
	pool, ts, do := nwFixture(t)
	ctx := context.Background()
	var src bytes.Buffer
	png.Encode(&src, image.NewRGBA(image.Rect(0, 0, 800, 450)))
	th, err := news.Thumbnail(src.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	name, err := newsImageCache().Put("http://a/pic.jpg", th)
	if err != nil {
		t.Fatal(err)
	}
	pool.Exec(ctx, "UPDATE rss_items SET image='http://a/pic.jpg', image_thumb=$1, image_checked=now() WHERE id=1", name)
	pool.Exec(ctx, "UPDATE rss_items SET image='http://b/gone.jpg', image_thumb=$1, image_checked=now() WHERE id=2", news.ThumbName("http://b/gone.jpg"))
	pool.Exec(ctx, "UPDATE rss_items SET image_thumb='../../etc/passwd' WHERE id=3")

	// the cards get "thumb", a same-origin address
	items := nwJSON(t, do("GET", "/news/items?t=tok", "", "").Body)["items"].([]any)
	thumbs := map[float64]any{}
	for _, it := range items {
		m := it.(map[string]any)
		thumbs[m["id"].(float64)] = m["thumb"]
	}
	if thumbs[1] != "/news/img/1" || thumbs[2] != "/news/img/2" || thumbs[3] != "/news/img/3" {
		t.Fatalf("thumbs %v", thumbs)
	}
	if it := nwJSON(t, do("GET", "/news/item/1?t=tok", "", "").Body); it["thumb"] != "/news/img/1" || it["image"] != "http://a/pic.jpg" {
		t.Errorf("item 1: thumb %v image %v", it["thumb"], it["image"])
	}

	if r := do("GET", "/news/img/1", "", ""); r.Code != 403 {
		t.Errorf("without the token: %d", r.Code)
	}
	r := do("GET", "/news/img/1?t=tok", "", "")
	if r.Code != 200 || r.Header.Get("Content-Type") != "image/jpeg" || r.Body != string(th) ||
		r.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(r.Header.Get("Cache-Control"), "max-age") {
		t.Fatalf("serve: %d %v (%d bytes)", r.Code, r.Header, len(r.Body))
	}
	if r := do("GET", "/news/img/1?t=tok", "", "", "If-Modified-Since", r.Header.Get("Last-Modified")); r.Code != 304 {
		t.Errorf("conditional: %d", r.Code)
	}
	// an evicted file: 404, and the item is forgotten so the next run fetches it again
	if r := do("GET", "/news/img/2?t=tok", "", ""); r.Code != 404 {
		t.Errorf("evicted: %d", r.Code)
	}
	var thumb *string
	pool.QueryRow(ctx, "SELECT image_thumb FROM rss_items WHERE id=2").Scan(&thumb)
	if thumb != nil {
		t.Errorf("evicted thumb kept: %s", *thumb)
	}
	// a name that isn't one of ours never reaches the file system
	if r := do("GET", "/news/img/3?t=tok", "", ""); r.Code != 404 || strings.Contains(r.Body, "root:") {
		t.Errorf("bad name: %d %s", r.Code, r.Body)
	}
	for _, p := range []string{"/news/img/99?t=tok", "/news/img/x?t=tok", "/news/img/1/../2?t=tok"} {
		if r := do("GET", p, "", ""); r.Code != 404 {
			t.Errorf("%s: %d", p, r.Code)
		}
	}
	if r := do("POST", "/news/img/1?t=tok", "application/json", "{}"); r.Code != 405 {
		t.Errorf("POST: %d", r.Code)
	}

	// "Fetch missing pictures": one job at a time, bounded
	J := "application/json"
	if r := do("POST", "/news/images?t=tok", "text/plain", "{}"); r.Code != 403 {
		t.Errorf("not JSON: %d", r.Code)
	}
	m := nwJSON(t, do("POST", "/news/images?t=tok", J, "{}", "Origin", ts.URL).Body)
	job, _ := m["job"].(float64)
	if job == 0 {
		t.Fatalf("queue: %v", m)
	}
	var args string
	pool.QueryRow(ctx, "SELECT args::text FROM jobs WHERE id=$1 AND kind='news.images'", int64(job)).Scan(&args)
	if job == 0 || args != `{"limit": 100, "backfill": true}` || m["missing"] != 1.0 || !strings.Contains(m["text"].(string), "up to 1 of the 1") {
		t.Fatalf("queue: %v (args %s)", m, args)
	}
	m2 := nwJSON(t, do("POST", "/news/images?t=tok", J, "{}", "Origin", ts.URL).Body)
	if m2["job"] != job || !strings.Contains(m2["text"].(string), "already under way") {
		t.Errorf("second click: %v", m2)
	}
	if o := nwJSON(t, do("GET", fmt.Sprintf("/news/job/%d?t=tok", int64(job)), "", "").Body); o["kind"] != "news.images" {
		t.Errorf("job poll: %v", o)
	}

	// the page draws our thumbnail first and keeps the favicon fallback
	page := do("GET", "/news?t=tok", "", "").Body
	wantAll(t, "page", page, `const picOf = i => i.thumb ? q(i.thumb) : i.image || "";`, `id="r-pics"`,
		`post("/news/images", {})`, "s2/favicons")
}
