package sourcecheck

// The routes a page's text can come from and the chain that tries them (dixie/sourcecheck/fetchers.py): stored
// text, Bluesky's public API, a direct fetch behind the fetch guard, and host-supplied routes (Bright Data).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/html/charset"
)

const (
	LastingFailureDays = 7
	MaxRedirects       = 5
)

// UserAgent is the direct fetcher's User-Agent, as Python sends it.
const UserAgent = "dixie-flatline/0.1 (personal research tool)"

// FetchOpts are a fetch's arguments.
type FetchOpts struct {
	Timeout   float64
	MaxBytes  int
	Article   *ArticleRef
	Summary   *string
	TitleHint *string
}

// Fetcher is one route.
type Fetcher interface {
	Name() string
	Available() bool
	Fetch(ctx context.Context, url string, o FetchOpts) *Capture
}

// applier is an optional route predicate (Bluesky serves bsky.app posts only).
type applier interface{ Applies(url string) bool }

func hashOf(text *string) *string {
	if text == nil || *text == "" {
		return nil
	}
	return sha256p(text)
}

func msSince(t time.Time) int { return int(time.Since(t).Milliseconds()) }

// finish is fetchers._finish: extract and classify a fetched page into the capture.
func finish(cap *Capture, html, markdown *string, titleHint, summary *string, capChars int) *Capture {
	if html != nil && *html != "" {
		cap.HTMLHash = hashOf(html)
		got := ExtractHTML(*html)
		if got.Error != "" {
			cap.setErr(got.Error)
			cap.Quality = "unchecked"
			return cap
		}
		cap.Extractor, cap.ExtractorVersion = sp(got.Extractor), sp(got.ExtractorVersion)
		cap.PageTitle = got.Title
		if cap.PageTitle == nil {
			cap.PageTitle = titleHint
		}
		cap.FullText, cap.BodyText = got.Full, got.Body
		if cap.FullText != nil {
			cap.Regions = MarkRegions(*cap.FullText, deref(cap.PageTitle))
		}
	} else if markdown != nil {
		cap.Extractor, cap.ExtractorVersion = sp("markdown"), sp(ExtractorVersion)
		cap.FullText = spOrNil(pyStrip(strings.ReplaceAll(*markdown, "\x00", "")))
		if cap.FullText != nil {
			var first *string
			for _, ln := range strings.Split(*cap.FullText, "\n") {
				if pyStrip(ln) != "" {
					first = sp(pyStrip(strings.Trim(ln, "# ")))
					break
				}
			}
			cap.PageTitle = titleHint
			if cap.PageTitle == nil || *cap.PageTitle == "" {
				cap.PageTitle = first
			}
			body, reg := BodyFromMarkdown(*cap.FullText, deref(cap.PageTitle))
			cap.BodyText = &body
			cap.Regions = reg
		}
	}
	text := firstNonEmpty(deref(cap.FullText), deref(cap.BodyText))
	title := firstNonEmpty(deref(titleHint), deref(cap.PageTitle))
	cap.Quality = Classify(text, title, deref(summary), capChars)
	bodyLen := runeLen(pyStrip(deref(cap.BodyText)))
	if UsableQualities[cap.Quality] && bodyLen < MinShortUsableChars {
		cap.Quality = "short"
	} else if cap.Quality == "usable" && bodyLen < MinChars {
		cap.Quality = "short_usable"
	}
	cap.BodyHash = hashOf(cap.BodyText)
	cap.Chars = bodyLen
	if cap.Quality == "missing" && deref(cap.FullText) != "" && deref(cap.BodyText) == "" && cap.Error == nil {
		cap.setErr("extractor found no article text (navigation, paywall or consent page)")
	}
	return cap
}

// ---------------------------------------------------------------- stored text

// StoredFetcher reads the text the host holds for the article.
type StoredFetcher struct{ Host Host }

func (StoredFetcher) Name() string    { return "stored" }
func (StoredFetcher) Available() bool { return true }

