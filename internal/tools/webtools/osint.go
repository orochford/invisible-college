package webtools

// OSINT tools (dixie/osint_tools.py): usernames, archives, passive domain recon, leaks, email headers, Reddit
// archives, Bluesky/Mastodon and Google dorks. This file has the shared helpers, username_search, the archive
// tools and dork_suggest; osint_recon.go the domain and web tools; osint_people.go leaks, email headers, Reddit
// and social.
//
// Regexes: Python's are Unicode-aware and RE2 has no lookaround or backreferences. \w is written
// [\p{L}\p{N}_], \d \p{Nd}, \s/\S the pySpace class; Sherlock's lookaround checks are rewritten as Go
// functions (sherlockRegex). \b stays RE2's ASCII word boundary (differs only next to non-ASCII letters).

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"dixie/internal/agent"
)

// Endpoints, variables so tests point them at httptest servers.
var (
	WaybackAvailableURL = "https://archive.org/wayback/available"
	ArchiveTodayNewest  = "https://archive.ph/newest/"
	WaybackCDXURL       = "https://web.archive.org/cdx/search/cdx"
	WaybackSaveBase     = "https://web.archive.org/save/"
	CrtShURL            = "https://crt.sh/"
	CertSpotterURL      = "https://api.certspotter.com/v1/issuances"
	HackerTargetHosts   = "https://api.hackertarget.com/hostsearch/"
	HackerTargetRevIP   = "https://api.hackertarget.com/reverseiplookup/"
	OTXDomainBase       = "https://otx.alienvault.com/api/v1/indicators/domain/" // + domain + /passive_dns
	InternetDBBase      = "https://internetdb.shodan.io/"
	IPInfoBase          = "https://ipinfo.io/" // + ip + /json
	HudsonRockBase      = "https://cavalier.hudsonrock.com/api/json/v2/osint-tools/search-by-"
	HIBPBase            = "https://haveibeenpwned.com/api/v3/breachedaccount/"
	ArcticShiftURL      = "https://arctic-shift.photon-reddit.com"
	BlueskyProfileURL   = "https://public.api.bsky.app/xrpc/app.bsky.actor.getProfile"
	BlueskySearchURL    = "https://public.api.bsky.app/xrpc/app.bsky.actor.searchActors"
	// MastodonLookupURL has {host} for the instance.
	MastodonLookupURL = "https://{host}/api/v1/accounts/lookup"

	// OsintTransport carries the OSINT tools' requests (nil = http.DefaultTransport); tests reroute with it.
	OsintTransport http.RoundTripper

	// Pauses between retries and pages (crt.sh, Arctic Shift), variables so tests run fast.
	crtshRetryDelay  = 2 * time.Second
	arcticRetryDelay = 1500 * time.Millisecond
	arcticPageDelay  = 350 * time.Millisecond
)

const (
	osintUA     = "dixie-flatline/0.1 (personal research tool)"
	osintAccept = "application/json, text/html;q=0.9, */*;q=0.5"
)

//go:embed data/sherlock_sites.json
var sherlockJSON []byte

//go:embed data/ghdb_dorks.json
var ghdbJSON []byte

func init() {
	for name, fn := range map[string]toolFn{
		"username_search": usernameSearch, "archive_lookup": archiveLookup, "archive_snapshots": archiveSnapshots,
		"archive_save": archiveSave, "subdomains": subdomainsTool, "ip_info": ipInfo, "reverse_ip": reverseIP,
		"web_fingerprint": webFingerprint, "js_secrets": jsSecrets, "leak_check": leakCheck,
		"email_headers": emailHeaders, "reddit_user": redditUser, "reddit_search": redditSearch,
		"social_lookup": socialLookup, "dork_suggest": dorkSuggest,
	} {
		add(name, pyTool(fn))
	}
}

// ------------------------------------------------------------------ Python-ish exceptions

// pyExc is a Python exception raised with raise() and caught by pyTry/pyTool, so code that Python wrote with
// try/except around many .get() calls keeps its shape.
type pyExc struct{ err error }

func raise(err error) { panic(pyExc{err}) }

func raiseT(typ, format string, a ...any) { raise(&pyTyped{typ, fmt.Sprintf(format, a...)}) }

// pyTry runs f and returns the Python exception it raised (nil if none).
func pyTry(f func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			pe, ok := r.(pyExc)
			if !ok {
				panic(r)
			}
			err = pe.err
		}
	}()
	f()
	return nil
}

