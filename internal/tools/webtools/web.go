package webtools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/encoding/htmlindex"

	"dixie/internal/agent"
)

// recon: web_search, http_get, rdap_lookup (dns_lookup is dns.go).

// Endpoints, variables so tests point them at httptest servers.
var (
	DuckDuckGoURL = "https://html.duckduckgo.com/html/"
	RDAPBase      = "https://rdap.org"
)

func init() {
	add("http_get", httpGet)
	add("web_search", webSearch)
	add("rdap_lookup", rdapLookup)
}

const pySpace = `\t\n\v\f\r \x{1c}-\x{1f}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`

var (
	// tagRe is _TAG_RE (RE2 has no \1: the three closing tags are spelt out; re.I applies to them as to \1)
	tagRe   = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>|<style[^>]*>.*?</style>|<noscript[^>]*>.*?</noscript>|<[^>]+>`)
	spaceRe = regexp.MustCompile(`[ \t]+`)
	blankRe = regexp.MustCompile(`\n[` + pySpace + `]*\n+`)
)

// httpxClient is httpx.AsyncClient(timeout, follow_redirects): up to 20 redirects.
func httpxClient(timeout time.Duration, follow bool) *http.Client {
	c := &http.Client{Timeout: timeout}
	if follow {
		c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) > 20 {
				return errors.New("Exceeded maximum allowed redirects.")
			}
			return nil
		}
	} else {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return c
}

// respText is httpx's Response.text: the body decoded with the content-type's charset, else UTF-8, with
// replacement characters.
func respText(resp *http.Response, body []byte) string {
	_, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	cs := strings.ToLower(strings.TrimSpace(params["charset"]))
	switch cs {
	case "", "utf-8", "utf8":
		return PyDecodeUTF8(body)
	case "iso-8859-1", "latin-1", "latin1", "l1":
		r := make([]rune, len(body))
		for i, b := range body {
			r[i] = rune(b)
		}
		return string(r)
	}
	if enc, err := htmlindex.Get(cs); err == nil {
		if out, err := enc.NewDecoder().Bytes(body); err == nil {
			return string(out)
		}
	}
	return PyDecodeUTF8(body)
}

// httpxURL is str(httpx.URL): lower-case scheme and host, dot segments removed, spaces and non-ASCII escaped.
func httpxURL(u *url.URL) string {
	c := *u
	c.Scheme = strings.ToLower(c.Scheme)
	c.Host = strings.ToLower(c.Host)
	if c.Path != "" {
		c.Path = c.ResolveReference(&url.URL{Path: c.EscapedPath()}).Path
	}
	if c.RawQuery != "" {
		var b strings.Builder
		for _, r := range c.RawQuery {
			if r == ' ' || r > 0x7e || r < 0x21 {
				b.WriteString(url.QueryEscape(string(r)))
				if r == ' ' {
					s := b.String()
					b.Reset()
					b.WriteString(strings.TrimSuffix(s, "+") + "%20")
				}
			} else {
				b.WriteRune(r)
			}
		}
		c.RawQuery = b.String()
	}
	return c.String()
}

// stripHTML is http_get's and call_api's: tags out, entities decoded.
func stripHTML(s string) string { return html.UnescapeString(tagRe.ReplaceAllString(s, " ")) }

func httpGet(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	u := a.Str("url", "")
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return "", agent.Errorf("only http(s) URLs are allowed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "dixie-flatline/0.1")
	resp, err := httpxClient(20*time.Second, true).Do(req)
	if err != nil {
		return "", httpErr(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", httpErr(err)
	}
	text := respText(resp, body)
	if strings.Contains(resp.Header.Get("Content-Type"), "html") {
		text = stripHTML(text)
		text = spaceRe.ReplaceAllString(text, " ")
		text = blankRe.ReplaceAllString(text, "\n\n")
	}
	return truncate(fmt.Sprintf("HTTP %d %s\n\n%s", resp.StatusCode, httpxURL(resp.Request.URL), pyStripStr(text))), nil
}

// HTTPError names a transport failure as httpx's exception classes do (ConnectError, ReadTimeout, ...).
type ConnectError struct{ Msg string }

func (e *ConnectError) Error() string { return e.Msg }

type ReadTimeout struct{ Msg string }

func (e *ReadTimeout) Error() string { return e.Msg }

type TooManyRedirects struct{ Msg string }

func (e *TooManyRedirects) Error() string { return e.Msg }

// httpErr maps a Go transport error to the httpx exception name the model saw from Python (the message is Go's).
func httpErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if strings.Contains(ue.Err.Error(), "Exceeded maximum allowed redirects") {
			return &TooManyRedirects{"Exceeded maximum allowed redirects."}
		}
		if ue.Timeout() {
			return &ReadTimeout{ue.Err.Error()}
		}
		var oe *net.OpError
		var de *net.DNSError
		if errors.As(err, &oe) || errors.As(err, &de) {
			return &ConnectError{ue.Err.Error()}
		}
		return &ConnectError{ue.Err.Error()}
	}
	return err
}

var (
	ddgResultA  = regexp.MustCompile(`(?s)class="result__a"[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)
	ddgSnippet  = regexp.MustCompile(`(?s)class="result__snippet"[^>]*>(.*?)</a>`)
	ddgBlockSep = `<div class="result results_links`
)