func (f StoredFetcher) Fetch(ctx context.Context, url string, o FetchOpts) *Capture {
	started := time.Now()
	cap := newCapture(url, "stored")
	if o.Article == nil {
		cap.setErr("no article for this url")
		cap.Quality = "missing"
		return cap
	}
	text, err := f.Host.StoredText(ctx, o.Article)
	if err != nil || text == nil || *text == "" {
		cap.setErr("no stored text")
		cap.Quality = "missing"
		return cap
	}
	h := head(*text, 2000)
	if strings.Contains(h, "<") && strings.Contains(h, ">") && strings.Contains(*text, "</") {
		finish(cap, text, nil, o.Article.Title, o.Summary, 0)
	} else {
		finish(cap, nil, text, o.Article.Title, o.Summary, 65_000)
	}
	if cap.Extractor == nil || *cap.Extractor == "" {
		cap.Extractor = sp("stored")
	}
	cap.CostMS = msSince(started)
	return cap
}

// ---------------------------------------------------------------- direct fetch

// Response is what a transport got: (status, final_url, html, markdown, headers).
type Response struct {
	Status      *int
	FinalURL    string
	HTML        *string
	Markdown    *string
	ContentType string
}

// Transport fetches one URL.
type Transport func(ctx context.Context, url string, timeout float64, maxBytes int) (Response, error)

// TransportError is an error with Python's exception class name, which the fetcher records ("ConnectError: …").
type TransportError struct{ Name, Msg string }

func (e *TransportError) Error() string { return e.Name + ": " + e.Msg }

// errName is type(e).__name__ and str(e) for a transport error, the way httpx names them.
func errName(err error) (string, string) {
	var te *TransportError
	if errors.As(err, &te) {
		return te.Name, te.Msg
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() || errors.Is(err, context.DeadlineExceeded) {
		return "ReadTimeout", "timed out"
	}
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Op == "dial" {
		return "ConnectError", oe.Err.Error()
	}
	var de *net.DNSError
	if errors.As(err, &de) {
		return "ConnectError", de.Error()
	}
	return "TransportError", err.Error()
}

var errTooManyRedirects = &TransportError{"TooManyRedirects", "Exceeded maximum allowed redirects."}

// HTTPTransport is fetchers.httpx_transport: the User-Agent and Accept headers, at most five redirects, at most
// maxBytes read, non-HTML content refused (status and URL kept), the body decoded by the header's charset.
func HTTPTransport(ctx context.Context, u string, timeout float64, maxBytes int) (Response, error) {
	d := time.Duration(timeout * float64(time.Second))
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: d}).DialContext,
			TLSHandshakeTimeout:   d,
			ResponseHeaderTimeout: d,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > MaxRedirects {
				return errTooManyRedirects
			}
			return nil
		},
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Response{}, &TransportError{"UnsupportedProtocol", err.Error()}
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errTooManyRedirects) {
			return Response{}, errTooManyRedirects
		}
		return Response{}, err
	}
	defer resp.Body.Close()
	status := resp.StatusCode
	final := resp.Request.URL.String()
	ctype := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	if ctype != "" && !(strings.HasPrefix(ctype, "text/") || strings.Contains(ctype, "html") || strings.HasSuffix(ctype, "+xml")) {
		return Response{Status: &status, FinalURL: final, ContentType: ctype}, nil
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)))
	if err != nil && len(buf) == 0 {
		return Response{}, err
	}
	text := decodeBody(buf, resp.Header.Get("Content-Type"))
	return Response{Status: &status, FinalURL: final, HTML: &text, ContentType: ctype}, nil
}

func decodeBody(b []byte, contentType string) string {
	name := ""
	for _, part := range strings.Split(contentType, ";") {
		if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok && strings.EqualFold(k, "charset") {
			name = strings.Trim(v, `"' `)
		}
	}
	if name != "" && !strings.EqualFold(name, "utf-8") && !strings.EqualFold(name, "utf8") {
		if enc, _ := charset.Lookup(name); enc != nil {
			if out, err := enc.NewDecoder().Bytes(b); err == nil {
				return string(out)
			}
		}
	}
	return decodeReplace(b)
}

// DirectFetcher fetches the page itself, behind the guard.
type DirectFetcher struct {
	Transport Transport
	Guard     func(ctx context.Context, url string) (bool, string)
}

func (DirectFetcher) Name() string    { return "direct" }
func (DirectFetcher) Available() bool { return true }