// pyTool turns an exception raised in a tool into its error result.
func pyTool(fn toolFn) toolFn {
	return func(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (out string, err error) {
		if e := pyTry(func() { out, err = fn(ctx, env, call, a) }); e != nil {
			return "", e
		}
		return out, err
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		raise(err)
	}
	return v
}

// excName is type(exc).__name__.
func excName(err error) string {
	var te *agent.ToolError
	if errors.As(err, &te) {
		return "ToolError"
	}
	return agent.PyErrName(err)
}

// ------------------------------------------------------------------ Python value helpers

// pyType is type(v).__name__ of a decoded JSON value.
func pyType(v any) string {
	switch x := v.(type) {
	case map[string]any:
		return "dict"
	case json.Number:
		if strings.ContainsAny(x.String(), ".eE") {
			return "float"
		}
		return "int"
	}
	return pyTypeName(v)
}

// pget is v.get(k, def) (AttributeError when v is not a dict).
func pget(v any, k string, def any) any {
	m, ok := v.(map[string]any)
	if !ok {
		raise(&AttributeError{fmt.Sprintf("'%s' object has no attribute 'get'", pyType(v))})
	}
	if x, ok := m[k]; ok {
		return x
	}
	return def
}

// pidx is v[k] for a dict.
func pidx(v any, k string) any {
	m, ok := v.(map[string]any)
	if !ok {
		raiseT("TypeError", "'%s' object is not subscriptable", pyType(v))
	}
	x, ok := m[k]
	if !ok {
		raise(&KeyError{pyQuoteStr(k)})
	}
	return x
}

// piter is iterating a JSON value: a list's items, a string's characters, a dict's keys (sorted: the order is
// lost in decoding).
func piter(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case string:
		out := make([]any, 0, len(x))
		for _, r := range x {
			out = append(out, string(r))
		}
		return out
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]any, len(keys))
		for i, k := range keys {
			out[i] = k
		}
		return out
	}
	raiseT("TypeError", "'%s' object is not iterable", pyType(v))
	return nil
}

func pstr(v any) string { return agent.PyStr(v) }

// por is `v or def`.
func por(v, def any) any {
	if pyTruthy(v) {
		return v
	}
	return def
}

func pyQuoteStr(s string) string { return agent.PyRepr(s) }

// runes slices s[a:b] by characters (b < 0 = to the end), Python-style clamping.
func runeSlice(s string, a, b int) string {
	r := []rune(s)
	if b < 0 || b > len(r) {
		b = len(r)
	}
	if a > b {
		return ""
	}
	return string(r[a:b])
}

func runeLen(s string) int { return len([]rune(s)) }

// headN is s[:n] by characters.
func headN(s string, n int) string { return runeSlice(s, 0, n) }

func pyIsSpace(r rune) bool {
	return r == ' ' || (r >= '\t' && r <= '\r') || (r >= 0x1c && r <= 0x1f) || r == 0x85 || r == 0xa0 ||
		r == 0x1680 || (r >= 0x2000 && r <= 0x200a) || r == 0x2028 || r == 0x2029 || r == 0x202f || r == 0x205f || r == 0x3000
}

// pyFields is str.split() with no separator.
func pyFields(s string) []string { return strings.FieldsFunc(s, pyIsSpace) }

// pySplitlines is str.splitlines().
func pySplitlines(s string) []string {
	var out []string
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, string(rs[start:i]))
			start = i + 1
		case '\r':
			out = append(out, string(rs[start:i]))
			if i+1 < len(rs) && rs[i+1] == '\n' {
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

// digitValue is the value of a Unicode decimal digit (its place in its run of ten).
func digitValue(r rune) int {
	if r >= '0' && r <= '9' {
		return int(r - '0')
	}
	k := 0
	for unicode.IsDigit(r - rune(k) - 1) {
		k++
	}
	return k % 10
}

// pyIntStr is int(s) for a string: whitespace around, a sign, Unicode decimal digits with single underscores
// between them.
func pyIntStr(s string) (int64, bool) {
	t := strings.TrimFunc(s, pyIsSpace)
	neg := false
	if t != "" && (t[0] == '+' || t[0] == '-') {
		neg = t[0] == '-'
		t = t[1:]
	}
	if t == "" {
		return 0, false
	}
	var n int64
	prevUnderscore := true
	for _, r := range t {
		if r == '_' {
			if prevUnderscore {
				return 0, false
			}
			prevUnderscore = true
			continue
		}
		if !unicode.IsDigit(r) {
			return 0, false
		}
		n = n*10 + int64(digitValue(r))
		prevUnderscore = false
	}
	if prevUnderscore {
		return 0, false
	}
	if neg {
		n = -n
	}
	return n, true
}

// pyInt is int(v) of a decoded JSON value (ValueError / TypeError raised as Python does).
func pyInt(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, err := x.Float64()
		if err != nil {
			raiseT("ValueError", "invalid literal for int() with base 10: %s", pyQuoteStr(x.String()))
		}
		return int64(f)
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		if n, ok := pyIntStr(x); ok {
			return n
		}
		raiseT("ValueError", "invalid literal for int() with base 10: %s", pyQuoteStr(x))
	}
	raiseT("TypeError", "int() argument must be a string, a bytes-like object or a real number, not '%s'", pyType(v))
	return 0
}

