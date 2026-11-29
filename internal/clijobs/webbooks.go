package clijobs

// `books`: HTML books (dixie/webbooks.py import_html_books, cli job_books): an index page linking one page per
// chapter, from a local folder (or file:// URL) or over HTTP. Over HTTP it obeys robots.txt (urllib.robotparser's
// rules, crawl delay included), waits between requests, caches pages on disk (sha1 names) so a re-run fetches
// nothing twice, and stops with a clear message when the site refuses (401/403/429). One document per book,
// one page per chapter, embedded through the worker.

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html/charset"

	"dixie/internal/extract"
)

func init() {
	register(&Command{
		Name: "books",
		Pos:  []Pos{{Dest: "target"}},
		Opts: []Opt{Str("--collection", nil).S("-c"), Bool("--section"), Int("--max-books", 500), Int("--max-pages", 2000),
			Float("--delay", 1.5), appendStr("--tag").S("-t")},
		Run: runBooks,
	})
}

const booksUA = "dixie-flatline/0.1 (personal research tool)"

var (
	bkIndexNames = []string{"index.htm", "index.html", "index.shtml", "toc.htm", "toc.html", "contents.htm", "contents.html"}
	bkHrefRe     = regexp.MustCompile(`(?is)<a\b[^>]*?href\s*=\s*["']([^"'#]+)(?:#[^"']*)?["'][^>]*>(.*?)</a>`)
	bkNavRe      = pyre(`(?i)^\s*(next|previous|prev|index|contents|home|back|up|top|start|search|buy|donate)\b`)
	bkTagRe      = regexp.MustCompile(`<[^>]+>`)
	bkTitleRes   = []*regexp.Regexp{regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`), regexp.MustCompile(`(?is)<h1[^>]*>(.*?)</h1>`),
		regexp.MustCompile(`(?is)<h2[^>]*>(.*?)</h2>`)}
	bkTitleSite  = pyre(`(?i)\s*(\||:|-)\s*(Index|Sacred Texts|Internet Sacred Text Archive)\b.*$`)
	bkTitleIndex = pyre(`(?i)\s+(Index|Table of Contents|Contents)$`)
	bkAuthorRe   = pyre(`\bby\s+([A-Z][\w.'-]+(?:\s+(?:[A-Z][\w.'-]+|de|van|von|of)){0,4})`)
	bkYearRe     = pyre(`\[(1[5-9]\d\d|20\d\d)\]|\b(1[5-9]\d\d)\b`)
)

// bkBlocked is webbooks.Blocked: the site refused us (robots.txt, 403, 429). Not retried.
type bkBlocked struct{ msg string }

func (b *bkBlocked) Error() string { return b.msg }

func bkIsIndexName(name string) bool { return contains(bkIndexNames, PyLower(name)) }

// bkIsPage is webbooks._is_page.
func bkIsPage(u string) bool {
	p := PyLower(urlPath(u))
	for _, s := range []string{".htm", ".html", ".shtml", ".xhtml", "/"} {
		if strings.HasSuffix(p, s) {
			return true
		}
	}
	return !strings.Contains(p[strings.LastIndexByte(p, '/')+1:], ".")
}

// rsplitSecondLast is s.rsplit("/", 2)[-2].
func rsplitSecondLast(s string) string {
	parts := strings.Split(s, "/")
	if len(parts) < 2 {
		return ""
	}
	return parts[len(parts)-2]
}

func beforeHash(s string) string { a, _, _ := strings.Cut(s, "#"); return a }

func baseDir(base string) string {
	i := strings.LastIndexByte(base, '/')
	if i < 0 {
		return base + "/"
	}
	return base[:i] + "/"
}

// chapterLinks is webbooks.chapter_links: links to the chapters (same folder or below, pages only, in order, no nav).
func chapterLinks(page, base string) []string {
	dir := baseDir(base)
	var out []string
	for _, m := range bkHrefRe.FindAllStringSubmatch(page, -1) {
		u := urljoin(base, PyStrip(m[1]))
		text := PyStrip(bkTagRe.ReplaceAllString(m[2], ""))
		if beforeHash(u) == beforeHash(base) || !strings.HasPrefix(u, dir) || !bkIsPage(u) {
			continue
		}
		if bkNavRe.MatchString(text) && runeLen(text) < 20 {
			continue
		}
		if bkIsIndexName(pyBase(strings.TrimRight(urlPath(u), "/"))) && rsplitSecondLast(u) != rsplitSecondLast(base) {
			continue // a sub-book's index, not a chapter
		}
		if !contains(out, u) {
			out = append(out, u)
		}
	}
	return out
}

// bookLinks is webbooks.book_links: links to book index pages one folder down.
func bookLinks(page, base string) []string {
	dir := baseDir(base)
	var out []string
	for _, m := range bkHrefRe.FindAllStringSubmatch(page, -1) {
		u := beforeHash(urljoin(base, PyStrip(m[1])))
		rest := ""
		if strings.HasPrefix(u, dir) {
			rest = u[len(dir):]
		}
		var parts []string
		for _, p := range strings.Split(rest, "/") {
			if p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) == 2 && bkIsIndexName(parts[1]) && !contains(out, u) {
			out = append(out, u)
		} else if len(parts) == 1 && strings.HasSuffix(rest, "/") && !contains(out, u) {
			out = append(out, u)
		}
	}
	return out
}

func bkSqueeze(s string) string { return strings.Join(PyFields(bkTagRe.ReplaceAllString(s, " ")), " ") }

// bkTitle is webbooks._title.
func bkTitle(page string) string {
	for _, rx := range bkTitleRes {
		if m := rx.FindStringSubmatch(page); m != nil {
			t := bkSqueeze(m[1])
			t = bkTitleSite.ReplaceAllString(t, "")
			t = bkTitleIndex.ReplaceAllString(t, "")
			if t != "" {
				return t
			}
		}
	}
	return ""
}

func bkHead(page string) string { return runeSlice(page, 0, 20000) }

// bkAuthor is webbooks._author.
func bkAuthor(page string) string {
	if m := bkAuthorRe.FindStringSubmatch(bkSqueeze(bkHead(page))); m != nil {
		return strings.Trim(m[1], " .,")
	}
	return ""
}

// bkYear is webbooks._year.
func bkYear(page string) string {
	if m := bkYearRe.FindStringSubmatch(bkTagRe.ReplaceAllString(bkHead(page), " ")); m != nil {
		if m[1] != "" {
			return m[1]
		}
		return m[2]
	}
	return ""
}

// ── urllib.robotparser ─────────────────────────────────────────────────────────────────────────────────────

type robotRule struct {
	path  string
	allow bool
}

type robotEntry struct {
	agents []string
	rules  []robotRule
	delay  *int
}

type robots struct {
	entries []*robotEntry
	deflt   *robotEntry
}

// urlQuote is urllib.parse.quote(s) (safe "/"): UTF-8 bytes, letters, digits and "_.-~/" kept.
func urlQuote(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~/", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// urlparseParams is urlparse's split of ;params off the last path segment.
func urlparseParams(path string) (string, string) {
	i := strings.LastIndexByte(path, '/')
	if j := strings.IndexByte(path[i+1:], ';'); j >= 0 {
		return path[:i+1+j], path[i+1+j+1:]
	}
	return path, ""
}

// urlunparseRel is urlunparse(urlparse(u)) for the parts robotparser keeps.
func urlunparseLocal(scheme, netloc, path, params, query, fragment string) string {
	if params != "" {
		path += ";" + params
	}
	return urlunsplit(pySplit{scheme, netloc, path, query, fragment})
}

func newRobotRule(path string, allow bool) robotRule {
	if path == "" && !allow {
		allow = true // an empty value means allow all
	}
	s := urlsplit(path, "")
	p, params := urlparseParams(s.path)
	return robotRule{urlQuote(urlunparseLocal(s.scheme, s.netloc, p, params, s.query, s.fragment)), allow}
}

func (e *robotEntry) appliesTo(ua string) bool {
	ua, _, _ = strings.Cut(ua, "/")
	ua = PyLower(ua)
	for _, a := range e.agents {
		if a == "*" {
			return true
		}
		if strings.Contains(ua, PyLower(a)) {
			return true
		}
	}
	return false
}

func (e *robotEntry) allowance(u string) bool {
	for _, r := range e.rules {
		if r.path == "*" || strings.HasPrefix(u, r.path) {
			return r.allow
		}
	}
	return true
}

// pySplitlines is str.splitlines().
func pySplitlines(s string) []string {
	var out []string
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, string(rs[start:i]))
			if rs[i] == '\r' && i+1 < len(rs) && rs[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if _, ok := digitValue(r); !ok {
			return false
		}
	}
	return true
}

// parseRobots is RobotFileParser.parse.
func parseRobots(lines []string) *robots {
	rb := &robots{}
	add := func(e *robotEntry) {
		if contains(e.agents, "*") {
			if rb.deflt == nil {
				rb.deflt = e
			}
		} else {
			rb.entries = append(rb.entries, e)
		}
	}
	state := 0
	entry := &robotEntry{}
	for _, line := range lines {
		if line == "" {
			if state == 1 {
				entry, state = &robotEntry{}, 0
			} else if state == 2 {
				add(entry)
				entry, state = &robotEntry{}, 0
			}
		}
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = PyStrip(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = PyLower(PyStrip(k)), pyUnquote(PyStrip(v))
		switch k {
		case "user-agent":
			if state == 2 {
				add(entry)
				entry = &robotEntry{}
			}
			entry.agents = append(entry.agents, v)
			state = 1
		case "disallow", "allow":
			if state != 0 {
				entry.rules = append(entry.rules, newRobotRule(v, k == "allow"))
				state = 2
			}
		case "crawl-delay":
			if state != 0 {
				if t := PyStrip(v); isASCIIDigits(t) {
					n, _ := pyInt(v)
					entry.delay = &n
				}
				state = 2
			}
		case "request-rate":
			if state != 0 {
				state = 2
			}
		}
	}
	if state == 2 {
		add(entry)
	}
	return rb
}

// canFetch is RobotFileParser.can_fetch (after parse).
func (rb *robots) canFetch(ua, u string) bool {
	s := urlsplit(pyUnquote(u), "")
	p, params := urlparseParams(s.path)
	u = urlQuote(urlunparseLocal("", "", p, params, s.query, s.fragment))
	if u == "" {
		u = "/"
	}
	for _, e := range rb.entries {
		if e.appliesTo(ua) {
			return e.allowance(u)
		}
	}
	if rb.deflt != nil {
		return rb.deflt.allowance(u)
	}
	return true
}

// crawlDelay is RobotFileParser.crawl_delay.
func (rb *robots) crawlDelay(ua string) *int {
	for _, e := range rb.entries {
		if e.appliesTo(ua) {
			return e.delay
		}
	}
	if rb.deflt != nil {
		return rb.deflt.delay
	}
	return nil
}

// ── the fetcher ────────────────────────────────────────────────────────────────────────────────────────────

type bkFetcher struct {
	env      *Env
	cacheDir string
	delay    float64
	maxPages int
	fetched  int
	client   *http.Client
	robots   map[string]*robots
}

// pyDecodeReplace is bytes.decode("utf-8", errors="replace").
func pyDecodeReplace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		sb.WriteRune(r)
		b = b[n:]
	}
	return sb.String()
}

// respText is httpx's Response.text: the charset of the Content-Type header, else UTF-8, bad bytes replaced.
func respText(resp *http.Response, body []byte) string {
	if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err == nil {
		if cs := params["charset"]; cs != "" && !strings.EqualFold(cs, "utf-8") && !strings.EqualFold(cs, "utf8") {
			if enc, _ := charset.Lookup(cs); enc != nil {
				if out, err := enc.NewDecoder().Bytes(body); err == nil {
					return string(out)
				}
			}
		}
	}
	return pyDecodeReplace(body)
}

func (f *bkFetcher) do(ctx context.Context, u string) (*http.Response, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", &PyError{"UnsupportedProtocol", err.Error()}
	}
	req.Header.Set("User-Agent", booksUA)
	resp, err := f.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", &PyError{"ReadTimeout", err.Error()}
		}
		return nil, "", &PyError{"ConnectError", err.Error()}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", &PyError{"ReadError", err.Error()}
	}
	return resp, respText(resp, body), nil
}

func (f *bkFetcher) allowed(ctx context.Context, u string) (bool, error) {
	s := urlsplit(u, "")
	host := s.scheme + "://" + s.netloc
	rb, ok := f.robots[host]
	if !ok {
		resp, text, err := f.do(ctx, host+"/robots.txt")
		var lines []string
		if err == nil {
			if resp.StatusCode == 200 {
				lines = pySplitlines(text)
			}
			if resp.StatusCode == 401 || resp.StatusCode == 403 {
				return false, &bkBlocked{fmt.Sprintf("%s refuses requests from this machine (HTTP %d on robots.txt)", host, resp.StatusCode)}
			}
		}
		rb = parseRobots(lines)
		f.robots[host] = rb
		d := rb.crawlDelay(booksUA)
		if d == nil || *d == 0 {
			d = rb.crawlDelay("*")
		}
		if d != nil && *d != 0 {
			f.delay = max(f.delay, float64(*d))
		}
	}
	return rb.canFetch(booksUA, u), nil
}

// httpStatusText is httpx's raise_for_status message.
func httpStatusText(resp *http.Response, u string) string {
	kind := map[int]string{1: "Informational response", 3: "Redirect response", 4: "Client error", 5: "Server error"}[resp.StatusCode/100]
	if kind == "" {
		kind = "Invalid status code"
	}
	return fmt.Sprintf("%s '%d %s' for url '%s'\nFor more information check: https://developer.mozilla.org/en-US/docs/Web/HTTP/Status/%d",
		kind, resp.StatusCode, http.StatusText(resp.StatusCode), u, resp.StatusCode)
}

func readErr(err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return &PyError{"FileNotFoundError", err.Error()}
	case errors.Is(err, syscall.EISDIR):
		return &PyError{"IsADirectoryError", err.Error()}
	case errors.Is(err, os.ErrPermission):
		return &PyError{"PermissionError", err.Error()}
	}
	return err
}

// get is Fetcher.get.
func (f *bkFetcher) get(ctx context.Context, u string) (string, error) {
	if strings.HasPrefix(u, "file://") || !(strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")) {
		p := u
		if strings.HasPrefix(u, "file://") {
			p = pyUnquote(urlPath(u))
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return "", readErr(err)
		}
		return pyDecodeReplace(b), nil
	}
	cached := ""
	if f.cacheDir != "" {
		h := sha1.Sum([]byte(u))
		cached = filepath.Join(f.cacheDir, hex.EncodeToString(h[:])[:20]+".html")
		if b, err := os.ReadFile(cached); err == nil {
			return pyDecodeReplace(b), nil
		}
	}
	ok, err := f.allowed(ctx, u)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", &bkBlocked{"robots.txt disallows " + u}
	}
	if f.fetched >= f.maxPages {
		return "", &bkBlocked{fmt.Sprintf("page limit reached (%d); raise --max-pages to continue", f.maxPages)}
	}
	if f.fetched > 0 {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Duration(f.delay * float64(time.Second))):
		}
	}
	resp, text, err := f.do(ctx, u)
	if err != nil {
		return "", err
	}
	f.fetched++
	head := runeSlice(text, 0, 4000)
	_, cf := resp.Header[http.CanonicalHeaderKey("cf-mitigated")]
	if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 429 || cf || strings.Contains(head, "Sorry, you have been blocked") {
		return "", &bkBlocked{fmt.Sprintf("%s refused the request (HTTP %d). The site is blocking this machine; use a local copy "+
			"(offline edition or pages saved from your browser).", urlsplit(u, "").netloc, resp.StatusCode)}
	}
	if resp.StatusCode >= 400 {
		return "", &PyError{"HTTPStatusError", httpStatusText(resp, u)}
	}
	if cached != "" {
		os.MkdirAll(filepath.Dir(cached), 0o755)
		os.WriteFile(cached, []byte(text), 0o644)
	}
	return text, nil
}

// asURL is webbooks.as_url: a local folder or file becomes a file:// URL of its index page.
func asURL(target string) (string, error) {
	for _, p := range []string{"http://", "https://", "file://"} {
		if strings.HasPrefix(target, p) {
			return target, nil
		}
	}
	p, err := filepath.Abs(expandUser(target))
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	if st, err := os.Stat(p); err == nil && st.IsDir() {
		found := ""
		for _, n := range bkIndexNames {
			if _, err := os.Stat(filepath.Join(p, n)); err == nil {
				found = filepath.Join(p, n)
				break
			}
		}
		if found == "" {
			return "", &PyError{"FileNotFoundError", "no index.htm(l) in " + p}
		}
		p = found
	}
	return "file://" + urlQuote(p), nil
}

// bookFromIndex is webbooks.book_from_index.
func (f *bkFetcher) bookFromIndex(ctx context.Context, indexURL string) (*extract.Source, error) {
	index, err := f.get(ctx, indexURL)
	if err != nil {
		return nil, err
	}
	links := chapterLinks(index, indexURL)
	title := bkTitle(index)
	if title == "" {
		title = pyBase(pyParent(urlPath(indexURL)))
	}
	var pages []extract.Page
	_, intro := extract.HTMLToText(index)
	if runeLen(intro) > 400 && len(links) == 0 {
		pages = append(pages, extract.Page{Label: "index", Text: intro})
	}
	for i0, u := range links {
		i := i0 + 1
		html, err := f.get(ctx, u)
		var bb *bkBlocked
		if errors.As(err, &bb) {
			return nil, err
		}
		if err != nil {
			pages = append(pages, extract.Page{Label: fmt.Sprintf("missing %d", i), Text: fmt.Sprintf("(could not read %s: %s)", u, excName(err))})
			continue
		}
		heading, text := extract.HTMLToText(html)
		if runeLen(text) < 30 {
			continue
		}
		label := heading
		if label == "" {
			label = bkTitle(html)
		}
		if label == "" {
			label = fmt.Sprintf("ch. %d", i)
		}
		label = Trunc(label, 80)
		for _, p := range pages {
			if p.Label == label {
				label = fmt.Sprintf("%s (%d)", label, i)
				break
			}
		}
		pages = append(pages, extract.Page{Label: label, Text: text})
		if i%10 == 0 {
			f.env.Sayf("%s: %d/%d chapters", title, i, len(links))
		}
	}
	if len(pages) == 0 {
		return nil, valueError("no chapter text found under %s", indexURL)
	}
	isWeb := strings.HasPrefix(indexURL, "http")
	src := &extract.Source{Title: title, Kind: "book", Pages: pages, Author: bkAuthor(index), Published: bkYear(index),
		Meta: map[string]any{"chapters": len(pages), "format": "html", "index": indexURL, "site": urlsplit(indexURL, "").netloc}}
	if isWeb {
		src.URL = indexURL
	} else {
		src.Path = pyUnquote(urlPath(indexURL))
	}
	return src, nil
}

// pyParent is PurePosixPath(p).parent as a string.
func pyParent(p string) string {
	p = strings.TrimRight(p, "/")
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return "."
	}
	if i == 0 {
		return "/"
	}
	return p[:i]
}

func runBooks(ctx context.Context, env *Env, a Args) (any, error) {
	target := a.Str("target")
	var coll *collection
	if c := a.Str("collection"); c != "" {
		src := ""
		if strings.HasPrefix(target, "http") {
			src = target
		}
		var err error
		if coll, err = env.ensureCollection(ctx, c, "books", src); err != nil {
			return nil, err
		}
	}
	u, err := asURL(target)
	if err != nil {
		return nil, err
	}
	slug := "web-books"
	if coll != nil {
		slug = coll.Slug
	}
	client := env.HTTP
	if client == nil {
		client = &http.Client{}
	}
	f := &bkFetcher{env: env, cacheDir: filepath.Join(env.Workspace, "collections", slug, ".html-cache"), delay: a.Float("delay"),
		maxPages: a.Int("max_pages"), client: client, robots: map[string]*robots{}}
	imported, skipped, errs := []any{}, []any{}, []any{}
	blocked := false
	result := func() jdict {
		return jdict{{"imported", imported}, {"skipped", skipped}, {"errors", errs}, {"blocked", blocked}}
	}
	indexes := []string{u}
	if a.Bool("section") {
		page, err := f.get(ctx, u)
		var bb *bkBlocked
		if errors.As(err, &bb) {
			errs, blocked = []any{bb.msg}, true
			return env.booksDone(result())
		}
		if err != nil {
			return nil, err
		}
		indexes = bookLinks(page, u)
	}
	if n := a.Int("max_books"); n < 0 { // indexes[:max_books]
		indexes = indexes[:max(0, len(indexes)+n)]
	} else if len(indexes) > n {
		indexes = indexes[:n]
	}
	env.Sayf("%d book(s) to read", len(indexes))
	var collID *int64
	if coll != nil {
		collID = &coll.ID
	}
	for n0, idx := range indexes {
		if env.Stopped() {
			break
		}
		key := "htmlbook:" + idx
		var one int
		if err := env.Pool.QueryRow(ctx, "SELECT 1 FROM documents WHERE source=$1 LIMIT 1", key).Scan(&one); err == nil {
			skipped = append(skipped, idx)
			continue
		}
		src, err := f.bookFromIndex(ctx, idx)
		var bb *bkBlocked
		if errors.As(err, &bb) {
			errs = append(errs, bb.msg)
			env.Say(bb.msg)
			blocked = true
			return env.booksDone(result())
		}
		if err != nil {
			errs = append(errs, idx+": "+pyExcText(err))
			continue
		}
		docID, _, err := env.ingestSource(ctx, src, key, a.Strs("tag"), "import", collID)
		if err != nil {
			return nil, err
		}
		var id any
		if docID != 0 {
			id = docID
		}
		imported = append(imported, []any{id, src.Title, len(src.Pages)})
		env.Sayf("[%d/%d] %s: %d chapters as doc %s", n0+1, len(indexes), src.Title, len(src.Pages), pyStr(id))
	}
	return env.booksDone(result())
}

// booksDone is the end of cli.job_books: the summary line and the first ten errors.
func (e *Env) booksDone(res jdict) (any, error) {
	l := func(k string) int { v, _ := res.g(k).([]any); return len(v) }
	line := fmt.Sprintf("books: %d imported, %d already there, %d error(s)", l("imported"), l("skipped"), l("errors"))
	if res.g("blocked") == true {
		line += " (stopped: the site refused)"
	}
	e.Say(line)
	errs, _ := res.g("errors").([]any)
	for i, x := range errs {
		if i == 10 {
			break
		}
		e.Say("  " + x.(string))
	}
	return res, nil
}
