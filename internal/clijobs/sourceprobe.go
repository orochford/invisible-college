package clijobs

// ProbeSource is the Source builder's look at an address (the source_probe tool, internal/tools/sources): what it
// is, so the agent can say how the app could take it in. It asks robots.txt first and stops there when the site
// asks programs to stay out; otherwise it reads the address once, with fetch's honest User-Agent and the
// public-address rule (SSRF), and reports an RSS/Atom feed, a page with the feeds it advertises and the
// documents it links to, a downloadable file (a dataset), or something else. Nothing is saved.

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"regexp"
	"strings"
	"time"

	"dixie/internal/linkimport"
)

// UserAgent is the User-Agent every fetch of the importer, the page watches and the Source builder sends.
const UserAgent = fetchUA

// Probe is what ProbeSource found.
type Probe struct {
	URL, Final string
	// Robots: "allowed", "disallowed" (robots.txt asks programs not to read this address), "refused" (robots.txt
	// itself answered 401/403, which counts as disallowed).
	Robots string
	Status int
	CType  string
	// Kind: blocked (robots), feed, page, file, api (a JSON or XML answer that is not a feed), error.
	Kind      string
	Title     string
	Feed      string   // "rss" | "atom" for a feed
	Items     []string // a feed's first item titles
	ItemCount int
	Feeds     []string          // feeds a page advertises (<link rel="alternate">)
	Links     []linkimport.Link // documents a page links to
	Hints     []Hint            // links that may matter: an API, developer docs, data downloads, terms of use
	Size      int64             // a file's size, when the server says
	Head      string            // a text file's first lines (CSV, JSON, ...)
}

// Hint is a link on a page that may say how to get the data, or whether one may.
type Hint struct{ Kind, URL, Text string }

// RobotsAllowed says whether robots.txt lets fetch's User-Agent read u (a missing robots.txt allows everything;
// 401/403 on it refuses). Connections go to public addresses only.
func RobotsAllowed(ctx context.Context, u string) (allowed bool, why string) {
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return false, "not an http(s) address"
	}
	client := publicClient()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s := urlsplit(u, "")
	resp, err := uaGet(ctx, client, "GET", s.scheme+"://"+s.netloc+"/robots.txt")
	if err != nil {
		if strings.Contains(err.Error(), "SSRF") {
			return false, "not a public address"
		}
		return true, "robots.txt could not be read: nothing forbids it"
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return false, fmt.Sprintf("robots.txt answered HTTP %d, which means programs are not welcome", resp.StatusCode)
	case resp.StatusCode != 200:
		return true, "no robots.txt"
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if parseRobots(pySplitlines(respText(resp, body))).canFetch(fetchUA, u) {
		return true, "robots.txt allows it"
	}
	return false, "robots.txt disallows this address for programs"
}

var (
	feedLinkRx = regexp.MustCompile(`(?is)<link\b[^>]*>`)
	attrRx     = regexp.MustCompile(`(?is)([a-z-]+)\s*=\s*["']([^"']*)["']`)
	anchorRx   = regexp.MustCompile(`(?is)<a\b[^>]*href\s*=\s*["']([^"'#]+)["'][^>]*>(.*?)</a>`)
	tagRx      = regexp.MustCompile(`(?s)<[^>]*>`)
	itemRx     = regexp.MustCompile(`(?is)<(item|entry)\b.*?</(item|entry)>`)
	itemTitle  = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	cdataRx    = regexp.MustCompile(`(?s)<!\[CDATA\[(.*?)\]\]>`)
	hintRx     = []struct {
		kind string
		rx   *regexp.Regexp
	}{
		{"api", regexp.MustCompile(`(?i)(\bapi\b|/api/|developer|swagger|openapi|graphql)`)},
		{"data", regexp.MustCompile(`(?i)(\bdata ?sets?\b|open data|bulk download|\bexport\b|\.(csv|json|xlsx?|zip)(\?|$))`)},
		{"terms", regexp.MustCompile(`(?i)(terms of (use|service)|\bterms\b|copyright|licen[cs]e|/legal)`)},
		{"feed", regexp.MustCompile(`(?i)(\brss\b|\batom\b|/feed\b|\.rss(\?|$))`)},
	}
)

func attrs(tag string) map[string]string {
	out := map[string]string{}
	for _, m := range attrRx.FindAllStringSubmatch(tag, -1) {
		out[strings.ToLower(m[1])] = html.UnescapeString(strings.TrimSpace(m[2]))
	}
	return out
}

func cleanText(s string) string {
	s = cdataRx.ReplaceAllString(s, "$1")
	return Trunc(strings.Join(strings.Fields(html.UnescapeString(tagRx.ReplaceAllString(s, " "))), " "), 160)
}