// pyNum is a JSON number for sorting (score etc.); other values 0.
func pyNum(v any) float64 {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

// utcDate is _ts: a Unix time as YYYY-MM-DD (UTC), "?" when it isn't one.
func utcDate(v any) string {
	var ts int64
	if err := pyTry(func() { ts = pyInt(v) }); err != nil {
		return "?"
	}
	if ts < -62135596800 || ts > 253402300799 {
		return "?"
	}
	return time.Unix(ts, 0).UTC().Format("2006-01-02")
}

// pyURLQuote is urllib.parse.quote(s) (safe '/').
func pyURLQuote(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~/", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// urlHostname is urlparse(v).hostname ("" for None).
func urlHostname(v string) string {
	for _, c := range "\t\r\n" {
		v = strings.ReplaceAll(v, string(c), "")
	}
	i := strings.IndexByte(v, ':')
	if i > 0 {
		c0 := v[0]
		ok := c0 < 0x80 && unicode.IsLetter(rune(c0))
		for _, c := range v[:i] {
			if !(c < 0x80 && (unicode.IsLetter(c) || unicode.IsDigit(c) || c == '+' || c == '-' || c == '.')) {
				ok = false
			}
		}
		if ok {
			v = v[i+1:]
		}
	}
	if !strings.HasPrefix(v, "//") {
		return ""
	}
	net := v[2:]
	if j := strings.IndexAny(net, "/?#"); j >= 0 {
		net = net[:j]
	}
	if j := strings.LastIndexByte(net, '@'); j >= 0 {
		net = net[j+1:]
	}
	var host string
	if strings.Contains(net, "[") {
		_, rest, _ := strings.Cut(net, "[")
		host, _, _ = strings.Cut(rest, "]")
	} else {
		host, _, _ = strings.Cut(net, ":")
	}
	return strings.ToLower(host)
}

// osintHost is _host: a host name from a URL or name.
func osintHost(value string) string {
	v := pyStripStr(value)
	if strings.Contains(v, "://") {
		if h := urlHostname(v); h != "" {
			v = h
		}
	}
	v = strings.Trim(v, "/")
	v, _, _ = strings.Cut(v, "/")
	v, _, _ = strings.Cut(v, ":")
	return strings.TrimPrefix(strings.ToLower(v), "*.")
}

var (
	pyPrivate4 = prefixes("0.0.0.0/8", "10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24",
		"192.0.0.170/31", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"240.0.0.0/4", "255.255.255.255/32")
	pyPrivate4Except = prefixes("192.0.0.9/32", "192.0.0.10/32")
	pyShared4        = netip.MustParsePrefix("100.64.0.0/10")
	pyPrivate6       = prefixes("::1/128", "::/128", "::ffff:0:0/96", "64:ff9b:1::/48", "100::/64", "2001::/23",
		"2001:db8::/32", "2002::/16", "fc00::/7", "fe80::/10")
	pyPrivate6Except = prefixes("2001:1::1/128", "2001:1::2/128", "2001:3::/32", "2001:4:112::/48", "2001:20::/28",
		"2001:30::/28")
)

func prefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

func inAny(a netip.Addr, ps []netip.Prefix) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func pyIsPrivate(a netip.Addr) bool {
	a = a.WithZone("")
	if a.Is4In6() {
		a = a.Unmap()
	}
	if a.Is4() {
		return inAny(a, pyPrivate4) && !inAny(a, pyPrivate4Except)
	}
	return inAny(a, pyPrivate6) && !inAny(a, pyPrivate6Except)
}

// isPublicIP is _is_public_ip: ipaddress.ip_address(value).is_global (Python 3.12).
func isPublicIP(value string) bool {
	a, err := netip.ParseAddr(value)
	if err != nil {
		return false
	}
	if a.Is4() && pyShared4.Contains(a) {
		return false
	}
	return !pyIsPrivate(a)
}

// counter is collections.Counter with most_common's tie order (first counted first).
type counter[K comparable] struct {
	keys []K
	n    map[K]int
}

func newCounter[K comparable]() *counter[K] { return &counter[K]{n: map[K]int{}} }

func (c *counter[K]) add(k K) {
	if _, ok := c.n[k]; !ok {
		c.keys = append(c.keys, k)
	}
	c.n[k]++
}

func (c *counter[K]) mostCommon(n int) []K {
	ks := append([]K(nil), c.keys...)
	sort.SliceStable(ks, func(i, j int) bool { return c.n[ks[i]] > c.n[ks[j]] })
	if n >= 0 && len(ks) > n {
		ks = ks[:n]
	}
	return ks
}

// ------------------------------------------------------------------ HTTP (httpx.AsyncClient)

type hResp struct {
	Status  int
	Header  http.Header
	Body    []byte
	Text    string
	URL     string   // str(r.url)
	History []string // str(x.url) for r.history
}

// header is r.headers.get(k): repeated headers joined with ", ".
func (r *hResp) header(k string) string { return strings.Join(r.Header.Values(k), ", ") }

// JSON is r.json().
func (r *hResp) JSON() any { return must(pyJSONLoads(r.Body)) }

type hReq struct {
	Method   string
	URL      string
	Params   [][2]string
	Header   [][2]string // over the client's defaults
	JSONBody any
	Timeout  time.Duration
	NoFollow bool
	Bare     bool   // no _client() defaults (check_username's plain clients)
	UA       string // the client's User-Agent ("" = UA)
}

type UnsupportedProtocol struct{ Msg string }

func (e *UnsupportedProtocol) Error() string { return e.Msg }

type InvalidURL struct{ Msg string }

func (e *InvalidURL) Error() string { return e.Msg }

func encodeParams(ps [][2]string) string {
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = url.QueryEscape(p[0]) + "=" + url.QueryEscape(p[1])
	}
	return strings.Join(parts, "&")
}

// osDo sends one request as the Python tool's httpx client would.
func osDo(ctx context.Context, q hReq) (*hResp, error) {
	u := q.URL
	if len(q.Params) > 0 {
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u += sep + encodeParams(q.Params)
	}
	var body io.Reader
	var payload []byte
	if q.JSONBody != nil {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		enc.Encode(q.JSONBody)
		payload = bytes.TrimRight(b.Bytes(), "\n")
		body = bytes.NewReader(payload)
	}
	method := q.Method
	if method == "" {
		method = http.MethodGet
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, &UnsupportedProtocol{"Request URL is missing an 'http://' or 'https://' protocol."}
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, &InvalidURL{err.Error()}
	}
	ua := q.UA
	if ua == "" {
		ua = osintUA
	}
	req.Header.Set("User-Agent", ua)
	if q.Bare {
		req.Header.Set("Accept", "*/*")
	} else {
		req.Header.Set("Accept", osintAccept)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, h := range q.Header {
		req.Header.Set(h[0], h[1])
	}
	var hist []string
	c := &http.Client{Timeout: q.Timeout, Transport: OsintTransport}
	if q.NoFollow {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	} else {
		c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) > 20 {
				return errors.New("Exceeded maximum allowed redirects.")
			}
			hist = hist[:0]
			for _, v := range via {
				hist = append(hist, httpxURL(v.URL))
			}
			return nil
		}
	}
	resp, err := c.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) && strings.Contains(ue.Err.Error(), "unsupported protocol scheme") {
			return nil, &UnsupportedProtocol{ue.Err.Error()}
		}
		return nil, httpErr(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, httpErr(err)
	}
	return &hResp{Status: resp.StatusCode, Header: resp.Header, Body: b, Text: respText(resp, b),
		URL: httpxURL(resp.Request.URL), History: hist}, nil
}

