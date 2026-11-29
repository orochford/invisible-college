package sourcecheck

// URLs (dixie/sourcecheck/urls.py): one canonical form, wrapper unwrapping and the fetch guard, written against
// Python's urllib.parse (urlsplit, parse_qsl, quote, urlencode) so the canonical URL, the key every table is
// searched by, comes out the same.

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var trackingParams = setOf(
	"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content", "utm_id", "utm_name",
	"fbclid", "gclid", "dclid", "msclkid", "mc_cid", "mc_eid", "igshid", "yclid", "twclid",
	"_ga", "_gl", "ref", "ref_src", "ref_url", "source", "cmpid", "ncid", "sr_share", "ocid",
	"guccounter", "guce_referrer", "guce_referrer_sig", "smid", "smtyp", "share", "spm",
	"s_cid", "ito", "mbid", "CMP", "cmp", "at_medium", "at_campaign", "ei", "ved", "usg")

var secondLevel = setOf(
	"co.uk", "org.uk", "ac.uk", "gov.uk", "me.uk", "net.uk", "co.jp", "ne.jp", "or.jp", "co.in",
	"net.in", "org.in", "com.au", "net.au", "org.au", "gov.au", "co.nz", "com.br", "com.cn",
	"com.hk", "com.sg", "com.tw", "co.za", "co.kr", "com.mx", "com.ar", "com.tr", "co.il")

// RegisteredDomain is urls.registered_domain: bbc.co.uk from www.bbc.co.uk.
func RegisteredDomain(host string) string {
	parts := strings.Split(strings.TrimRight(pyLower(host), "."), ".")
	if len(parts) >= 3 && secondLevel[strings.Join(parts[len(parts)-2:], ".")] {
		return strings.Join(parts[len(parts)-3:], ".")
	}
	if len(parts) >= 2 {
		return strings.Join(parts[len(parts)-2:], ".")
	}
	return pyLower(host)
}

// splitURL is urllib.parse.urlsplit's result.
type splitURL struct {
	Scheme, Netloc, Path, Query, Fragment string
}

func isSchemeChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'
}

// urlsplit is urllib.parse.urlsplit (Python 3.12); ok is false where Python raises ValueError.
func urlsplit(url string) (splitURL, bool) {
	var p splitURL
	url = strings.TrimLeftFunc(url, func(r rune) bool { return r <= ' ' })
	url = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(url)
	if i := strings.IndexByte(url, ':'); i > 0 && url[0] < utf8.RuneSelf && (url[0] >= 'a' && url[0] <= 'z' || url[0] >= 'A' && url[0] <= 'Z') {
		ok := true
		for k := 0; k < i; k++ {
			if !isSchemeChar(url[k]) {
				ok = false
				break
			}
		}
		if ok {
			p.Scheme, url = strings.ToLower(url[:i]), url[i+1:]
		}
	}
	if strings.HasPrefix(url, "//") {
		rest := url[2:]
		end := len(rest)
		for _, c := range "/?#" {
			if k := strings.IndexRune(rest, c); k >= 0 && k < end {
				end = k
			}
		}
		p.Netloc, url = rest[:end], rest[end:]
		if strings.Contains(p.Netloc, "[") != strings.Contains(p.Netloc, "]") {
			return p, false
		}
	}
	if i := strings.IndexByte(url, '#'); i >= 0 {
		url, p.Fragment = url[:i], url[i+1:]
	}
	if i := strings.IndexByte(url, '?'); i >= 0 {
		url, p.Query = url[:i], url[i+1:]
	}
	p.Path = url
	return p, true
}

// hostinfo is SplitResult._hostinfo: (hostname as written, port string, whether a port separator was there).
func (p splitURL) hostinfo() (string, string, bool) {
	hi := p.Netloc
	if i := strings.LastIndexByte(hi, '@'); i >= 0 {
		hi = hi[i+1:]
	}
	if i := strings.IndexByte(hi, '['); i >= 0 {
		rest := hi[i+1:]
		j := strings.IndexByte(rest, ']')
		if j < 0 {
			return rest, "", false
		}
		host, after := rest[:j], rest[j+1:]
		if k := strings.IndexByte(after, ':'); k >= 0 {
			return host, after[k+1:], true
		}
		return host, "", false
	}
	if k := strings.IndexByte(hi, ':'); k >= 0 {
		return hi[:k], hi[k+1:], true
	}
	return hi, "", false
}

// Hostname is SplitResult.hostname ("" for None).
func (p splitURL) Hostname() string {
	h, _, _ := p.hostinfo()
	if h == "" {
		return ""
	}
	if i := strings.IndexByte(h, '%'); i >= 0 {
		return pyLower(h[:i]) + h[i:]
	}
	return pyLower(h)
}

