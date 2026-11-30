package web

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"regexp"
	"strings"
	"testing"

	"dixie/internal/news"
)

func TestNewsImagesRoutes(t *testing.T) {
	dir := t.TempDir()
	old := newsImageCache
	newsImageCache = func() news.ImageCache { return news.ImageCache{Dir: dir, MaxTotal: 1 << 20} }
	t.Cleanup(func() { newsImageCache = old })
	icons := news.NewIconCache(t.TempDir())
	oldIcons := newsIconCache
	newsIconCache = func() *news.IconCache { return icons }
	t.Cleanup(func() { newsIconCache = oldIcons })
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

	pool.Exec(ctx, "INSERT INTO rss_items(id, feed_id, guid, title, link) VALUES (4, 2, 'g4', 'No picture yet', 'http://b/4')")
	// the cards get "thumb", always a same-origin address: the picture, else the source's tile; "icon" too
	items := nwJSON(t, do("GET", "/news/items?t=tok", "", "").Body)["items"].([]any)
	thumbs := map[float64]any{}
	for _, it := range items {
		m := it.(map[string]any)
		thumbs[m["id"].(float64)] = m["thumb"]
		if icon, _ := m["icon"].(string); icon != fmt.Sprintf("/news/icon/%v", m["id"]) {
			t.Errorf("item %v icon %v", m["id"], m["icon"])
		}
	}
	if len(thumbs) != 4 || thumbs[1] != "/news/img/1" || thumbs[2] != "/news/img/2" || thumbs[3] != "/news/img/3" || thumbs[4] != "/news/tile/4" {
		t.Fatalf("thumbs %v", thumbs)
	}
	for id, th := range thumbs {
		if s, ok := th.(string); !ok || !strings.HasPrefix(s, "/news/") {
			t.Errorf("item %v: thumb %v is not on this server", id, th)
		}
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
	isTile := func(what string, r nwResp) {
		t.Helper()
		img, err := png.Decode(strings.NewReader(r.Body))
		if r.Code != 200 || r.Header.Get("Content-Type") != "image/png" || err != nil || img.Bounds().Dx() != news.TileW || img.Bounds().Dy() != news.TileH {
			t.Errorf("%s: %d %s %v", what, r.Code, r.Header.Get("Content-Type"), err)
		}
	}
	// an evicted file: the tile (never kept: the picture may come back), and the item is forgotten so the next
	// run fetches it again
	r2 := do("GET", "/news/img/2?t=tok", "", "")
	isTile("evicted", r2)
	if r2.Header.Get("Cache-Control") != "no-cache" {
		t.Errorf("evicted: Cache-Control %q", r2.Header.Get("Cache-Control"))
	}
	var thumb *string
	pool.QueryRow(ctx, "SELECT image_thumb FROM rss_items WHERE id=2").Scan(&thumb)
	if thumb != nil {
		t.Errorf("evicted thumb kept: %s", *thumb)
	}
	// a name that isn't one of ours never reaches the file system: the tile
	r3 := do("GET", "/news/img/3?t=tok", "", "")
	isTile("bad name", r3)
	if strings.Contains(r3.Body, "root:") {
		t.Error("bad name read a file")
	}
	// no picture yet: never a 404, the tile; the tile's own address may be kept
	isTile("no picture", do("GET", "/news/img/4?t=tok", "", ""))
	rt := do("GET", "/news/tile/4?t=tok", "", "")
	isTile("tile", rt)
	if !strings.Contains(rt.Header.Get("Cache-Control"), "max-age") || rt.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("tile headers %v", rt.Header)
	}
	for _, p := range []string{"/news/icon/4?t=tok", "/news/feedicon/1?t=tok", "/news/feedicon/2?t=tok"} {
		r := do("GET", p, "", "")
		if img, err := png.Decode(strings.NewReader(r.Body)); r.Code != 200 || err != nil || img.Bounds().Dx() != 64 {
			t.Errorf("%s: %d %v", p, r.Code, err)
		}
	}
	for _, p := range []string{"/news/img/99?t=tok", "/news/img/x?t=tok", "/news/img/1/../2?t=tok", "/news/tile/99?t=tok",
		"/news/icon/99?t=tok", "/news/feedicon/99?t=tok"} {
		if r := do("GET", p, "", ""); r.Code != 404 {
			t.Errorf("%s: %d", p, r.Code)
		}
	}
	for _, p := range []string{"/news/img/1?t=tok", "/news/tile/1?t=tok"} {
		if r := do("POST", p, "application/json", "{}"); r.Code != 405 {
			t.Errorf("POST %s: %d", p, r.Code)
		}
	}
	if r := do("GET", "/news/tile/4", "", ""); r.Code != 403 {
		t.Errorf("tile without the token: %d", r.Code)
	}

	// "Fetch missing pictures": a catch-up of every item, one at a time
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
	if job == 0 || args != `{"all": true}` || m["missing"] != 2.0 || !strings.Contains(m["text"].(string), "the 2 item(s) without one") {
		t.Fatalf("queue: %v (args %s)", m, args)
	}
	m2 := nwJSON(t, do("POST", "/news/images?t=tok", J, "{}", "Origin", ts.URL).Body)
	if m2["job"] != job || !strings.Contains(m2["text"].(string), "already under way") {
		t.Errorf("second click: %v", m2)
	}
	if o := nwJSON(t, do("GET", fmt.Sprintf("/news/job/%d?t=tok", int64(job)), "", "").Body); o["kind"] != "news.images" {
		t.Errorf("job poll: %v", o)
	}

	// the page draws only pictures from this server: no publisher's picture, no third-party favicon service,
	// no onerror fallbacks; its policy allows no other
	pr := do("GET", "/news?t=tok", "", "")
	page := pr.Body
	wantAll(t, "page", page, `const picOf = i => q(i.thumb || `+"`/news/tile/${i.id}`"+`);`, `id="r-pics"`,
		`post("/news/images", {})`, `/news/feedicon/`)
	for _, bad := range []string{"s2/favicons", "google.com", "onerror", "i.image", "i.thumb ? "} {
		if strings.Contains(page, bad) {
			t.Errorf("page still has %q", bad)
		}
	}
	for _, m := range regexp.MustCompile(`<img[^>]*>`).FindAllString(page, -1) {
		if regexp.MustCompile(`src="(https?:)?//`).MatchString(m) {
			t.Errorf("third-party picture: %s", m)
		}
	}
	if csp := pr.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "img-src 'self' data:;") {
		t.Errorf("CSP %q", csp)
	}
}