// osGet is c.get(u, params=..., headers=...) on _client(timeout, ua).
func osGet(ctx context.Context, timeout time.Duration, ua, u string, params [][2]string, hdr ...[2]string) (*hResp, error) {
	return osDo(ctx, hReq{URL: u, Params: params, Header: hdr, Timeout: timeout, UA: ua})
}

// pyJSONLoads is json.loads of a response body (numbers kept as json.Number).
func pyJSONLoads(b []byte) (any, error) {
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		// Python's message for the common case: no JSON value where one should start
		i := len(b) - len(bytes.TrimLeft(b, " \t\r\n"))
		if i == len(b) || !strings.ContainsRune(`{["-0123456789tfnNI`, rune(b[i])) {
			pre := string(b[:i])
			line := strings.Count(pre, "\n") + 1
			col := i + 1
			if j := strings.LastIndexByte(pre, '\n'); j >= 0 {
				col = i - j
			}
			return nil, &JSONDecodeError{fmt.Sprintf("Expecting value: line %d column %d (char %d)", line, col, i)}
		}
		return nil, &JSONDecodeError{err.Error()}
	}
	if rest := bytes.TrimLeft(b[dec.InputOffset():], " \t\r\n"); len(rest) > 0 {
		return nil, &JSONDecodeError{fmt.Sprintf("Extra data: char %d", len(b)-len(rest))}
	}
	return v, nil
}

// normURL is _norm_url.
func normURL(u string) string {
	u = pyStripStr(u)
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return u
	}
	return "https://" + u
}

// nonDigits is re.sub(r"\D", "", s).
func nonDigits(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, s)
}

// ================================================================= usernames