func webSearch(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	maxResults, err := intArg(a, "max_results", 8)
	if err != nil {
		return "", err
	}
	return webSearchQuery(ctx, a.Str("query", ""), maxResults)
}

// webSearchQuery is tools.web_search(ctx, query, max_results), also the research command's search
// (clijobs.WebSearch).
func webSearchQuery(ctx context.Context, query string, maxResults int) (string, error) {
	form := url.Values{"q": {query}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, DuckDuckGoURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "dixie-flatline/0.1 (personal research tool)")
	resp, err := httpxClient(20*time.Second, false).Do(req)
	if err != nil {
		return "", httpErr(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", httpErr(err)
	}
	if resp.StatusCode != 200 {
		return "", agent.Errorf("search failed with HTTP %d", resp.StatusCode)
	}
	blocks := strings.Split(respText(resp, body), ddgBlockSep)[1:]
	var results []string
	for _, b := range blocks {
		m := ddgResultA.FindStringSubmatch(b)
		if m == nil {
			continue
		}
		href := html.UnescapeString(m[1])
		if strings.Contains(href, "uddg=") {
			v, ok := parseQSFirst(urlQuery(href), "uddg")
			if !ok {
				v = href
			}
			href = pyUnquote(v, false)
		}
		if strings.Contains(href, "duckduckgo.com/y.js") { // ads
			continue
		}
		title := pyStripStr(html.UnescapeString(tagRe.ReplaceAllString(m[2], "")))
		snippet := ""
		if sn := ddgSnippet.FindStringSubmatch(b); sn != nil {
			snippet = pyStripStr(html.UnescapeString(tagRe.ReplaceAllString(sn[1], "")))
		}
		results = append(results, fmt.Sprintf("%d. %s\n   %s\n   %s", len(results)+1, title, href, snippet))
		if len(results) >= min(maxResults, 25) {
			break
		}
	}
	if len(results) == 0 {
		return "No results.", nil
	}
	return strings.Join(results, "\n"), nil
}

// urlQuery is urlparse(u).query.
func urlQuery(u string) string {
	if i := strings.IndexByte(u, '#'); i >= 0 {
		u = u[:i]
	}
	if i := strings.IndexByte(u, '?'); i >= 0 {
		return u[i+1:]
	}
	return ""
}

// parseQSFirst is parse_qs(q).get(key, [missing])[0]: pairs split on '&', blank values dropped.
func parseQSFirst(q, key string) (string, bool) {
	for _, pair := range strings.Split(q, "&") {
		k, v, ok := strings.Cut(pair, "=")
		if !ok || v == "" {
			continue
		}
		if pyUnquote(k, true) == key {
			return pyUnquote(v, true), true
		}
	}
	return "", false
}

// pyUnquote is urllib.parse.unquote (plus: unquote_plus): %XX runs decoded as UTF-8 with replacement, bad
// escapes left as they are.
func pyUnquote(s string, plus bool) string {
	if plus {
		s = strings.ReplaceAll(s, "+", " ")
	}
	if !strings.Contains(s, "%") {
		return s
	}
	var out strings.Builder
	var pend []byte
	flush := func() {
		if len(pend) > 0 {
			out.WriteString(PyDecodeUTF8(pend))
			pend = pend[:0]
		}
	}
	for i := 0; i < len(s); {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			pend = append(pend, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 3
			continue
		}
		flush()
		out.WriteByte(s[i])
		i++
	}
	flush()
	return out.String()
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

// pyIsDigits is str.isdigit() (non-empty, every rune a decimal digit or other digit).
func pyIsDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) && !unicode.Is(unicode.No, r) {
			return false
		}
	}
	return true
}