func (f DirectFetcher) Fetch(ctx context.Context, u string, o FetchOpts) *Capture {
	started := time.Now()
	cap := newCapture(u, "direct")
	guard := f.Guard
	if guard == nil {
		guard = func(ctx context.Context, u string) (bool, string) { return FetchAllowed(ctx, u, true) }
	}
	if ok, why := guard(ctx, u); !ok {
		cap.setErr("not fetched: " + why)
		cap.Quality = "missing"
		return cap
	}
	tr := f.Transport
	if tr == nil {
		tr = HTTPTransport
	}
	resp, err := tr(ctx, u, o.Timeout, o.MaxBytes)
	if err != nil {
		name, msg := errName(err)
		cap.setErr(head(Redact(name+": "+msg), 300))
		cap.Retryable = strings.Contains(name, "Timeout") || strings.Contains(name, "Connect") || strings.Contains(name, "Read")
		cap.Quality = "missing"
		cap.CostMS = msSince(started)
		return cap
	}
	cap.Status = resp.Status
	cap.FinalURL = spOrNil(resp.FinalURL)
	st := 0
	if resp.Status != nil {
		st = *resp.Status
	}
	switch {
	case resp.HTML == nil && resp.Markdown == nil:
		ct := resp.ContentType
		if ct == "" {
			ct = "unknown type"
		}
		cap.setErr("not a web page (" + ct + ")")
		cap.Quality = "missing"
	case st >= 400:
		cap.setErr(fmt.Sprintf("HTTP %d", st))
		cap.Retryable = st == 429 || st == 500 || st == 502 || st == 503 || st == 504
		finish(cap, resp.HTML, resp.Markdown, o.TitleHint, o.Summary, 0)
		if UsableQualities[cap.Quality] {
			cap.Quality = "missing"
		}
	default:
		finish(cap, resp.HTML, resp.Markdown, o.TitleHint, o.Summary, 0)
	}
	cap.CostMS = msSince(started)
	return cap
}

// ---------------------------------------------------------------- Bluesky

var bskyPost = regexp.MustCompile(`^https?://bsky\.app/profile/([^/]+)/post/([A-Za-z0-9]+)`)

// BskyTransport returns a post thread as decoded JSON: {status, thread}.
type BskyTransport func(ctx context.Context, url string, timeout float64) (*Obj, error)

// BskyAPI is fetchers.bsky_transport: the thread from public.api.bsky.app (no key, no login).
func BskyAPI(ctx context.Context, u string, timeout float64) (*Obj, error) {
	m := bskyPost.FindStringSubmatch(u)
	if m == nil {
		return nil, &TransportError{"ValueError", "not a bsky.app post url"}
	}
	handle, rkey := m[1], m[2]
	client := &http.Client{Timeout: time.Duration(timeout * float64(time.Second))}
	get := func(endpoint string, q url.Values) (int, *Obj, error) {
		resp, err := client.Get("https://public.api.bsky.app/xrpc/" + endpoint + "?" + q.Encode())
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if resp.StatusCode == 404 {
			return 404, nil, nil
		}
		if resp.StatusCode >= 400 {
			return resp.StatusCode, nil, &TransportError{"HTTPStatusError", fmt.Sprintf("Client error '%d' for url", resp.StatusCode)}
		}
		v, err := DecodeOrdered(b)
		if err != nil {
			return resp.StatusCode, nil, &TransportError{"JSONDecodeError", err.Error()}
		}
		o, _ := v.(*Obj)
		return resp.StatusCode, o, nil
	}
	did := handle
	if !strings.HasPrefix(handle, "did:") {
		st, o, err := get("com.atproto.identity.resolveHandle", url.Values{"handle": {handle}})
		if err != nil {
			return nil, err
		}
		if st == 404 {
			return nil, &TransportError{"HTTPStatusError", "Client error '404 Not Found'"}
		}
		did, _ = o.Get("did").(string)
	}
	st, o, err := get("app.bsky.feed.getPostThread", url.Values{"uri": {"at://" + did + "/app.bsky.feed.post/" + rkey},
		"depth": {"0"}, "parentHeight": {"0"}})
	if err != nil {
		return nil, err
	}
	if st == 404 {
		return O("status", int64(404)), nil
	}
	th, _ := o.Get("thread").(*Obj)
	if th == nil {
		th = &Obj{}
	}
	return O("status", int64(200), "thread", th), nil
}

