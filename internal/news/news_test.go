package news

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

const rssFeed = `<?xml version="1.0"?><rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/"
 xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><title>T</title>
<item><title>A &amp;amp; B</title><link>https://x.test/a</link><guid>g-a</guid><dc:creator>Jo Writer</dc:creator>
<pubDate>Tue, 25 Nov 2026 10:00:00 +0100</pubDate><description>&lt;p&gt;Short&lt;/p&gt;</description>
<content:encoded><![CDATA[<p>Short</p><script>x()</script><ul><li>one</li><li>two</li></ul>]]></content:encoded></item>
<item><title>No guid</title><link>https://x.test/b</link><description>b</description></item>
</channel></rss>`

const bloggerAtom = `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Blog</title>
<entry><id>tag:blogger.com,1999:post-1</id><published>2026-11-20T08:30:00.000-05:00</published>
<title type="text">Post</title><content type="html">&lt;p&gt;Body text&amp;nbsp;here&lt;/p&gt;</content>
<link rel="alternate" type="text/html" href="https://blog.test/p1"/><author><name>Kev</name></author></entry></feed>`

func TestParseMatchesRSSPyRules(t *testing.T) {
	items, err := Parse([]byte(rssFeed))
	if err != nil || len(items) != 2 {
		t.Fatalf("%v %d", err, len(items))
	}
	a := items[0]
	if a.GUID != "g-a" || a.Title != "A & B" || *a.Link != "https://x.test/a" || *a.Author != "Jo Writer" {
		t.Fatalf("item a: %+v", a)
	}
	if a.Published.Format("2006-01-02T15:04:05Z07:00") != "2026-11-25T09:00:00Z" {
		t.Fatalf("published %v", a.Published)
	}
	if a.Summary != "Short" || a.Content != "Short\n\n• one\n\n• two" {
		t.Fatalf("summary %q content %q", a.Summary, a.Content)
	}
	if items[1].GUID != "https://x.test/b" || items[1].Published != nil {
		t.Fatalf("guid falls back to the link: %+v", items[1])
	}
	b, _ := Parse([]byte(bloggerAtom))
	if len(b) != 1 || b[0].Summary != "Body text here" || b[0].Content != "" || *b[0].Author != "Kev" {
		t.Fatalf("blogger atom: content becomes the summary: %+v", b)
	}
}

func TestRefreshStoresNewItemsOnceAndRecordsErrors(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	c, _ := pool.Acquire(ctx)
	db.Apply(ctx, c.Conn(), migrations.FS, 1024, "")
	c.Release()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gone" || r.URL.Path == "/" { // the home page has no feed to rediscover
			http.Error(w, "nope", 404)
			return
		}
		hits++
		if r.Header.Get("User-Agent") != UA {
			t.Errorf("user agent %q", r.Header.Get("User-Agent"))
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Write([]byte(rssFeed))
	}))
	defer srv.Close()
	var ok, gone int64
	pool.QueryRow(ctx, "INSERT INTO rss_feeds(url, title) VALUES($1, 'ok') RETURNING id", srv.URL+"/feed").Scan(&ok)
	pool.QueryRow(ctx, "INSERT INTO rss_feeds(url, title) VALUES($1, 'gone') RETURNING id", srv.URL+"/gone").Scan(&gone)

	res, err := Refresh(ctx, pool, nil, true, 2)
	if err != nil || res.Feeds != 2 || res.New != 2 || len(res.Errors) != 1 || res.Errors[0][1] != "Nothing found at this address." {
		t.Fatalf("first refresh: %+v %v", res, err)
	}
	// not due again yet; forcing a refresh sends the ETag and gets 304: nothing new, nothing duplicated
	if res, _ = Refresh(ctx, pool, nil, true, 2); res.Feeds != 0 {
		t.Fatalf("feeds were not due: %+v", res)
	}
	res, _ = Refresh(ctx, pool, []int64{ok}, false, 2)
	var n int
	var lastErr *string
	pool.QueryRow(ctx, "SELECT count(*) FROM rss_items").Scan(&n)
	pool.QueryRow(ctx, "SELECT last_error FROM rss_feeds WHERE id=$1", gone).Scan(&lastErr)
	if res.New != 0 || n != 2 || hits != 2 || lastErr == nil {
		t.Fatalf("second refresh new=%d items=%d hits=%d err=%v", res.New, n, hits, lastErr)
	}
	var img *string
	pool.QueryRow(ctx, "SELECT image FROM rss_items WHERE guid='g-a'").Scan(&img)
	if img != nil {
		t.Fatalf("no picture in the feed, none stored: %v", *img)
	}
	ids, err := Store(ctx, pool, ok, []Item{{GUID: "pic", Title: "P", Image: &[]string{"https://img.test/p.jpg"}[0]}})
	pool.QueryRow(ctx, "SELECT image FROM rss_items WHERE guid='pic'").Scan(&img)
	if err != nil || len(ids) != 1 || img == nil || *img != "https://img.test/p.jpg" {
		t.Fatalf("stored image %v %v %v", ids, err, img)
	}
}

const imageFeed = `<?xml version="1.0"?><rss version="2.0" xmlns:media="http://search.yahoo.com/mrss/"
 xmlns:content="http://purl.org/rss/1.0/modules/content/"><channel><title>T</title>
<item><title>thumb</title><guid>t1</guid><media:thumbnail url="https://img.test/thumb.jpg" width="150"/>
<media:content url="https://img.test/big.jpg" medium="image"/><description>&lt;img src="https://img.test/inline.jpg"&gt;</description></item>
<item><title>content</title><guid>t2</guid><media:content url="https://vid.test/v.mp4" medium="video"/>
<media:content url="https://img.test/big2.jpg" type="image/jpeg"/></item>
<item><title>group</title><guid>t3</guid><media:group><media:thumbnail url="https://img.test/g.jpg"/></media:group></item>
<item><title>enclosure</title><guid>t4</guid><enclosure url="https://cdn.test/pod.mp3" type="audio/mpeg" length="1"/>
<enclosure url="https://cdn.test/e.png" type="image/png" length="1"/></item>
<item><title>inline</title><guid>t5</guid><description>&lt;p&gt;x&lt;/p&gt;</description>
<content:encoded><![CDATA[<p>hi <img class="a" src='//img.test/c.jpg?a=1&amp;b=2' alt=x></p>]]></content:encoded></item>
<item><title>relative only</title><guid>t6</guid><description>&lt;img src="/local.png"&gt;</description></item>
<item><title>none</title><guid>t7</guid><description>plain</description></item>
</channel></rss>`

func TestParseImages(t *testing.T) {
	items, err := Parse([]byte(imageFeed))
	if err != nil || len(items) != 7 {
		t.Fatalf("%v %d", err, len(items))
	}
	want := []string{"https://img.test/thumb.jpg", "https://img.test/big2.jpg", "https://img.test/g.jpg",
		"https://cdn.test/e.png", "https://img.test/c.jpg?a=1&b=2", "", ""}
	for i, w := range want {
		got := ""
		if items[i].Image != nil {
			got = *items[i].Image
		}
		if got != w {
			t.Errorf("%s: image %q, want %q", items[i].Title, got, w)
		}
	}
	// the other fields are untouched by the image: the inline <img> leaves no text behind
	if items[0].Summary != "" || items[4].Content != "hi" {
		t.Fatalf("summary %q content %q", items[0].Summary, items[4].Content)
	}
	b, _ := Parse([]byte(bloggerAtom))
	if b[0].Image != nil {
		t.Fatalf("no picture in the blogger post: %v", *b[0].Image)
	}
}
