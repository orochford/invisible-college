package news

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Card pictures for items whose feed gives none: the article page is fetched (its head only) and its og:image,
// twitter:image or first large <img> taken; Google News links are resolved to the publisher first. The picture
// is downloaded once, shrunk to a card thumbnail and kept in the ImageCache; the page serves it from /news/img/<id>.
// rss_items.image stays the picture's address (the source of record), image_thumb the cached file,
// image_checked/image_note when it was last tried and what came of it ('none': the page has no picture, retried
// after RetryDays; anything else: the error, retried after a day).

const (
	PageHeadBytes   = 256 << 10 // the part of an article page read for its picture
	MaxImageBytes   = 8 << 20   // the largest picture downloaded
	ImageFetchTime  = 10 * time.Second
	DefaultHostGap  = 1500 * time.Millisecond
	DefaultRetryDay = 7
	NoteNone        = "none"
	// NoteBlocked starts the note of a picture or page the publisher refused us (HTTP 401/403/451, a bot check
	// that sends a web page instead of the picture, a cookie wall). It is asked again only after RetryDays, with
	// the same honest User-Agent: never with tricks. The card shows its source's tile meanwhile.
	NoteBlocked = "blocked: "
	// PictureAccept is what a picture request accepts: JPEG, PNG or WebP (which we decode) before anything else,
	// so CDNs that negotiate (imgix, Cloudinary, Akamai...) don't send AVIF.
	PictureAccept = "image/jpeg,image/png,image/webp;q=0.9,image/*;q=0.5"
	// NewItemsPerRun bounds the pictures looked for after one news fetch; BackfillPerRun one backfill run.
	NewItemsPerRun = 30
	BackfillPerRun = 100
)

// PictureHTTPError is an HTTP error answer to a page or picture request.
type PictureHTTPError struct {
	Code int
	Host string
}

func (e *PictureHTTPError) Error() string { return fmt.Sprintf("HTTP %d from %s", e.Code, e.Host) }

// Blocked says whether the publisher refused us (rather than the page being gone or the server failing).
func (e *PictureHTTPError) Blocked() bool { return e.Code == 401 || e.Code == 403 || e.Code == 451 }

// IsBlocked says whether err is the publisher refusing us.
func IsBlocked(err error) bool {
	var he *PictureHTTPError
	return errors.Is(err, errBlockedPage) || (errors.As(err, &he) && he.Blocked())
}

// errBlockedPage: a web page where the picture should be (a bot check or hotlink guard), or a cookie wall.
var errBlockedPage = errors.New("blocked")

// noteFor is the image_note for an error: blocked ones start with NoteBlocked (retried after RetryDays).
func noteFor(err error) string {
	if IsBlocked(err) {
		return NoteBlocked + strings.TrimPrefix(err.Error(), "blocked: ")
	}
	return err.Error()
}

// retrySQL is when an item's picture is looked for again: pages without one and publishers that refused us
// after $days days, other errors after a day.
const retrySQL = `(image_checked IS NULL OR image_checked < now() -
		CASE WHEN image_note = 'none' OR image_note LIKE 'blocked:%' THEN make_interval(days => $2) ELSE interval '1 day' END)`

// PendingSQL is the condition (with $1 = retry days) for an item still waiting for its picture.
const PendingSQL = `image_thumb IS NULL AND (link IS NOT NULL OR image IS NOT NULL) AND (image_checked IS NULL OR image_checked < now() -
		CASE WHEN image_note = 'none' OR image_note LIKE 'blocked:%' THEN make_interval(days => $1) ELSE interval '1 day' END)`

// ImageFetchPublicOnly: article pages and pictures are fetched only from public addresses (a feed's link can't
// reach this machine or the local network). Tests turn it off for their httptest servers.
var ImageFetchPublicOnly = true

var nonPublic = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4",
		"240.0.0.0/4", "::/128", "::1/128", "::ffff:0:0/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32",
		"2002::/16", "fc00::/7", "fe80::/10", "ff00::/8"} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// PublicAddr says whether an address is on the public internet.
func PublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// ErrPrivateAddress is a fetch refused because the host is on this machine or the local network.
var ErrPrivateAddress = errors.New("refused: not a public address")