func rdapLookup(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	q := pyStripStr(a.Str("query", ""))
	var u string
	switch {
	case strings.HasPrefix(strings.ToUpper(q), "AS") && pyIsDigits(string([]rune(q)[2:])):
		u = RDAPBase + "/autnum/" + string([]rune(q)[2:])
	case net.ParseIP(q) != nil:
		u = RDAPBase + "/ip/" + q
	default:
		u = RDAPBase + "/domain/" + q
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/rdap+json")
	req.Header.Set("User-Agent", "python-httpx/0.28.1")
	resp, err := httpxClient(20*time.Second, true).Do(req)
	if err != nil {
		return "", httpErr(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == 404 {
		return "No RDAP record for " + q + ".", nil
	}
	if resp.StatusCode != 200 {
		return "", agent.Errorf("RDAP HTTP %d", resp.StatusCode)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var d map[string]any
	if err := dec.Decode(&d); err != nil {
		return "", &JSONDecodeError{err.Error()}
	}
	lines := []string{"source: " + httpxURL(resp.Request.URL)}
	for _, k := range []string{"ldhName", "handle", "name", "startAddress", "endAddress", "country", "type"} {
		if pyTruthy(d[k]) {
			lines = append(lines, k+": "+agent.PyStr(d[k]))
		}
	}
	if cidrs, ok := d["cidr0_cidrs"].([]any); ok && len(cidrs) > 0 {
		var parts []string
		for _, c := range cidrs {
			cm, _ := c.(map[string]any)
			p := cm["v4prefix"]
			if !pyTruthy(p) {
				p = cm["v6prefix"]
			}
			l, ok := cm["length"]
			if !ok {
				return "", &KeyError{"'length'"}
			}
			parts = append(parts, agent.PyStr(p)+"/"+agent.PyStr(l))
		}
		lines = append(lines, "cidr: "+strings.Join(parts, ", "))
	}
	if st, ok := d["status"].([]any); ok && len(st) > 0 {
		var parts []string
		for _, s := range st {
			parts = append(parts, agent.PyStr(s))
		}
		lines = append(lines, "status: "+strings.Join(parts, ", "))
	}
	for _, ev := range asList(d["events"]) {
		em, _ := ev.(map[string]any)
		lines = append(lines, agent.PyStr(em["eventAction"])+": "+agent.PyStr(em["eventDate"]))
	}
	for _, ns := range asList(d["nameservers"]) {
		nm, _ := ns.(map[string]any)
		lines = append(lines, "nameserver: "+agent.PyStr(nm["ldhName"]))
	}
	var walk func(ents []any, depth int)
	walk = func(ents []any, depth int) {
		for _, e := range ents {
			em, _ := e.(map[string]any)
			var roles []string
			for _, r := range asList(em["roles"]) {
				roles = append(roles, agent.PyStr(r))
			}
			var fn, org, email any
			if va, ok := em["vcardArray"].([]any); ok && len(va) > 1 {
				for _, it := range asList(va[1]) {
					item, _ := it.([]any)
					if len(item) < 4 {
						continue
					}
					switch item[0] {
					case "fn":
						fn = item[3]
					case "org":
						org = item[3]
					case "email":
						email = item[3]
					}
				}
			}
			var desc []string
			for _, x := range []any{fn, org, email} {
				if pyTruthy(x) && !strings.Contains(strings.ToUpper(agent.PyStr(x)), "REDACTED") {
					desc = append(desc, agent.PyStr(x))
				}
			}
			handle := ""
			if h, ok := em["handle"]; ok {
				handle = agent.PyStr(h)
			}
			lines = append(lines, strings.TrimRight(fmt.Sprintf("%sentity [%s] %s %s", strings.Repeat("  ", depth),
				strings.Join(roles, ","), handle, strings.Join(desc, " | ")), " \t\n\r\v\f"))
			walk(asList(em["entities"]), depth+1)
		}
	}
	walk(asList(d["entities"]), 0)
	return truncate(strings.Join(lines, "\n")), nil
}

type JSONDecodeError struct{ Msg string }

func (e *JSONDecodeError) Error() string { return e.Msg }

type KeyError struct{ Msg string }

func (e *KeyError) Error() string { return e.Msg }

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

// pyTruthy is Python truthiness of a decoded JSON value.
func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}