var wafMarkers = []string{`<span id="challenge-error-text">`, "AwsWafIntegration.forceRefreshToken", "perimeterxIdentifiers",
	"cf-browser-verification", "/cdn-cgi/challenge-platform/"}

var (
	sherlockOnce  sync.Once
	sherlockSites map[string]map[string]any
)

func sherlock() map[string]map[string]any {
	sherlockOnce.Do(func() {
		dec := json.NewDecoder(bytes.NewReader(sherlockJSON))
		dec.UseNumber()
		if err := dec.Decode(&sherlockSites); err != nil {
			panic("webtools: sherlock_sites.json: " + err.Error())
		}
	})
	return sherlockSites
}

// fill is _fill: "{}" replaced by the username through strings, dicts and lists.
func fill(v any, username string) any {
	switch x := v.(type) {
	case string:
		return strings.ReplaceAll(x, "{}", username)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = fill(e, username)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = fill(e, username)
		}
		return out
	}
	return v
}

func strList(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		var out []string
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// classifyResponse is classify_response: claimed | available | waf | unknown, by the site's Sherlock rule.
func classifyResponse(info map[string]any, status int, text string) string {
	for _, m := range wafMarkers {
		if strings.Contains(text, m) {
			return "waf"
		}
	}
	kinds := strList(info["errorType"])
	has := func(k string) bool { return contains(kinds, k) }
	for _, k := range kinds {
		if k != "message" && k != "status_code" && k != "response_url" {
			return "unknown"
		}
	}
	state := "unknown"
	ok2xx := status >= 200 && status < 300
	if has("message") {
		state = "claimed"
		for _, m := range strList(info["errorMsg"]) {
			if strings.Contains(text, m) {
				state = "available"
				break
			}
		}
	}
	if has("status_code") && state != "available" {
		var codes []int64
		switch c := info["errorCode"].(type) {
		case json.Number:
			n, _ := c.Int64()
			codes = []int64{n}
		case []any:
			for _, e := range c {
				if n, ok := e.(json.Number); ok {
					i, _ := n.Int64()
					codes = append(codes, i)
				}
			}
		}
		state = "claimed"
		if !ok2xx {
			state = "available"
		}
		for _, c := range codes {
			if c == int64(status) {
				state = "available"
			}
		}
	}
	if has("response_url") && state != "available" {
		state = "available"
		if ok2xx {
			state = "claimed"
		}
	}
	return state
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// pyRegex compiles a Python pattern for RE2: \w and \d made Unicode as in Python, {,n} as {0,n}.
func pyRegex(p string) (*regexp.Regexp, error) {
	var b strings.Builder
	inClass := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '\\' && i+1 < len(p):
			n := p[i+1]
			i++
			switch n {
			case 'w':
				if inClass {
					b.WriteString(`\p{L}\p{N}_`)
				} else {
					b.WriteString(`[\p{L}\p{N}_]`)
				}
			case 'd':
				b.WriteString(`\p{Nd}`)
			case 'S':
				if inClass {
					b.WriteString(`\S`)
				} else {
					b.WriteString(`[^` + pySpace + `]`)
				}
			case 's':
				if inClass {
					b.WriteString(pySpace)
				} else {
					b.WriteString(`[` + pySpace + `]`)
				}
			default:
				b.WriteByte('\\')
				b.WriteByte(n)
			}
		case c == '[' && !inClass:
			inClass = true
			b.WriteByte(c)
			if i+1 < len(p) && p[i+1] == '^' {
				b.WriteByte('^')
				i++
			}
			if i+1 < len(p) && p[i+1] == ']' {
				b.WriteString(`\]`)
				i++
			}
		case c == ']' && inClass:
			inClass = false
			b.WriteByte(c)
		case c == '{' && !inClass && i+1 < len(p) && p[i+1] == ',':
			b.WriteString("{0")
		default:
			b.WriteByte(c)
		}
	}
	return regexp.Compile(b.String())
}

// sherlockRegex is re.search(rx, name) for a site's regexCheck. The lookaround patterns RE2 can't run are
// rewritten by hand.
func sherlockRegex(rx string) func(string) bool {
	if f, ok := sherlockRx.Load(rx); ok {
		return f.(func(string) bool)
	}
	f := sherlockRegexNew(rx)
	sherlockRx.Store(rx, f)
	return f
}

var sherlockRx sync.Map

func sherlockRegexNew(rx string) func(string) bool {
	if f, ok := sherlockRewrites[rx]; ok {
		return f
	}
	r, err := pyRegex(rx)
	if err != nil {
		return func(string) bool { return true }
	}
	return r.MatchString
}

