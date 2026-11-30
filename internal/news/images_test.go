package news

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func TestPageImage(t *testing.T) {
	const base = "https://pub.example/news/2026/story.html"
	cases := []struct{ name, page, want string }{
		{"og relative", `<html><head><meta property="og:image" content="/img/hero.jpg"><meta name="twitter:image" content="https://cdn.example/tw.jpg"></head></html>`,
			"https://pub.example/img/hero.jpg"},
		{"og protocol-relative and entity", `<meta property="og:image" content="//cdn.example/a.jpg?w=1&amp;h=2">`,
			"https://cdn.example/a.jpg?w=1&h=2"},
		{"og secure_url preferred over http", `<meta property="og:image" content="http://cdn.example/a.jpg"><meta property="og:image:secure_url" content="https://cdn.example/a.jpg">`,
			"https://cdn.example/a.jpg"},
		{"twitter only", `<head><meta name="twitter:image:src" content="pics/tw.png"></head>`,
			"https://pub.example/news/2026/pics/tw.png"},
		{"link image_src", `<link rel="image_src" href="/x.jpg">`, "https://pub.example/x.jpg"},
		{"first large img in the article", `<body><header><img src="/logo.png"><img src="/banner.jpg" width="900"></header>
			<article><img src="/icons/share.png"><img src="/t.gif" width="1" height="1"><img src="/x.svg">
			<img src="data:image/gif;base64,R0lGOD" data-src="../photos/main.jpg" width="800" height="450">
			<img src="/second.jpg"></article></body>`, "https://pub.example/news/photos/main.jpg"},
		{"srcset", `<article><img srcset="/s-320.jpg 320w, /s-640.jpg 640w"></article>`, "https://pub.example/s-320.jpg"},
		{"body img when no article", `<body><img src="/a/logo.png"><img src="/a/photo.jpg"></body>`, "https://pub.example/a/photo.jpg"},
		{"base href", `<head><base href="https://static.example/root/"></head><body><img src="p.jpg"></body>`, "https://static.example/root/p.jpg"},
		{"no picture", `<html><head><title>x</title></head><body><p>text</p><img src="/icon.png"></body></html>`, ""},
		{"not http", `<meta property="og:image" content="javascript:alert(1)"><meta property="og:image" content="ftp://x/y.jpg">`, ""},
	}
	for _, c := range cases {
		if got := PageImage([]byte(c.page), base); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// a page cut short in the middle of a tag still gives what came before
	cut := `<meta property="og:image" content="/ok.jpg"><img src="/b.jpg" wid`
	if got := PageImage([]byte(cut), base); got != "https://pub.example/ok.jpg" {
		t.Errorf("cut page: %q", got)
	}
}

func testPNG(w, h int) []byte {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			m.Set(x, y, color.NRGBA{uint8(x % 256), uint8(y % 256), 120, 255})
		}
	}
	var b bytes.Buffer
	png.Encode(&b, m)
	return b.Bytes()
}

func TestThumbnail(t *testing.T) {
	check := func(name string, data []byte, w, h int) {
		th, err := Thumbnail(data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(th))
		if err != nil || format != "jpeg" || cfg.Width != w || cfg.Height != h {
			t.Fatalf("%s: %s %dx%d (%v), want jpeg %dx%d", name, format, cfg.Width, cfg.Height, err, w, h)
		}
		if len(th) > MaxThumbBytes {
			t.Fatalf("%s: %d bytes", name, len(th))
		}
	}
	check("wide png", testPNG(1600, 900), 640, 360)
	check("tall png", testPNG(600, 1200), 240, 480)
	check("small enough, not enlarged", testPNG(300, 200), 300, 200)
	webp, err := os.ReadFile("testdata/card.webp")
	if err != nil {
		t.Fatal(err)
	}
	check("webp", webp, 320, 180)
	var jb bytes.Buffer
	jpeg.Encode(&jb, image.NewRGBA(image.Rect(0, 0, 2000, 1500)), nil)
	check("jpeg", jb.Bytes(), 640, 480)

	if _, err := Thumbnail(testPNG(64, 64)); !errors.Is(err, ErrSmallImage) {
		t.Errorf("icon: %v", err)
	}
	if _, err := Thumbnail([]byte("<html>not a picture</html>")); err == nil {
		t.Error("html accepted as a picture")
	}
	// a GIF whose header claims 30000 x 30000 is refused before anything is decoded
	gif := append([]byte("GIF89a"), make([]byte, 7)...)
	binary.LittleEndian.PutUint16(gif[6:], 30000)
	binary.LittleEndian.PutUint16(gif[8:], 30000)
	if _, err := Thumbnail(gif); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("huge gif: %v", err)
	}
}