// ProbeSource looks at u (see the file comment). An error is only for a bad address; what went wrong reading it
// is Kind "error" with the reason in Title.
func ProbeSource(ctx context.Context, u string) (*Probe, error) {
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, errors.New("give an http:// or https:// address")
	}
	p := &Probe{URL: u, Final: u}
	ok, why := RobotsAllowed(ctx, u)
	switch {
	case why == "not a public address":
		p.Kind, p.Title = "error", "not a public address: the app only reads public web sites"
		return p, nil
	case !ok:
		p.Robots, p.Kind, p.Title = "disallowed", "blocked", why
		if strings.Contains(why, "HTTP") {
			p.Robots = "refused"
		}
		return p, nil
	}
	p.Robots = "allowed"
	client := publicClient()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := uaGet(ctx, client, "GET", u)
	if err != nil {
		p.Kind, p.Title = "error", "could not reach it: "+pyExcName(err)
		return p, nil
	}
	defer resp.Body.Close()
	p.Status, p.Final = resp.StatusCode, resp.Request.URL.String()
	p.CType = PyLower(PyStrip(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]))
	if resp.StatusCode >= 400 {
		p.Kind, p.Title = "error", fmt.Sprintf("HTTP %d", resp.StatusCode)
		if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 429 {
			p.Title += ": the site refuses or limits automated access; do not try to get round it"
		}
		return p, nil
	}
	p.Size = max(resp.ContentLength, 0)
	name := safeName(pyUnquote(pyBase(urlPath(p.Final))))
	ext := strings.ToLower(pySuffix(name))
	textual := p.CType == "" || strings.Contains(p.CType, "html") || strings.Contains(p.CType, "xml") ||
		strings.Contains(p.CType, "json") || strings.HasPrefix(p.CType, "text/")
	if !textual { // a binary file: a zip, a PDF, a spreadsheet
		p.Kind, p.Title = "file", name
		return p, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, listPageMax+1))
	if err != nil {
		p.Kind, p.Title = "error", "could not read it: "+pyExcName(err)
		return p, nil
	}
	if p.Size == 0 {
		p.Size = int64(len(body))
	}
	text := fetchText(body, resp.Header.Get("Content-Type"))
	head := strings.TrimSpace(Trunc(text, 2000))
	lower := strings.ToLower(Trunc(strings.TrimSpace(text), 600))
	switch {
	case strings.Contains(lower, "<rss") || strings.Contains(lower, "<rdf:rdf") || strings.Contains(lower, "<feed") &&
		strings.Contains(lower, "atom"):
		p.Kind, p.Feed = "feed", "rss"
		if strings.Contains(lower, "<feed") {
			p.Feed = "atom"
		}
		if m := itemTitle.FindStringSubmatch(itemRx.ReplaceAllString(text, "")); m != nil {
			p.Title = cleanText(m[1])
		}
		items := itemRx.FindAllString(text, -1)
		p.ItemCount = len(items)
		for _, it := range items {
			if len(p.Items) == 5 {
				break
			}
			if m := itemTitle.FindStringSubmatch(it); m != nil {
				p.Items = append(p.Items, cleanText(m[1]))
			}
		}
		return p, nil
	case strings.Contains(p.CType, "html") || strings.Contains(lower, "<html") || strings.Contains(lower, "<!doctype html"):
		if len(body) > listPageMax {
			p.Kind, p.Title = "error", "the page is over 8 MB"
			return p, nil
		}
		p.Kind = "page"
		if m := titleRx.FindStringSubmatch(text); m != nil {
			p.Title = cleanText(m[1])
		}
		seen := map[string]bool{}
		for _, tag := range feedLinkRx.FindAllString(text, -1) {
			a := attrs(tag)
			t := strings.ToLower(a["type"])
			if strings.Contains(strings.ToLower(a["rel"]), "alternate") && (strings.Contains(t, "rss") || strings.Contains(t, "atom")) && a["href"] != "" {
				f := urljoin(p.Final, a["href"])
				if !seen[f] {
					seen[f] = true
					p.Feeds = append(p.Feeds, f)
				}
			}
		}
		for _, l := range fileLinks(text, p.Final) {
			n := safeName(pyUnquote(pyBase(urlPath(l))))
			e := pySuffix(n)
			p.Links = append(p.Links, linkimport.Link{URL: l, Name: n, Ext: strings.TrimPrefix(e, "."), Type: URLType(e)})
		}
		hinted := map[string]bool{}
		for _, m := range anchorRx.FindAllStringSubmatch(text, -1) {
			href := urljoin(p.Final, html.UnescapeString(strings.TrimSpace(m[1])))
			label := cleanText(m[2])
			if hinted[href] || !(strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "https://")) {
				continue
			}
			for _, h := range hintRx {
				if h.rx.MatchString(label) || h.rx.MatchString(urlPath(href)) {
					hinted[href] = true
					p.Hints = append(p.Hints, Hint{Kind: h.kind, URL: href, Text: label})
					break
				}
			}
			if len(p.Hints) >= 15 {
				break
			}
		}
		return p, nil
	}
	// text that is not a page or a feed: a dataset (CSV, JSON, plain text) or an API's answer
	p.Kind, p.Title = "file", name
	if ext == "" && (strings.Contains(p.CType, "json") || strings.Contains(p.CType, "xml")) {
		p.Kind = "api"
	}
	lines := strings.SplitN(head, "\n", 7)
	if len(lines) > 6 {
		lines = lines[:6]
	}
	p.Head = strings.Join(lines, "\n")
	return p, nil
}