// sherlockRewrites are the site patterns with lookaround (RE2 has none), as Go checks.
var sherlockRewrites = func() map[string]func(string) bool {
	re := regexp.MustCompile
	r1, r2, r3 := re(`^[a-zA-Z0-9_.-]{3,20}$`), re(`^[a-zA-Z0-9](?:-?[a-zA-Z0-9])*$`), re(`^[a-zA-Z0-9_.-]{2,255}$`)
	r4, r5, r6 := re(`^[a-zA-Z0-9-]{3,}$`), re(`^[^.\n]*$`), re(`^[\p{L}\p{N}_ -]{1,12}$`)
	return map[string]func(string) bool{
		`^(?![.-])[a-zA-Z0-9_.-]{3,20}$`:                      func(s string) bool { return r1.MatchString(s) && s[0] != '.' && s[0] != '-' },
		`^[a-zA-Z0-9](?:[a-zA-Z0-9]|-(?=[a-zA-Z0-9])){0,38}$`: func(s string) bool { return r2.MatchString(s) && len(s) <= 39 },
		`^(?!-)[a-zA-Z0-9_.-]{2,255}(?<!\.)$`: func(s string) bool {
			return r3.MatchString(s) && !strings.HasPrefix(s, "-") && !strings.HasSuffix(s, ".")
		},
		`^(?!-)[a-zA-Z0-9-]{3,}(?<!-)$`: func(s string) bool {
			return r4.MatchString(s) && !strings.HasPrefix(s, "-") && !strings.HasSuffix(s, "-")
		},
		`^((?!\.).)*$`: r5.MatchString,
		`^(?! )[\w -]{1,12}(?<! )$`: func(s string) bool {
			return r6.MatchString(s) && !strings.HasPrefix(s, " ") && !strings.HasSuffix(s, " ")
		},
	}
}()

type userRow struct {
	site, url, state string
	nsfw             bool
}

// checkUsername is check_username: every site's rule for one name, 32 requests at a time.
func checkUsername(ctx context.Context, username string, sites map[string]map[string]any) []userRow {
	names := make([]string, 0, len(sites))
	for n := range sites {
		names = append(names, n)
	}
	sort.Strings(names)
	rows := make([]userRow, len(names))
	sem := make(chan struct{}, 32)
	var wg sync.WaitGroup
	for i, name := range names {
		info := sites[name]
		row := &rows[i]
		*row = userRow{site: name, state: "unknown", nsfw: pyTruthy(info["isNSFW"])}
		if rx, ok := info["regexCheck"].(string); ok && rx != "" && !sherlockRegex(rx)(username) {
			row.state = "illegal"
			continue
		}
		u := pstr(fill(info["url"], strings.ReplaceAll(username, " ", "%20")))
		row.url = u
		probe := pstr(fill(u, username))
		if p, ok := info["urlProbe"]; ok {
			probe = pstr(fill(p, username))
		}
		kinds := strList(info["errorType"])
		method, _ := info["request_method"].(string)
		if method == "" {
			method = "GET"
			if s, _ := info["errorType"].(string); s == "status_code" {
				method = "HEAD"
			}
		}
		var hdr [][2]string
		if hm, ok := info["headers"].(map[string]any); ok {
			for k, v := range hm {
				if strings.ToLower(k) != "user-agent" {
					hdr = append(hdr, [2]string{k, pstr(v)})
				}
			}
		}
		var payload any
		if pyTruthy(info["request_payload"]) {
			payload = fill(info["request_payload"], username)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r, err := osDo(ctx, hReq{Method: method, URL: probe, Header: hdr, JSONBody: payload, Timeout: 15 * time.Second,
				NoFollow: contains(kinds, "response_url"), Bare: true, UA: osintUA})
			if err != nil {
				return
			}
			text := r.Text
			if method == "HEAD" {
				text = ""
			}
			row.state = classifyResponse(info, r.Status, text)
		}()
	}
	wg.Wait()
	return rows
}