func TestImageCache(t *testing.T) {
	c := ImageCache{Dir: t.TempDir(), MaxTotal: 10_000}
	var names []string
	for i := 0; i < 5; i++ {
		n, err := c.Put(fmt.Sprintf("https://x/%d.jpg", i), bytes.Repeat([]byte{byte(i)}, 3000))
		if err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(time.Duration(i-10) * time.Minute) // the first written is the oldest
		os.Chtimes(filepath.Join(c.Dir, n), past, past)
		names = append(names, n)
	}
	// 15 000 bytes written into a 10 000 byte cache: the oldest went, the newest stayed
	var total int64
	ents, _ := os.ReadDir(c.Dir)
	for _, e := range ents {
		info, _ := e.Info()
		total += info.Size()
	}
	if total > c.MaxTotal || c.Has(names[0]) || !c.Has(names[4]) {
		t.Fatalf("after eviction: %d bytes, first kept %v, last kept %v", total, c.Has(names[0]), c.Has(names[4]))
	}
	if ThumbName("https://x/1.jpg") != names[1] {
		t.Error("names are not stable")
	}
	for _, bad := range []string{"../etc/passwd", "x.jpg", names[0] + "/..", strings.ToUpper(names[0])} {
		if c.Path(bad) != "" {
			t.Errorf("Path(%q) accepted", bad)
		}
	}
	if _, err := c.Put("https://x/big.jpg", make([]byte, MaxThumbBytes+1)); err == nil {
		t.Error("oversized thumbnail stored")
	}
}

// ---- the fetcher, on a throwaway database and an httptest site

type picSite struct {
	*httptest.Server
	hits atomic.Int64
	pics atomic.Int64
}

func newPicSite(t *testing.T) *picSite {
	s := &picSite{}
	photo := testPNG(800, 450)
	icon := testPNG(32, 32)
	huge := strings.Repeat("<p>filler paragraph of a very long page</p>\n", 8000) // ~350 KB
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		html := func(body string) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, body)
		}
		switch r.URL.Path {
		case "/og":
			html(`<html><head><meta property="og:image" content="/pics/photo.png"></head><body>story</body></html>`)
		case "/redirect":
			http.Redirect(w, r, "/sub/landing", http.StatusFound)
		case "/sub/landing":
			html(`<html><body><article><img src="photo2.png" width="800"></article></body></html>`)
		case "/plain":
			html(`<html><head><title>no picture</title></head><body><p>words</p></body></html>`)
		case "/iconpage":
			html(`<meta property="og:image" content="/pics/icon.png">`)
		case "/huge":
			html("<html><head><title>long</title></head><body>" + huge + `<img src="/pics/photo.png"></body></html>`)
		case "/publisher/story":
			html(`<meta name="twitter:image" content="/pics/photo.png">`)
		case "/pics/photo.png", "/sub/photo2.png", "/feedpic.png":
			s.pics.Add(1)
			w.Header().Set("Content-Type", "image/png")
			w.Write(photo)
		case "/pics/icon.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(icon)
		case "/direct.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(photo)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func imgDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	if _, err := pool.Exec(ctx, "INSERT INTO rss_feeds(id, url, title) VALUES (1, 'http://f/rss', 'F')"); err != nil {
		t.Fatal(err)
	}
	return pool
}

type imgRow struct {
	Image, Resolved, Thumb, Note *string
	Checked                      *time.Time
}

func readImgRow(t *testing.T, pool *pgxpool.Pool, id int64) imgRow {
	var r imgRow
	if err := pool.QueryRow(context.Background(), "SELECT image, resolved_link, image_thumb, image_note, image_checked FROM rss_items WHERE id=$1", id).
		Scan(&r.Image, &r.Resolved, &r.Thumb, &r.Note, &r.Checked); err != nil {
		t.Fatal(err)
	}
	return r
}