// BlueskyFetcher reads a Bluesky post's own text from the public API.
type BlueskyFetcher struct{ Transport BskyTransport }

func (BlueskyFetcher) Name() string          { return "bluesky" }
func (BlueskyFetcher) Available() bool       { return true }
func (BlueskyFetcher) Applies(u string) bool { return bskyPost.MatchString(u) }
func objOf(o *Obj, k string) *Obj            { x, _ := o.Get(k).(*Obj); return orEmpty(x) }
func orEmpty(o *Obj) *Obj {
	if o == nil {
		return &Obj{}
	}
	return o
}

func (f BlueskyFetcher) Fetch(ctx context.Context, u string, o FetchOpts) *Capture {
	started := time.Now()
	cap := newCapture(u, "bluesky")
	tr := f.Transport
	if tr == nil {
		tr = BskyAPI
	}
	got, err := tr(ctx, u, max(o.Timeout, 10))
	if err != nil {
		name, msg := errName(err)
		cap.setErr(head(Redact(name+": "+msg), 300))
		cap.Retryable, cap.Quality = true, "missing"
		cap.CostMS = msSince(started)
		return cap
	}
	got = orEmpty(got)
	if s := got.Get("status"); s != nil {
		cap.Status = ip(int(asInt64(s)))
	}
	thread := objOf(got, "thread")
	post := objOf(thread, "post")
	record := objOf(post, "record")
	text := pyStrip(objStr(record, "text"))
	if (cap.Status != nil && *cap.Status == 404) || pyTruthy(thread.Get("notFound")) {
		cap.setErr("HTTP 404 (post not found)")
		cap.Quality = "missing"
		return cap
	}
	if text == "" {
		cap.setErr("post has no text")
		cap.Quality = "missing"
		return cap
	}
	author := objOf(post, "author")
	who := firstNonEmpty(objStr(author, "displayName"), objStr(author, "handle"))
	var extra []string
	embed := objOf(post, "embed")
	ext := objOf(embed, "external")
	for _, k := range []string{"title", "description"} {
		if v := ext.Get(k); pyTruthy(v) {
			extra = append(extra, pyStrOf(v))
		}
	}
	full := text
	if len(extra) > 0 {
		full += "\n\n" + strings.Join(extra, "\n")
	}
	cap.PageTitle = sp(strings.Trim(who+": "+head(text, 80), ": "))
	cap.BodyText, cap.FullText = sp(text), sp(full)
	cap.Extractor, cap.ExtractorVersion = sp("bluesky_api"), sp("1")
	cap.BodyHash = hashOf(&text)
	cap.Chars = runeLen(text)
	cap.Quality = "short"
	if runeLen(text) >= 40 {
		cap.Quality = "short_usable"
	}
	cap.Regions = &Regions{Title: []Span{}, Links: []Span{}, Furniture: []Span{}}
	cap.CostMS = msSince(started)
	return cap
}

func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int64:
		return x != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case *Obj:
		return x.Len() > 0
	}
	return true
}

// ---------------------------------------------------------------- routes the host supplies

// CallResult is a host route's answer: {status?, html?|markdown?, final_url?, error?, retryable?, skipped?, cap?}.
type CallResult struct {
	Status    *int
	HTML      *string
	Markdown  *string
	FinalURL  *string
	Error     string
	Retryable bool
	Skipped   bool
	Cap       int
}

// CallableFetcher is a route behind a host-supplied function (Firecrawl, Bright Data).
type CallableFetcher struct {
	RouteName   string
	Fn          func(ctx context.Context, url string) (CallResult, error)
	IsAvailable func() bool
	Provider    string // ledger provider key, when the route is metered
	Host        Host
}

func (f CallableFetcher) Name() string { return f.RouteName }

func (f CallableFetcher) Available() bool {
	if f.IsAvailable == nil {
		return true
	}
	return f.IsAvailable()
}