func usernameSearch(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	username := strings.TrimLeft(pyStripStr(a.Str("username", "")), "@")
	if username == "" {
		return "", agent.Errorf("empty username")
	}
	pool := sherlock()
	if sites := a.StrList("sites"); len(sites) > 0 {
		wanted := map[string]bool{}
		for _, s := range sites {
			wanted[strings.ToLower(s)] = true
		}
		p := map[string]map[string]any{}
		for k, v := range pool {
			if wanted[strings.ToLower(k)] {
				p[k] = v
			}
		}
		pool = p
	}
	if !a.Bool("include_nsfw", false) {
		p := map[string]map[string]any{}
		for k, v := range pool {
			if !pyTruthy(v["isNSFW"]) {
				p[k] = v
			}
		}
		pool = p
	}
	started := time.Now()
	rb := make([]byte, 6)
	rand.Read(rb)
	control := "zq" + hex.EncodeToString(rb)
	var rows, ctrl []userRow
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); rows = checkUsername(ctx, username, pool) }()
	go func() { defer wg.Done(); ctrl = checkUsername(ctx, control, pool) }()
	wg.Wait()
	catchAll := map[string]bool{}
	for _, r := range ctrl {
		if r.state == "claimed" {
			catchAll[r.site] = true
		}
	}
	by := map[string]int{}
	var claimed []userRow
	var waf []string
	for _, r := range rows {
		by[r.state]++
		if r.state == "claimed" && !catchAll[r.site] {
			claimed = append(claimed, r)
		}
		if r.state == "waf" {
			waf = append(waf, r.site)
		}
	}
	sort.SliceStable(claimed, func(i, j int) bool { return strings.ToLower(claimed[i].site) < strings.ToLower(claimed[j].site) })
	out := []string{fmt.Sprintf("username '%s': %d account(s) found on %d sites checked in %.0fs", username, len(claimed),
		len(rows), time.Since(started).Seconds()),
		fmt.Sprintf("(left out: %d sites that also 'found' a random control name, %d blocked by WAF, %d errors, %d name not allowed)",
			len(catchAll), by["waf"], by["unknown"], by["illegal"]), ""}
	for _, r := range claimed {
		line := "- " + r.site + ": " + r.url
		if r.nsfw {
			line += " (nsfw)"
		}
		out = append(out, line)
	}
	if by["waf"] > 0 {
		sort.Strings(waf)
		out = append(out, "\nWAF-blocked (could not tell): "+strings.Join(waf, ", "))
	}
	out = append(out, "\nA hit means the URL exists for that name, not that it is the same person; open profiles before "+
		"linking identities.")
	return truncate(strings.Join(out, "\n")), nil
}

// ================================================================== archives

var archiveTodayRe = regexp.MustCompile(`archive\.(ph|today|is|li|vn|fo|md)/[\p{L}\p{N}_]{4,}`)

func archiveLookup(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	u := normURL(a.Str("url", ""))
	ts := headN(nonDigits(a.Str("date", "")), 14)
	var out []string
	wayback := func() string {
		_, bare, _ := strings.Cut(u, "://")
		for _, form := range []string{u, bare} {
			params := [][2]string{{"url", form}}
			if ts != "" {
				params = append(params, [2]string{"timestamp", ts})
			}
			r := must(osGet(ctx, 30*time.Second, "", WaybackAvailableURL, params))
			snap := por(pget(por(pget(r.JSON(), "archived_snapshots", nil), map[string]any{}), "closest", nil), map[string]any{})
			if pyTruthy(snap) {
				tv := pget(snap, "timestamp", "")
				t, ok := tv.(string)
				if !ok {
					raiseT("TypeError", "'%s' object is not subscriptable", pyType(tv))
				}
				return fmt.Sprintf("Wayback: %s (%s-%s-%s, HTTP %s)", pstr(pget(snap, "url", nil)), runeSlice(t, 0, 4),
					runeSlice(t, 4, 6), runeSlice(t, 6, 8), pstr(pget(snap, "status", nil)))
			}
		}
		return "Wayback: no snapshot"
	}
	today := func() string {
		r := must(osGet(ctx, 30*time.Second, "", ArchiveTodayNewest+u, nil))
		if r.Status == 200 && archiveTodayRe.MatchString(r.URL) {
			return "archive.today: " + r.URL
		}
		return fmt.Sprintf("archive.today: none found (HTTP %d)", r.Status)
	}
	for _, job := range []struct {
		name string
		fn   func() string
	}{{"Wayback", wayback}, {"archive.today", today}} {
		var line string
		if err := pyTry(func() { line = job.fn() }); err != nil {
			line = fmt.Sprintf("%s: error %s: %s", job.name, excName(err), err.Error())
		}
		out = append(out, line)
	}
	return u + "\n" + strings.Join(out, "\n"), nil
}

