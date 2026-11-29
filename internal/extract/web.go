package extract

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	nurl "net/url"
	"strings"
	"time"
	"unicode"

	trafilatura "github.com/markusmobius/go-trafilatura"
	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

// MaxWebBytes caps a fetched page.
const MaxWebBytes = 20 << 20

// HTTPClient fetches web pages for ReadWeb; tests replace it.
var HTTPClient = &http.Client{Timeout: 30 * time.Second}

// FetchHTML downloads a page and decodes it to text (trafilatura.fetch_url): charset from the Content-Type
// header, a BOM or <meta>, else UTF-8.
func FetchHTML(ctx context.Context, url string) (string, error) {
	return FetchHTMLClient(ctx, HTTPClient, url)
}

// FetchHTMLClient is FetchHTML through this client (e.g. one that refuses non-public addresses, as trafilatura's
// SSRF protection does).
func FetchHTMLClient(ctx context.Context, client *http.Client, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; dixie)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxWebBytes))
	if err != nil {
		return "", err
	}
	enc, name, _ := charset.DetermineEncoding(body, resp.Header.Get("Content-Type"))
	if name == "utf-8" {
		return decodeUTF8(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))), nil
	}
	out, err := enc.NewDecoder().Bytes(body)
	if err != nil {
		return decodeUTF8(body), nil
	}
	return string(out), nil
}

// ReadWeb fetches url and extracts its article (sources.read_web without html).
func ReadWeb(ctx context.Context, url string) (*Source, error) {
	page, err := FetchHTML(ctx, url)
	if err != nil || page == "" {
		return nil, fmt.Errorf("could not download %s", url)
	}
	return ReadWebHTML(url, page)
}

// ReadWebHTML extracts the article in already downloaded HTML (sources.read_web with html): trafilatura with
// precision favoured, tables kept, comments dropped, metadata on, fallback extractors on (Python's default).
// The text is go-trafilatura's, which is close to but not the same as Python trafilatura's.
func ReadWebHTML(url, page string) (*Source, error) {
	if page == "" {
		return nil, fmt.Errorf("could not download %s", url)
	}
	doc, err := html.Parse(strings.NewReader(page))
	if err != nil {
		return nil, fmt.Errorf("no readable article text at %s", url)
	}
	opts := trafilatura.Options{
		EnableFallback:  true,
		Focus:           trafilatura.FavorPrecision,
		ExcludeComments: true,
		ExcludeTables:   false,
	}
	if u, err := nurl.Parse(url); err == nil {
		opts.OriginalURL = u
	}
	res, err := trafilatura.ExtractDocument(doc, opts)
	if err != nil || res == nil {
		return nil, fmt.Errorf("no readable article text at %s", url)
	}
	text := Clean(printable(articleText(res.ContentNode)))
	if text == "" {
		text = Clean(printable(res.ContentText))
	}
	if text == "" {
		return nil, fmt.Errorf("no readable article text at %s", url)
	}
	md := res.Metadata
	md.Title, md.Author, md.Description = printable(md.Title), printable(md.Author), printable(md.Description)
	md.Sitename = dedupeJoined(printable(md.Sitename))
	title := md.Title
	if title == "" {
		title = url
	}
	published := ""
	if !md.Date.IsZero() {
		published = md.Date.Format("2006-01-02")
	}
	return &Source{Title: title, Kind: "web", Pages: []Page{{"1", text}}, Author: md.Author, Published: published,
		URL: url, Meta: map[string]any{"site": emptyNil(md.Sitename), "description": emptyNil(md.Description)}}, nil
}

func emptyNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// printable drops what Python trafilatura's remove_control_characters drops: characters that are neither
// printable nor whitespace (controls, soft hyphens and other format characters, private use).
func printable(s string) string {
	ok := true
	for _, r := range s {
		if !unicode.IsPrint(r) && !pyIsSpace(r) {
			ok = false
			break
		}
	}
	if ok {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) || pyIsSpace(r) {
			return r
		}
		return -1
	}, s)
}

// dedupeJoined turns go-trafilatura's "Site; Site" (one name found twice) into "Site".
func dedupeJoined(s string) string {
	parts := strings.Split(s, "; ")
	var out []string
	for _, p := range parts {
		if !contains(out, p) {
			out = append(out, p)
		}
	}
	return strings.Join(out, "; ")
}