// imageClient is the HTTP client for pages and pictures: a 10 s limit, redirects followed (at most 5), and with
// ImageFetchPublicOnly every connection's peer checked after DNS (so a redirect or a DNS answer can't lead to a
// private address either).
func imageClient() *http.Client {
	d := &net.Dialer{Timeout: ImageFetchTime}
	if ImageFetchPublicOnly {
		d.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			a, err := netip.ParseAddr(strings.SplitN(host, "%", 2)[0])
			if err != nil || !PublicAddr(a) {
				return fmt.Errorf("%w (%s)", ErrPrivateAddress, host)
			}
			return nil
		}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = d.DialContext
	tr.Proxy = nil
	tr.MaxIdleConnsPerHost = 2
	return &http.Client{Timeout: ImageFetchTime, Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return errors.New("redirect to a non-web address")
		}
		return nil
	}}
}

// ImageFetcher looks for and caches card pictures. Zero values are filled in by Run.
type ImageFetcher struct {
	Client    *http.Client
	Cache     ImageCache
	Resolve   func(ctx context.Context, link string) (string, error) // a Google News link to the publisher's URL
	HostGap   time.Duration                                          // the least time between two requests to one host
	RetryDays int                                                    // a page without a picture is asked again after this
	Deadline  time.Duration                                          // a run stops starting new items after this (0: 5 min)
	Icons     *IconCache                                             // when set, each item's site logo is fetched too (for its tile)

	mu      sync.Mutex
	next    map[string]time.Time
	blocked map[string]bool // hosts that refused us in this fetcher's life: not asked again (a run, or a while)
}

// ImageRun is what one run did.
type ImageRun struct {
	Checked  int    `json:"checked"`
	Found    int    `json:"found"`  // pictures found on article pages
	Cached   int    `json:"cached"` // thumbnails stored
	None     int    `json:"none"`   // pages without a picture
	Failed   int    `json:"failed"`
	Resolved int    `json:"resolved"` // Google News links resolved
	Left     bool   `json:"left"`     // stopped by the deadline with items left
	More     bool   `json:"more"`     // there may be more items waiting (a full page, or the deadline)
	Summary  string `json:"summary"`
}

// ImageOpts choose the items: IDs (empty: any item still without a thumbnail, newest first) and at most Limit.
type ImageOpts struct {
	IDs   []int64
	Limit int
}

type imageItem struct {
	id                  int64
	link, resolved, img *string
	title, feedSite     *string
}

// IsGoogleNews says whether a link is a Google News redirect wrapper.
func IsGoogleNews(link string) bool { return strings.Contains(link, "news.google.com/") }