func str(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func TestImageFetcher(t *testing.T) {
	ImageFetchPublicOnly = false
	t.Cleanup(func() { ImageFetchPublicOnly = true })
	site := newPicSite(t)
	pool := imgDB(t)
	ctx := context.Background()
	u := site.URL
	if _, err := pool.Exec(ctx, `INSERT INTO rss_items(id, feed_id, guid, title, link, image, published) VALUES
		(1, 1, 'a', 'og', $1 || '/og', NULL, '2026-11-20'),
		(2, 1, 'b', 'redirected page', $1 || '/redirect', NULL, '2026-11-19'),
		(3, 1, 'c', 'no picture', $1 || '/plain', NULL, '2026-11-18'),
		(4, 1, 'd', 'feed picture', $1 || '/plain', $1 || '/feedpic.png', '2026-11-17'),
		(5, 1, 'e', 'google news', $1 || '/news.google.com/rss/articles/CBMi', NULL, '2026-11-16'),
		(6, 1, 'f', 'only an icon', $1 || '/iconpage', NULL, '2026-11-15'),
		(7, 1, 'g', 'huge page', $1 || '/huge', NULL, '2026-11-14'),
		(8, 1, 'h', 'link is a picture', $1 || '/direct.png', NULL, '2026-11-13'),
		(9, 1, 'i', 'gone', $1 || '/gone', NULL, '2026-11-12'),
		(10, 1, 'j', 'no link', NULL, NULL, '2026-11-11')`, u); err != nil {
		t.Fatal(err)
	}
	var resolves atomic.Int64
	f := &ImageFetcher{Cache: ImageCache{Dir: t.TempDir(), MaxTotal: 50 << 20}, HostGap: time.Millisecond,
		Resolve: func(_ context.Context, link string) (string, error) {
			resolves.Add(1)
			if !strings.Contains(link, "/news.google.com/rss/articles/CBMi") {
				return "", nil
			}
			return u + "/publisher/story", nil
		}}
	run, err := f.Run(ctx, pool, ImageOpts{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	// 9 items with something to look at (item 10 has neither link nor picture)
	if run.Checked != 9 || run.Cached != 5 || run.Found != 3 || run.None != 3 || run.Failed != 1 || run.Resolved != 1 {
		t.Fatalf("run: %+v", run)
	}
	want := map[int64][2]string{ // image, note
		1: {u + "/pics/photo.png", "<nil>"},
		2: {u + "/sub/photo2.png", "<nil>"}, // relative to where the redirect ended
		3: {"<nil>", NoteNone},
		4: {u + "/feedpic.png", "<nil>"},
		5: {u + "/pics/photo.png", "<nil>"},
		6: {"<nil>", NoteNone}, // an icon is not a card picture
		7: {"<nil>", NoteNone}, // the picture is past the first 256 KB
		8: {u + "/direct.png", "<nil>"},
	}
	for id, w := range want {
		r := readImgRow(t, pool, id)
		if str(r.Image) != w[0] || str(r.Note) != w[1] || r.Checked == nil {
			t.Errorf("item %d: image %s note %s checked %v, want %v", id, str(r.Image), str(r.Note), r.Checked, w)
		}
		if (w[0] != "<nil>") != (r.Thumb != nil) {
			t.Errorf("item %d: thumb %s", id, str(r.Thumb))
		}
		if r.Thumb != nil && !f.Cache.Has(*r.Thumb) {
			t.Errorf("item %d: thumbnail file missing", id)
		}
	}
	if r := readImgRow(t, pool, 5); str(r.Resolved) != u+"/publisher/story" {
		t.Errorf("google news: resolved_link %s", str(r.Resolved))
	}
	if r := readImgRow(t, pool, 9); r.Note == nil || !strings.Contains(*r.Note, "HTTP 404") {
		t.Errorf("gone: note %s", str(r.Note))
	}
	// items 1 and 5 share a picture: downloaded once
	if n := site.pics.Load(); n != 3 {
		t.Errorf("picture downloads: %d, want 3", n)
	}
	// a second run fetches nothing: pictures are cached, pages without one wait RetryDays, errors a day
	before := site.hits.Load()
	run, err = f.Run(ctx, pool, ImageOpts{Limit: 50})
	if err != nil || run.Checked != 0 || site.hits.Load() != before || resolves.Load() != 1 {
		t.Fatalf("second run: %+v %v, %d new requests", run, err, site.hits.Load()-before)
	}
	// after RetryDays the page without a picture is asked again (and only it)
	pool.Exec(ctx, "UPDATE rss_items SET image_checked = now() - interval '8 days' WHERE id = 3")
	pool.Exec(ctx, "UPDATE rss_items SET image_checked = now() - interval '2 days' WHERE id = 6")
	pool.Exec(ctx, "UPDATE rss_items SET image_checked = now() - interval '2 days' WHERE id = 9")
	run, err = f.Run(ctx, pool, ImageOpts{Limit: 50})
	if err != nil || run.Checked != 2 || run.None != 1 || run.Failed != 1 {
		t.Fatalf("retry run: %+v %v", run, err)
	}
}

func TestImageFetcherBounded(t *testing.T) {
	ImageFetchPublicOnly = false
	t.Cleanup(func() { ImageFetchPublicOnly = true })
	site := newPicSite(t)
	pool := imgDB(t)
	ctx := context.Background()
	for i := 1; i <= 12; i++ {
		pool.Exec(ctx, `INSERT INTO rss_items(id, feed_id, guid, title, link, published) VALUES ($1, 1, $2, 't', $3, $4)`,
			i, fmt.Sprint(i), site.URL+"/plain", time.Date(2026, 11, i, 0, 0, 0, 0, time.UTC))
	}
	f := &ImageFetcher{Cache: ImageCache{Dir: t.TempDir()}, HostGap: time.Millisecond}
	run, err := f.Run(ctx, pool, ImageOpts{Limit: 5})
	if err != nil || run.Checked != 5 {
		t.Fatalf("%+v %v", run, err)
	}
	// newest first
	var ids []int64
	rows, _ := pool.Query(ctx, "SELECT id FROM rss_items WHERE image_checked IS NOT NULL ORDER BY id")
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	if fmt.Sprint(ids) != "[8 9 10 11 12]" {
		t.Fatalf("checked %v", ids)
	}
	// only the given ids
	run, _ = f.Run(ctx, pool, ImageOpts{IDs: []int64{2, 3}, Limit: 30})
	if run.Checked != 2 {
		t.Fatalf("ids run: %+v", run)
	}
	// the deadline stops a run between items
	f.Deadline = time.Nanosecond
	run, _ = f.Run(ctx, pool, ImageOpts{Limit: 30})
	if run.Checked > 1 || !run.Left {
		t.Fatalf("deadline run: %+v", run)
	}
}

func TestImageFetcherHostPace(t *testing.T) {
	ImageFetchPublicOnly = false
	t.Cleanup(func() { ImageFetchPublicOnly = true })
	var times []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		times = append(times, time.Now())
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<p>none</p>")
	}))
	t.Cleanup(srv.Close)
	pool := imgDB(t)
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		pool.Exec(ctx, `INSERT INTO rss_items(id, feed_id, guid, title, link) VALUES ($1, 1, $2, 't', $3)`, i, fmt.Sprint(i), srv.URL+"/p")
	}
	f := &ImageFetcher{Cache: ImageCache{Dir: t.TempDir()}, HostGap: 150 * time.Millisecond}
	if _, err := f.Run(ctx, pool, ImageOpts{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	if len(times) != 3 {
		t.Fatalf("%d requests", len(times))
	}
	for i := 1; i < len(times); i++ {
		if d := times[i].Sub(times[i-1]); d < 140*time.Millisecond {
			t.Errorf("requests %d and %d only %v apart", i-1, i, d)
		}
	}
}

func TestImageFetcherPrivateAddresses(t *testing.T) {
	// ImageFetchPublicOnly stays on: the httptest server is on 127.0.0.1 and must never be asked
	site := newPicSite(t)
	pool := imgDB(t)
	ctx := context.Background()
	pool.Exec(ctx, `INSERT INTO rss_items(id, feed_id, guid, title, link, image) VALUES
		(1, 1, 'a', 'page', $1 || '/og', NULL), (2, 1, 'b', 'feed pic', NULL, $1 || '/feedpic.png'),
		(3, 1, 'c', 'localhost', 'http://localhost:1/x', NULL), (4, 1, 'd', 'lan', 'http://192.168.1.10/x', NULL),
		(5, 1, 'e', 'metadata', 'http://169.254.169.254/latest/meta-data/', NULL), (6, 1, 'f', 'v6', 'http://[::1]:1/x', NULL)`, site.URL)
	f := &ImageFetcher{Cache: ImageCache{Dir: t.TempDir()}, HostGap: time.Millisecond}
	run, err := f.Run(ctx, pool, ImageOpts{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if run.Failed != 6 || run.Cached != 0 || site.hits.Load() != 0 {
		t.Fatalf("%+v, %d requests reached the private server", run, site.hits.Load())
	}
	if r := readImgRow(t, pool, 1); r.Note == nil || !strings.Contains(*r.Note, "not a public address") {
		t.Errorf("note %s", str(r.Note))
	}
	// what get() lets through is checked again at the connection (a DNS answer or a redirect to a private address)
	c := imageClient()
	resp, err := c.Get(site.URL + "/og") // literal 127.0.0.1 straight to the client: the dialer refuses it
	if err == nil {
		resp.Body.Close()
		t.Fatal("the client connected to 127.0.0.1")
	}
	if !errors.Is(err, ErrPrivateAddress) {
		t.Errorf("dial error: %v", err)
	}
}