func (f CallableFetcher) Fetch(ctx context.Context, u string, o FetchOpts) *Capture {
	started := time.Now()
	cap := newCapture(u, f.RouteName)
	if f.Provider != "" && f.Host != nil {
		if why := f.Host.Reserve(f.Provider); why != "" {
			cap.setErr("budget: " + why)
			cap.Quality = "unchecked"
			return cap
		}
	}
	to := max(o.Timeout, 30)
	cctx, cancel := context.WithTimeout(ctx, time.Duration(to*float64(time.Second)))
	defer cancel()
	got, err := f.Fn(cctx, u)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			cap.setErr(fmt.Sprintf("timeout after %.0fs", to))
			cap.Retryable, cap.Quality = true, "missing"
			return cap
		}
		name, msg := errName(err)
		cap.setErr(head(Redact(name+": "+msg), 300))
		cap.Retryable, cap.Quality = true, "missing"
		return cap
	}
	if got.Skipped {
		e := got.Error
		if e == "" {
			e = "route not configured"
		}
		cap.setErr(e)
		cap.Quality = "unchecked"
		return cap
	}
	if got.Error != "" && deref(got.HTML) == "" && deref(got.Markdown) == "" {
		cap.setErr(head(Redact(got.Error), 300))
		cap.Retryable = got.Retryable
		cap.Status = got.Status
		cap.Quality = "missing"
		cap.CostMS = msSince(started)
		return cap
	}
	cap.Status, cap.FinalURL = got.Status, got.FinalURL
	finish(cap, got.HTML, got.Markdown, o.TitleHint, o.Summary, got.Cap)
	cap.CostMS = msSince(started)
	return cap
}

// BrightDataRoute is the Dixie host's Bright Data route (paid; DIXIE_SOURCECHECK_BRIGHTDATA=1 and a key and zone).
func BrightDataRoute(host Host) CallableFetcher {
	return CallableFetcher{RouteName: "brightdata", Provider: "brightdata_web", Host: host,
		Fn: func(ctx context.Context, u string) (CallResult, error) {
			body, _ := json.Marshal(map[string]string{"zone": os.Getenv("BRIGHTDATA_ZONE"), "url": u, "format": "raw"})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.brightdata.com/request", bytes.NewReader(body))
			if err != nil {
				return CallResult{}, err
			}
			req.Header.Set("Authorization", "Bearer "+os.Getenv("BRIGHTDATA_API_KEY"))
			req.Header.Set("Content-Type", "application/json")
			resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
			if err != nil {
				return CallResult{}, err
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			text := decodeReplace(b)
			if resp.StatusCode != 200 || pyStrip(text) == "" {
				return CallResult{Error: fmt.Sprintf("Bright Data HTTP %d", resp.StatusCode), Retryable: resp.StatusCode >= 500}, nil
			}
			return CallResult{Status: ip(200), HTML: &text}, nil
		}}
}

// ---------------------------------------------------------------- the chain

// NextRouteMayHelp is fetchers.next_route_may_help.
func NextRouteMayHelp(cap *Capture) bool {
	if UsableQualities[cap.Quality] {
		return false
	}
	if cap.Status != nil && (*cap.Status == 404 || *cap.Status == 410) {
		return false
	}
	return true
}

// CaptureChain is fetchers.capture_chain: the routes in order until one yields usable text or the chain is
// settled; every attempt.
func CaptureChain(ctx context.Context, u string, fetchers []Fetcher, o FetchOpts, skip map[string]bool, takeFetch func() bool) []*Capture {
	var attempts []*Capture
	for _, f := range fetchers {
		if skip[f.Name()] || !f.Available() {
			continue
		}
		if a, ok := f.(applier); ok && !a.Applies(u) {
			continue
		}
		if f.Name() != "stored" && takeFetch != nil && !takeFetch() {
			c := newCapture(u, f.Name())
			c.setErr("budget: document fetch budget spent")
			c.Quality = "unchecked"
			attempts = append(attempts, c)
			break
		}
		fo := FetchOpts{Timeout: o.Timeout, MaxBytes: o.MaxBytes, Summary: o.Summary}
		if f.Name() == "stored" {
			fo.Article = o.Article
		} else {
			fo.TitleHint = o.TitleHint
		}
		cap := f.Fetch(ctx, u, fo)
		attempts = append(attempts, cap)
		if cap.Retryable && f.Name() != "stored" && strings.Contains(cap.errStr(), "timeout") {
			cap2 := f.Fetch(ctx, u, fo)
			attempts = append(attempts, cap2)
			cap = cap2
		}
		if !NextRouteMayHelp(cap) {
			break
		}
	}
	return attempts
}
