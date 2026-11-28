package news

import (
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/mmcdole/gofeed"
)

// FeedTypes are rss.FEED_TYPES: the <link type> values an HTML page advertises a feed with.
var FeedTypes = map[string]bool{"application/rss+xml": true, "application/atom+xml": true,
	"application/feed+json": true, "application/rdf+xml": true, "application/xml": true, "text/xml": true}

// Parsed is a feed found by Discover: the address it was read from (after redirects), its title and site link
// as the feed gives them, and its items (Parse's rules).
type Parsed struct {
	URL   string
	Title string
	Link  string
	Items []Item
}

// HTTPStatusError is httpx's raise_for_status error, worded as httpx words it.
type HTTPStatusError struct {
	Code int
	URL  string
}

func (e HTTPStatusError) Error() string {
	kind := "Client error"
	if e.Code >= 500 {
		kind = "Server error"
	}
	return fmt.Sprintf("HTTPStatusError: %s '%d %s' for url '%s'\nFor more information check: "+
		"https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/%d", kind, e.Code, http.StatusText(e.Code), e.URL, e.Code)
}

// fetch is rss._get: one GET with the reader's user agent and Accept header, following redirects. It returns
// the status, the final URL and the body (at most 50 MB).
func fetch(ctx context.Context, u string) (int, string, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, "", nil, fmt.Errorf("InvalidURL: %w", err)
	}
	req.Header.Set("User-Agent", UA)
	req.Header.Set("Accept", accept)
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", nil, fmt.Errorf("ConnectError: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
	if err != nil {
		return 0, "", nil, fmt.Errorf("ReadError: %w", err)
	}
	return resp.StatusCode, resp.Request.URL.String(), body, nil
}

func parseFeed(final string, body []byte) (*Parsed, bool) {
	f, err := gofeed.NewParser().ParseString(string(body))
	if err != nil {
		return nil, false
	}
	items, err := Parse(body)
	if err != nil {
		return nil, false
	}
	return &Parsed{URL: final, Title: f.Title, Link: f.Link, Items: items}, true
}

var (
	linkTagRE  = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	linkAttrRE = regexp.MustCompile(`([a-zA-Z:-]+)\s*=\s*(?:"(.*?)"|'(.*?)')`)
)

// FeedLinks is rss._feed_links: <link rel="alternate" type="application/rss+xml" href=…> on an HTML page,
// resolved against the page's address, without repeats.
func FeedLinks(page, base string) []string {
	b, err := url.Parse(base)
	if err != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, tag := range linkTagRE.FindAllString(page, -1) {
		attrs := map[string]string{}
		for _, m := range linkAttrRE.FindAllStringSubmatchIndex(tag, -1) {
			v := ""
			if m[4] >= 0 { // "…"
				v = tag[m[4]:m[5]]
			} else {
				v = tag[m[6]:m[7]]
			}
			attrs[strings.ToLower(tag[m[2]:m[3]])] = v
		}
		if !strings.Contains(strings.ToLower(attrs["rel"]), "alternate") || !FeedTypes[strings.ToLower(attrs["type"])] ||
			attrs["href"] == "" {
			continue
		}
		ref, err := url.Parse(html.UnescapeString(attrs["href"]))
		if err != nil {
			continue
		}
		u := b.ResolveReference(ref).String()
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// Discover is rss.discover: a feed URL, or a web page that advertises one (a <link rel=alternate>, else one of
// the usual feed paths under it).
func Discover(ctx context.Context, u string) (*Parsed, error) {
	code, final, body, err := fetch(ctx, u)
	if err != nil {
		return nil, err
	}
	if code >= 400 {
		return nil, HTTPStatusError{code, final}
	}
	if p, ok := parseFeed(final, body); ok {
		return p, nil
	}
	for _, cand := range FeedLinks(string(body), final) {
		code2, final2, body2, err := fetch(ctx, cand)
		if err != nil {
			return nil, err // as in Python: a failing advertised feed ends the search
		}
		if code2 == http.StatusOK {
			if p, ok := parseFeed(final2, body2); ok {
				return p, nil
			}
		}
	}
	base, err := url.Parse(strings.TrimRight(final, "/") + "/")
	if err == nil {
		for _, guess := range []string{"feed", "rss", "feed.xml", "rss.xml", "atom.xml", "index.xml"} {
			cand := base.ResolveReference(&url.URL{Path: guess}).String()
			code2, final2, body2, err := fetch(ctx, cand)
			if err != nil || code2 != http.StatusOK {
				continue
			}
			if p, ok := parseFeed(final2, body2); ok && len(p.Items) > 0 {
				return p, nil
			}
		}
	}
	return nil, fmt.Errorf("ValueError: no RSS or Atom feed found at %s", u)
}