// Port is SplitResult.port: (port, present, ok); ok false where Python raises ValueError.
func (p splitURL) Port() (int, bool, bool) {
	_, port, have := p.hostinfo()
	if !have {
		return 0, false, true
	}
	if port == "" {
		return 0, false, false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return 0, false, false
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n > 65535 {
		return 0, false, false
	}
	return n, true, true
}

// HostOf is urls.host_of.
func HostOf(url string) string {
	p, ok := urlsplit(url)
	if !ok {
		return ""
	}
	return p.Hostname()
}

func isHex(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

func unhex(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

// pyUnquote is urllib.parse.unquote (UTF-8, errors="replace"): ASCII runs are percent-decoded, other characters
// kept.
func pyUnquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var out strings.Builder
	i := 0
	for i < len(s) {
		if s[i] >= utf8.RuneSelf {
			j := i
			for j < len(s) && s[j] >= utf8.RuneSelf {
				j++
			}
			out.WriteString(s[i:j])
			i = j
			continue
		}
		j := i
		for j < len(s) && s[j] < utf8.RuneSelf {
			j++
		}
		run := s[i:j]
		var b []byte
		for k := 0; k < len(run); k++ {
			if run[k] == '%' && k+2 < len(run) && isHex(run[k+1]) && isHex(run[k+2]) {
				b = append(b, unhex(run[k+1])<<4|unhex(run[k+2]))
				k += 2
				continue
			}
			b = append(b, run[k])
		}
		out.WriteString(strings.ToValidUTF8(decodeReplace(b), "�"))
		i = j
	}
	return out.String()
}

// decodeReplace decodes UTF-8 bytes with errors="replace" (one U+FFFD per invalid sequence, as CPython does
// for the common cases).
func decodeReplace(b []byte) string {
	var sb strings.Builder
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n <= 1 {
			sb.WriteRune('�')
			b = b[1:]
			continue
		}
		sb.WriteRune(r)
		b = b[n:]
	}
	return sb.String()
}

const alwaysSafe = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_.-~"

// pyQuote is urllib.parse.quote(s, safe).
func pyQuote(s, safe string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < utf8.RuneSelf && (strings.IndexByte(alwaysSafe, c) >= 0 || strings.IndexByte(safe, c) >= 0) {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

// pyQuotePlus is urllib.parse.quote_plus(s, safe="").
func pyQuotePlus(s string) string {
	if !strings.Contains(s, " ") {
		return pyQuote(s, "")
	}
	return strings.ReplaceAll(pyQuote(s, " "), " ", "+")
}

type kv struct{ K, V string }

// parseQSL is urllib.parse.parse_qsl(qs, keep_blank_values).
func parseQSL(qs string, keepBlank bool) []kv {
	var out []kv
	if qs == "" {
		return out
	}
	for _, nv := range strings.Split(qs, "&") {
		if nv == "" {
			continue
		}
		k, v, has := strings.Cut(nv, "=")
		if !has {
			if !keepBlank {
				continue
			}
		}
		if v != "" || keepBlank {
			out = append(out, kv{pyUnquote(strings.ReplaceAll(k, "+", " ")), pyUnquote(strings.ReplaceAll(v, "+", " "))})
		}
	}
	return out
}

var multiSlash = regexp.MustCompile(`/{2,}`)

// Canonical is urls.canonical: the input unchanged when it does not parse.
func Canonical(url string) string {
	u := pyStrip(url)
	if u == "" {
		return ""
	}
	p, ok := urlsplit(u)
	if !ok {
		return u
	}
	scheme := p.Scheme
	if scheme == "" {
		scheme = "http"
	}
	scheme = strings.ToLower(scheme)
	host := p.Hostname()
	if host == "" {
		return u
	}
	port, has, ok := p.Port()
	if !ok {
		return u // Python raises here; the page check of such a URL fails
	}
	if has && port != 0 && !((scheme == "http" && port == 80) || (scheme == "https" && port == 443)) {
		host = host + ":" + strconv.Itoa(port)
	}
	path := p.Path
	if path == "" {
		path = "/"
	}
	path = multiSlash.ReplaceAllString(path, "/")
	var q []kv
	for _, x := range parseQSL(p.Query, true) {
		if !trackingParams[x.K] && !strings.HasPrefix(pyLower(x.K), "utm_") {
			q = append(q, x)
		}
	}
	sort.SliceStable(q, func(i, j int) bool {
		if q[i].K != q[j].K {
			return q[i].K < q[j].K
		}
		return q[i].V < q[j].V
	})
	var qs []string
	for _, x := range q {
		qs = append(qs, pyQuotePlus(x.K)+"="+pyQuotePlus(x.V))
	}
	path = pyQuote(pyUnquote(path), "/%:@!$&'()*+,;=~-._")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	out := scheme + "://" + host + path
	if len(qs) > 0 {
		out += "?" + strings.Join(qs, "&")
	}
	return out
}

var gnArticle = regexp.MustCompile(`^https?://news\.google\.com/(?:rss/)?articles/([A-Za-z0-9_\-]+)`)
var urlInBytes = regexp.MustCompile(`https?://[^\x00-\x20"'<>]+`)

// IsWrapper is urls.is_wrapper.
func IsWrapper(url string) bool {
	h := HostOf(url)
	if h == "news.google.com" {
		return true
	}
	p, _ := urlsplit(url)
	return strings.HasSuffix(h, "google.com") && (p.Path == "/url" || p.Path == "/url/")
}

// Unwrap is urls.unwrap: the URL inside a Google News or google.com/url wrapper, when it can be read without a
// request; "" otherwise.
func Unwrap(url string) string {
	p, ok := urlsplit(url)
	if !ok {
		return ""
	}
	h := p.Hostname()
	if strings.HasSuffix(h, "google.com") && strings.TrimRight(p.Path, "/") == "/url" {
		q := map[string]string{}
		for _, x := range parseQSL(p.Query, false) {
			q[x.K] = x.V
		}
		target := q["url"]
		if target == "" {
			target = q["q"]
		}
		if target != "" && strings.HasPrefix(target, "http") {
			return target
		}
		return ""
	}
	if m := gnArticle.FindStringSubmatch(url); m != nil {
		tok := m[1]
		pad := (4 - len(tok)%4) % 4
		raw, err := base64.URLEncoding.DecodeString(tok + strings.Repeat("=", pad))
		if err != nil {
			return ""
		}
		for _, c := range urlInBytes.FindAll(raw, -1) {
			s := strings.ToValidUTF8(string(c), "")
			if !strings.Contains(s, "google.com") {
				return s
			}
		}
	}
	return ""
}

var notGlobal4 = prefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/29", "192.0.0.170/31", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
	"203.0.113.0/24", "240.0.0.0/4", "255.255.255.255/32")
var notGlobal6 = prefixes("::1/128", "::/128", "::ffff:0:0/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32",
	"2002::/16", "fc00::/7", "fe80::/10")
var global6 = prefixes("2001:1::1/128", "2001:1::2/128", "2001:3::/32", "2001:4:112::/48", "2001:20::/28", "2001:30::/28")

func prefixes(xs ...string) []netip.Prefix {
	var out []netip.Prefix
	for _, x := range xs {
		out = append(out, netip.MustParsePrefix(x))
	}
	return out
}

// isGlobal is ipaddress.ip_address(x).is_global.
func isGlobal(a netip.Addr) bool {
	a = a.WithZone("")
	if a.Is4() {
		for _, p := range notGlobal4 {
			if p.Contains(a) {
				return false
			}
		}
		return true
	}
	for _, p := range global6 {
		if p.Contains(a) {
			return true
		}
	}
	for _, p := range notGlobal6 {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// Resolver looks a host name up for the fetch guard; tests replace it.
var Resolver = func(ctx context.Context, host string) ([]string, error) {
	addrs, err := net.DefaultResolver.LookupHost(ctx, host)
	return addrs, err
}

// FetchAllowed is urls.fetch_allowed: (allowed, reason). The direct fetcher calls it before any request.
func FetchAllowed(ctx context.Context, url string, resolve bool) (bool, string) {
	p, ok := urlsplit(url)
	if !ok {
		return false, "url does not parse"
	}
	if p.Scheme != "http" && p.Scheme != "https" {
		return false, fmt.Sprintf("scheme %s is not fetched", PyRepr(p.Scheme))
	}
	host := p.Hostname()
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return false, "local host names are not fetched"
	}
	if a, err := netip.ParseAddr(host); err == nil {
		if !isGlobal(a) {
			return false, "private or loopback address"
		}
		return true, ""
	}
	if !resolve {
		return true, ""
	}
	addrs, err := Resolver(ctx, host)
	if err != nil {
		return false, "host does not resolve"
	}
	for _, s := range addrs {
		a, err := netip.ParseAddr(s)
		if err != nil {
			continue
		}
		if !isGlobal(a) {
			return false, host + " resolves to a private or loopback address"
		}
	}
	return true, ""
}

// SamePage is urls.same_page.
func SamePage(a, b string) bool { return Canonical(a) == Canonical(b) }

var digits4OrDash = regexp.MustCompile(`\d{4,}|-`)

// PathChanged is urls.path_changed: "" when the final URL is the same page, "home" for the site's front page or a
// bare section, "other" for a different path.
func PathChanged(original, final string) string {
	if final == "" || SamePage(original, final) {
		return ""
	}
	po, _ := urlsplit(original)
	pf, _ := urlsplit(final)
	op, fp := strings.Trim(po.Path, "/"), strings.Trim(pf.Path, "/")
	if RegisteredDomain(HostOf(original)) == RegisteredDomain(HostOf(final)) {
		if op != "" && (fp == "" || strings.Count(fp, "/") == 0 && runeLen(fp) <= 24 && !digits4OrDash.MatchString(fp)) {
			return "home"
		}
	}
	if fp != op {
		return "other"
	}
	return ""
}

// PyRepr is repr(str).
func PyRepr(s string) string {
	q := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(q):
			b.WriteByte('\\')
			b.WriteByte(q)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r >= 0x80 && !isPrintableRune(r):
			switch {
			case r <= 0xff:
				fmt.Fprintf(&b, `\x%02x`, r)
			case r <= 0xffff:
				fmt.Fprintf(&b, `\u%04x`, r)
			default:
				fmt.Fprintf(&b, `\U%08x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// isPrintableRune is str.isprintable() for one non-ASCII character (Go's IsPrint is close: graphic, no spaces
// other than U+0020).
func isPrintableRune(r rune) bool { return unicode.IsPrint(r) }