// Run looks for pictures for the chosen items, one item at a time.
func (f *ImageFetcher) Run(ctx context.Context, pool *pgxpool.Pool, o ImageOpts) (ImageRun, error) {
	if f.HostGap == 0 {
		f.HostGap = DefaultHostGap
	}
	if f.RetryDays <= 0 {
		f.RetryDays = DefaultRetryDay
	}
	if f.Deadline <= 0 {
		f.Deadline = 5 * time.Minute
	}
	if f.Cache.Dir == "" {
		f.Cache = DefaultImageCache()
	}
	if o.Limit <= 0 {
		o.Limit = NewItemsPerRun
	}
	ids := o.IDs
	if ids == nil {
		ids = []int64{}
	}
	rows, err := pool.Query(ctx, `SELECT i.id, i.link, i.resolved_link, i.image, i.title, f.site FROM rss_items i
		LEFT JOIN rss_feeds f ON f.id = i.feed_id
		WHERE (cardinality($1::bigint[]) = 0 OR i.id = ANY($1::bigint[]))
		  AND i.image_thumb IS NULL AND (i.link IS NOT NULL OR i.image IS NOT NULL)
		  AND `+strings.ReplaceAll(strings.ReplaceAll(retrySQL, "image_checked", "i.image_checked"), "image_note", "i.image_note")+`
		ORDER BY coalesce(i.published, i.created_at) DESC, i.id DESC LIMIT $3`, ids, f.RetryDays, o.Limit)
	if err != nil {
		return ImageRun{}, err
	}
	var items []imageItem
	for rows.Next() {
		var it imageItem
		if err := rows.Scan(&it.id, &it.link, &it.resolved, &it.img, &it.title, &it.feedSite); err != nil {
			rows.Close()
			return ImageRun{}, err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ImageRun{}, err
	}
	var run ImageRun
	stop := time.Now().Add(f.Deadline)
	for i, it := range items {
		if ctx.Err() != nil {
			return run, ctx.Err()
		}
		if time.Now().After(stop) {
			run.Left = i < len(items)
			break
		}
		f.one(ctx, pool, it, &run)
		if f.Icons != nil { // the site's logo for its tile, while we're at it (once per site)
			if host, _ := ItemSource(deref(it.title), deref(it.link), deref(it.resolved), "", deref(it.feedSite)); host != "" {
				f.Icons.Get(ctx, host)
			}
		}
	}
	run.More = run.Left || len(items) == o.Limit
	run.Summary = fmt.Sprintf("news pictures: %d item(s) checked, %d picture(s) cached (%d found on article pages), "+
		"%d page(s) without a picture, %d failed", run.Checked, run.Cached, run.Found, run.None, run.Failed)
	if run.Left {
		run.Summary += "; time ran out, the rest wait for the next run"
	}
	return run, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// one item: the picture's address (the feed's, or the article page's), then its thumbnail.
func (f *ImageFetcher) one(ctx context.Context, pool *pgxpool.Pool, it imageItem, run *ImageRun) {
	run.Checked++
	img, resolved, note := deref(it.img), deref(it.resolved), ""
	var thumb *string
	fromPage := false
	defer func() {
		var imgArg, resArg, noteArg any
		if img != "" {
			imgArg = img
		}
		if resolved != "" {
			resArg = resolved
		}
		if note != "" {
			noteArg = clip(note, 300)
		}
		pool.Exec(context.WithoutCancel(ctx), `UPDATE rss_items SET image = coalesce(image, $2), resolved_link = coalesce($3, resolved_link),
			image_thumb = $4, image_note = $5, image_checked = now() WHERE id = $1`, it.id, imgArg, resArg, thumb, noteArg)
	}()
	if img == "" {
		page := deref(it.link)
		if IsGoogleNews(page) {
			if resolved == "" && f.Resolve != nil {
				f.pace(ctx, "news.google.com")
				r, err := f.Resolve(ctx, page)
				if err != nil {
					note = "resolving the Google News link: " + noteFor(err)
					run.Failed++
					return
				}
				if r != "" {
					resolved = r
					run.Resolved++
				}
			}
			if resolved == "" {
				note = "the Google News link could not be resolved to the publisher"
				run.Failed++
				return
			}
			page = resolved
		}
		found, isPicture, err := f.pagePicture(ctx, page)
		if err != nil {
			note = noteFor(err)
			run.Failed++
			return
		}
		if found == "" {
			note = NoteNone
			run.None++
			return
		}
		img, fromPage = found, !isPicture
		if fromPage {
			run.Found++
		}
	}
	name, err := f.cachePicture(ctx, img)
	if errors.Is(err, ErrSmallImage) && fromPage {
		note = NoteNone // a page whose only picture is an icon has no picture
		img = ""
		run.Found--
		run.None++
		return
	}
	if err != nil {
		note = noteFor(err)
		run.Failed++
		return
	}
	thumb = &name
	run.Cached++
}

// pace waits until the host may be asked again.
func (f *ImageFetcher) pace(ctx context.Context, host string) {
	host = strings.ToLower(host)
	f.mu.Lock()
	if f.next == nil {
		f.next = map[string]time.Time{}
	}
	now := time.Now()
	at := f.next[host]
	if at.Before(now) {
		at = now
	}
	f.next[host] = at.Add(f.HostGap)
	f.mu.Unlock()
	if d := time.Until(at); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
}

func (f *ImageFetcher) get(ctx context.Context, raw, accept string) (*http.Response, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("not a web address: %.200s", raw)
	}
	if ImageFetchPublicOnly {
		if a, err := netip.ParseAddr(u.Hostname()); err == nil && !PublicAddr(a) {
			return nil, fmt.Errorf("%w (%s)", ErrPrivateAddress, u.Hostname())
		}
		if h := strings.ToLower(u.Hostname()); h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") {
			return nil, fmt.Errorf("%w (%s)", ErrPrivateAddress, h)
		}
	}
	host, site := strings.ToLower(u.Hostname()), strings.ToLower(u.Host)
	f.mu.Lock()
	refused := f.blocked[site]
	f.mu.Unlock()
	if refused {
		return nil, fmt.Errorf("%w: %s refused an earlier request just now", errBlockedPage, host)
	}
	if f.Client == nil {
		f.mu.Lock()
		if f.Client == nil {
			f.Client = imageClient()
		}
		f.mu.Unlock()
	}
	f.pace(ctx, host)
	rctx, cancel := context.WithTimeout(ctx, ImageFetchTime)
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, u.String(), nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("User-Agent", UA)
	req.Header.Set("Accept", accept)
	resp, err := f.Client.Do(req)
	if err != nil {
		cancel()
		if errors.Is(err, ErrPrivateAddress) {
			return nil, ErrPrivateAddress
		}
		return nil, fmt.Errorf("fetching %s: %w", u.Hostname(), unwrapURLErr(err))
	}
	resp.Body = cancelBody{resp.Body, cancel}
	if resp.StatusCode >= 400 {
		resp.Body.Close()
		he := &PictureHTTPError{Code: resp.StatusCode, Host: u.Hostname()}
		if he.Blocked() { // respected: this host is not asked again by this fetcher
			f.mu.Lock()
			if f.blocked == nil {
				f.blocked = map[string]bool{}
			}
			f.blocked[site] = true
			f.mu.Unlock()
		}
		return nil, he
	}
	return resp, nil
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelBody) Close() error { err := c.ReadCloser.Close(); c.cancel(); return err }

func unwrapURLErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// pagePicture reads the head of an article page and returns the picture it advertises; when the link is
// itself a picture, its own address (isPicture).
func (f *ImageFetcher) pagePicture(ctx context.Context, page string) (pic string, isPicture bool, err error) {
	resp, err := f.get(ctx, page, "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5")
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if h := strings.ToLower(resp.Request.URL.Hostname()); strings.HasPrefix(h, "consent.") || strings.HasPrefix(h, "guce.") {
		return "", false, fmt.Errorf("%w: %s asks for cookie consent before the article", errBlockedPage, h)
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "image/") {
		return resp.Request.URL.String(), true, nil
	}
	if ct != "" && !strings.Contains(ct, "html") && !strings.Contains(ct, "xml") && ct != "text/plain" {
		return "", false, nil // a PDF, a video...: no picture of its own
	}
	head, err := io.ReadAll(io.LimitReader(resp.Body, PageHeadBytes))
	if err != nil && len(head) == 0 {
		return "", false, fmt.Errorf("reading %s: %w", resp.Request.URL.Hostname(), err)
	}
	return PageImage(head, resp.Request.URL.String()), false, nil // relative to where the redirects ended
}

// cachePicture downloads a picture (at most MaxImageBytes), makes its thumbnail and stores it.
func (f *ImageFetcher) cachePicture(ctx context.Context, img string) (string, error) {
	name := ThumbName(img)
	if f.Cache.Has(name) { // another item (or another research area) has it already
		return name, nil
	}
	resp, err := f.get(ctx, FullSizeURL(img), PictureAccept)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); strings.Contains(ct, "html") {
		// a bot check or hotlink guard answering for the picture
		return "", fmt.Errorf("%w: %s sent a web page instead of the picture", errBlockedPage, resp.Request.URL.Hostname())
	}
	data, err := readPicture(resp)
	if err != nil {
		return "", err
	}
	th, err := Thumbnail(data)
	if err != nil {
		if errors.Is(err, ErrUnsupportedImage) && sniffUnsupported(data) == "a web page" {
			return "", fmt.Errorf("%w: %s sent a web page instead of the picture", errBlockedPage, resp.Request.URL.Hostname())
		}
		return "", err
	}
	return f.Cache.Put(img, th)
}

// readPicture reads a picture answer, at most MaxImageBytes.
func readPicture(resp *http.Response) ([]byte, error) {
	if resp.ContentLength > MaxImageBytes {
		return nil, fmt.Errorf("picture too large (%d MB)", resp.ContentLength>>20)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxImageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("downloading the picture: %w", err)
	}
	if len(data) > MaxImageBytes {
		return nil, fmt.Errorf("picture larger than %d MB", MaxImageBytes>>20)
	}
	return data, nil
}