func archiveSnapshots(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	u := a.Str("url", "")
	since, until := a.Str("since", ""), a.Str("until", "")
	limit, err := intArg(a, "limit", 30)
	if err != nil {
		return "", err
	}
	changesOnly := a.Bool("changes_only", true)
	_, bare, _ := strings.Cut(normURL(u), "://")
	params := [][2]string{{"url", bare}, {"output", "json"}, {"limit", strconv.Itoa(min(max(limit, 1), 200))},
		{"fl", "timestamp,original,statuscode,mimetype,digest,length"}}
	if since != "" {
		params = append(params, [2]string{"from", nonDigits(since)})
	}
	if until != "" {
		params = append(params, [2]string{"to", nonDigits(until)})
	}
	if changesOnly {
		params = append(params, [2]string{"collapse", "digest"})
	}
	r, err := osGet(ctx, 60*time.Second, "", WaybackCDXURL, params)
	if err != nil {
		return "", err
	}
	if r.Status != 200 {
		return "", agent.Errorf("Wayback CDX HTTP %d: %s", r.Status, headN(r.Text, 200))
	}
	var rows []any
	if pyStripStr(r.Text) != "" {
		v := r.JSON()
		l, ok := v.([]any)
		if !ok {
			if m, ok := v.(map[string]any); ok && len(m) <= 1 {
				l = make([]any, len(m))
			} else {
				return "", &TypeError{"unexpected CDX reply"}
			}
		}
		rows = l
	}
	if len(rows) <= 1 {
		s := "No Wayback snapshots for " + u
		if since != "" || until != "" {
			s += " in that range"
		}
		return s, nil
	}
	head := piter(rows[0])
	lines := []string{fmt.Sprintf("%d snapshot(s) of %s", len(rows)-1, u)}
	if changesOnly {
		lines[0] += " (content changes only)"
	}
	for _, row := range rows[1:] {
		d := map[string]any{}
		vals := piter(row)
		for i := 0; i < len(head) && i < len(vals); i++ {
			d[pstr(head[i])] = vals[i]
		}
		t := pstr(pidx(d, "timestamp"))
		lines = append(lines, fmt.Sprintf("- %s-%s-%s %s:%s  HTTP %s  %s bytes  https://web.archive.org/web/%s/%s",
			runeSlice(t, 0, 4), runeSlice(t, 4, 6), runeSlice(t, 6, 8), runeSlice(t, 8, 10), runeSlice(t, 10, 12),
			pstr(pget(d, "statuscode", nil)), pstr(pget(d, "length", "?")), t, pstr(pidx(d, "original"))))
	}
	return truncate(strings.Join(lines, "\n")), nil
}

func archiveSave(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	u := normURL(a.Str("url", ""))
	r, err := osGet(ctx, 120*time.Second, "", WaybackSaveBase+u, nil)
	if err != nil {
		return "", err
	}
	loc := r.header("content-location")
	if loc == "" && strings.Contains(r.URL, "/web/") {
		loc = r.URL
	}
	if r.Status >= 400 && loc == "" {
		return "", agent.Errorf("Wayback save failed: HTTP %d %s", r.Status, headN(r.Text, 200))
	}
	switch {
	case strings.HasPrefix(loc, "/"):
		return "saved: https://web.archive.org" + loc, nil
	case loc != "":
		return "saved: " + loc, nil
	}
	return "saved: " + r.URL, nil
}

// ===================================================================== dorks

type ghdbCat struct {
	name  string
	dorks []string
}

var (
	ghdbOnce sync.Once
	ghdbCats []ghdbCat
)

// ghdb is the GHDB categories in the file's order.
func ghdb() []ghdbCat {
	ghdbOnce.Do(func() {
		dec := json.NewDecoder(bytes.NewReader(ghdbJSON))
		if t, err := dec.Token(); err != nil || t != json.Delim('{') {
			panic("webtools: ghdb_dorks.json is not an object")
		}
		for dec.More() {
			k, _ := dec.Token()
			var ds []string
			if err := dec.Decode(&ds); err != nil {
				panic("webtools: ghdb_dorks.json: " + err.Error())
			}
			ghdbCats = append(ghdbCats, ghdbCat{k.(string), ds})
		}
	})
	return ghdbCats
}

func dorkSuggest(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	category, domain, contains := a.Str("category", ""), a.Str("domain", ""), a.Str("contains", "")
	limit, err := intArg(a, "limit", 25)
	if err != nil {
		return "", err
	}
	db := ghdb()
	if category == "" && contains == "" {
		lines := []string{"GHDB categories:"}
		for _, c := range db {
			lines = append(lines, fmt.Sprintf("- %s (%d)", c.name, len(c.dorks)))
		}
		return strings.Join(lines, "\n"), nil
	}
	var cats []ghdbCat
	for _, c := range db {
		if category == "" || strings.Contains(strings.ToLower(c.name), strings.ToLower(category)) {
			cats = append(cats, c)
		}
	}
	if len(cats) == 0 {
		return "", agent.Errorf("no category matching '%s'; call without arguments to list them", category)
	}
	var pool []string
	var names []string
	for _, c := range cats {
		names = append(names, c.name)
		for _, d := range c.dorks {
			if contains == "" || strings.Contains(strings.ToLower(d), strings.ToLower(contains)) {
				pool = append(pool, d)
			}
		}
	}
	site := ""
	if domain != "" {
		site = "site:" + osintHost(domain) + " "
	}
	head := fmt.Sprintf("%d dork(s) in %s", len(pool), strings.Join(names, ", "))
	if contains != "" {
		head += " containing '" + contains + "'"
	}
	lines := []string{head}
	for i, d := range pool {
		if i >= max(1, min(limit, 200)) {
			break
		}
		lines = append(lines, "- "+site+d)
	}
	return truncate(strings.Join(lines, "\n")), nil
}
