package webtools

// OSINT on people: leak_check, email_headers, reddit_user, reddit_search, social_lookup.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"dixie/internal/agent"
)

// ===================================================================== leaks

var (
	emailFull  = mustPy(`\A(?:[\w.+-]+@[\w-]+\.[\w.-]+)\z`)
	domainFull = regexp.MustCompile(`\A(?:(?:[a-zA-Z0-9-]+\.)+[a-zA-Z]{2,})\z`)
)

// classifyTarget is classify_target.
func classifyTarget(target string) string {
	t := pyStripStr(target)
	switch {
	case emailFull.MatchString(t):
		return "email"
	case domainFull.MatchString(t):
		return "domain"
	}
	return "username"
}

// isPyInt is isinstance(v, int) for a decoded JSON value (bool included, as in Python).
func isPyInt(v any) (int64, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		if strings.ContainsAny(x.String(), ".eE") {
			return 0, false
		}
		n, err := x.Int64()
		return n, err == nil
	}
	return 0, false
}

func leakCheck(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	target := pyStripStr(a.Str("target", ""))
	kind := classifyTarget(target)
	out := []string{fmt.Sprintf("%s (%s)", target, kind)}
	const timeout = 60 * time.Second
	if err := pyTry(func() {
		r := must(osGet(ctx, timeout, osintUA, HudsonRockBase+kind, [][2]string{{kind, target}}))
		var d any = map[string]any{}
		if r.Status == 200 {
			d = r.JSON()
		}
		if kind == "domain" {
			emp, users := pget(d, "employees", json.Number("0")), pget(d, "users", json.Number("0"))
			tp := pget(d, "third_parties", json.Number("0"))
			s := fmt.Sprintf("Hudson Rock: %s employee and %s user machines infected", pstr(emp), pstr(users))
			if pyTruthy(tp) {
				s += fmt.Sprintf(", %s third parties", pstr(tp))
			}
			if m := pget(d, "message", nil); pyTruthy(m) {
				s += "; " + pstr(m)
			}
			out = append(out, s)
			le, lu := pget(d, "last_employee_compromised", nil), pget(d, "last_user_compromised", nil)
			if pyTruthy(le) || pyTruthy(lu) {
				out = append(out, fmt.Sprintf("  last compromised: employee %s, user %s", headN(pstr(por(le, "-")), 10),
					headN(pstr(por(lu, "-")), 10)))
			}
			if fam, ok := pget(d, "stealerFamilies", nil).(map[string]any); ok {
				type fv struct {
					v    int64
					f    string
					text string
				}
				var fams []fv
				for f, v := range fam {
					if n, ok := isPyInt(v); ok && f != "total" {
						fams = append(fams, fv{n, f, pstr(v)})
					}
				}
				sort.Slice(fams, func(i, j int) bool {
					if fams[i].v != fams[j].v {
						return fams[i].v > fams[j].v
					}
					return fams[i].f > fams[j].f
				})
				var parts []string
				for _, x := range fams[:min(8, len(fams))] {
					parts = append(parts, x.f+" "+x.text)
				}
				out = append(out, "  families: "+strings.Join(parts, ", "))
			}
			urls := piter(por(pget(por(pget(d, "data", nil), map[string]any{}), "employees_urls", nil), []any{}))
			if len(urls) > 8 {
				urls = urls[:8]
			}
			if len(urls) > 0 {
				var parts []string
				for _, u := range urls {
					parts = append(parts, pstr(pget(u, "url", nil))+" ×"+pstr(pget(u, "occurrence", nil)))
				}
				out = append(out, "  employee login URLs seen in logs: "+strings.Join(parts, ", "))
			}
			return
		}
		stealers := piter(por(pget(d, "stealers", nil), []any{}))
		if len(stealers) > 0 {
			out = append(out, fmt.Sprintf("Hudson Rock: %d infected machine(s)", len(stealers)))
		} else {
			why := pget(d, "message", nil)
			ws := fmt.Sprintf("HTTP %d", r.Status)
			if pyTruthy(why) {
				ws = pstr(why)
			}
			out = append(out, "Hudson Rock: not found ("+ws+")")
		}
		for _, s := range stealers[:min(10, len(stealers))] {
			out = append(out, fmt.Sprintf("  - %s %s %s; %s user and %s corporate logins",
				headN(pstr(pget(s, "date_compromised", "?")), 10), pstr(por(pget(s, "stealer_family", nil), "")),
				pstr(por(pget(s, "operating_system", nil), "")), pstr(pget(s, "total_user_services", "?")),
				pstr(pget(s, "total_corporate_services", "?"))))
		}
	}); err != nil {
		out = append(out, "Hudson Rock: error "+excName(err))
	}
	key := os.Getenv("HIBP_API_KEY")
	switch {
	case kind == "email" && key != "":
		if err := pyTry(func() {
			r := must(osGet(ctx, timeout, osintUA, HIBPBase+pyURLQuote(target), [][2]string{{"truncateResponse", "false"}},
				[2]string{"hibp-api-key", key}, [2]string{"User-Agent", "dixie-flatline"}))
			switch r.Status {
			case 404:
				out = append(out, "HIBP: not in any breach")
			case 200:
				br := piter(r.JSON())
				out = append(out, fmt.Sprintf("HIBP: %d breach(es)", len(br)))
				sorted := append([]any(nil), br...)
				dates := make([]string, len(sorted))
				for i, b := range sorted {
					dates[i] = pstr(pget(b, "BreachDate", ""))
				}
				idx := make([]int, len(sorted))
				for i := range idx {
					idx[i] = i
				}
				sort.SliceStable(idx, func(i, j int) bool { return dates[idx[i]] > dates[idx[j]] })
				for _, i := range idx[:min(20, len(idx))] {
					b := sorted[i]
					out = append(out, fmt.Sprintf("  - %s (%s): %s", pstr(pidx(b, "Name")), pstr(pget(b, "BreachDate", "?")),
						joinStrs(pget(b, "DataClasses", []any{}), 6)))
				}
			default:
				out = append(out, fmt.Sprintf("HIBP: HTTP %d", r.Status))
			}
		}); err != nil {
			out = append(out, "HIBP: error "+excName(err))
		}
	case kind == "email":
		out = append(out, "HIBP: skipped (set HIBP_API_KEY with /key HIBP_API_KEY)")
	}
	out = append(out, "Absence means not found in these sources at query time, not that nothing leaked.")
	return strings.Join(out, "\n"), nil
}

// ============================================================ email headers

type mailHeader struct{ name, value string }

// splitLinesKeep splits on \r\n, \r and \n, keeping the line ends (feedparser's NLCRE_crack).
func splitLinesKeep(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\n':
			out = append(out, s[start:i+1])
			start = i + 1
		case '\r':
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
			out = append(out, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// isHeaderLine is feedparser's headerRE: ^(From |[\041-\071\073-\176]*:|[\t ]).
func isHeaderLine(l string) bool {
	if strings.HasPrefix(l, "From ") || strings.HasPrefix(l, "\t") || strings.HasPrefix(l, " ") {
		return true
	}
	for i := 0; i < len(l); i++ {
		c := l[i]
		if c == ':' {
			return true
		}
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return false
}

// parseMailHeaders is email.parser.HeaderParser().parsestr(raw, headersonly=True) with the compat32 policy:
// the headers in order, values as written (folds kept, line ends stripped at the end).
func parseMailHeaders(raw string) []mailHeader {
	var lines []string
	for _, l := range splitLinesKeep(raw) {
		if !isHeaderLine(l) {
			break
		}
		lines = append(lines, l)
	}
	var out []mailHeader
	var last []string
	flush := func() {
		if len(last) == 0 {
			return
		}
		name, value, _ := strings.Cut(last[0], ":")
		value = strings.TrimLeft(value, " \t") + strings.Join(last[1:], "")
		out = append(out, mailHeader{name, strings.TrimRight(value, "\r\n")})
		last = nil
	}
	for n, l := range lines {
		if l[0] == ' ' || l[0] == '\t' {
			if len(last) > 0 {
				last = append(last, l)
			}
			continue
		}
		flush()
		if strings.HasPrefix(l, "From ") {
			if n == len(lines)-1 {
				break
			}
			continue // unix from line, or a misplaced one (a defect)
		}
		if strings.IndexByte(l, ':') == 0 {
			continue // missing header name (a defect)
		}
		last = []string{l}
	}
	flush()
	return out
}

func hget(hs []mailHeader, name string) string {
	for _, h := range hs {
		if strings.EqualFold(h.name, name) {
			return h.value
		}
	}
	return ""
}

func hgetAll(hs []mailHeader, name string) []string {
	var out []string
	for _, h := range hs {
		if strings.EqualFold(h.name, name) {
			out = append(out, h.value)
		}
	}
	return out
}

// mailTime is a datetime from parsedate_to_datetime: aware (with a UTC offset) or naive.
type mailTime struct {
	t     time.Time // wall clock in a fixed zone (UTC for naive)
	aware bool
}

func (m mailTime) iso() string {
	s := m.t.Format("2006-01-02T15:04:05")
	if !m.aware {
		return s
	}
	_, off := m.t.Zone()
	sign := "+"
	if off < 0 {
		sign, off = "-", -off
	}
	return s + fmt.Sprintf("%s%02d:%02d", sign, off/3600, off%3600/60)
}

var (
	monthNames = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec",
		"january", "february", "march", "april", "may", "june", "july", "august", "september", "october", "november", "december"}
	dayNames  = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}
	mailZones = map[string]int{"UT": 0, "UTC": 0, "GMT": 0, "Z": 0, "AST": -400, "ADT": -300, "EST": -500, "EDT": -400,
		"CST": -600, "CDT": -500, "MST": -700, "MDT": -600, "PST": -800, "PDT": -700}
)

func indexOf(xs []string, s string) int {
	for i, x := range xs {
		if x == s {
			return i
		}
	}
	return -1
}

// parseMailDate is email.utils.parsedate_to_datetime (email._parseaddr._parsedate_tz, then datetime()).
func parseMailDate(data string) (mailTime, bool) {
	d := pyFields(data)
	if len(d) == 0 {
		return mailTime{}, false
	}
	if strings.HasSuffix(d[0], ",") || indexOf(dayNames, strings.ToLower(d[0])) >= 0 {
		d = d[1:]
	} else if i := strings.LastIndex(d[0], ","); i >= 0 {
		d[0] = d[0][i+1:]
	}
	if len(d) == 3 {
		if stuff := strings.Split(d[0], "-"); len(stuff) == 3 {
			d = append(stuff, d[1:]...)
		}
	}
	if len(d) == 4 {
		s := d[3]
		i := strings.Index(s, "+")
		if i == -1 {
			i = strings.Index(s, "-")
		}
		if i > 0 {
			d = append(d[:3:3], s[:i], s[i:])
		} else {
			d = append(d, "")
		}
	}
	if len(d) < 5 {
		return mailTime{}, false
	}
	dd, mm, yy, tm, tz := d[0], d[1], d[2], d[3], d[4]
	if dd == "" || mm == "" || yy == "" {
		return mailTime{}, false
	}
	mm = strings.ToLower(mm)
	if indexOf(monthNames, mm) < 0 {
		dd, mm = mm, strings.ToLower(dd)
		if indexOf(monthNames, mm) < 0 {
			return mailTime{}, false
		}
	}
	month := indexOf(monthNames, mm) + 1
	if month > 12 {
		month -= 12
	}
	dd = strings.TrimSuffix(dd, ",")
	if strings.Index(yy, ":") > 0 {
		yy, tm = tm, yy
	}
	if strings.HasSuffix(yy, ",") {
		yy = yy[:len(yy)-1]
		if yy == "" {
			return mailTime{}, false
		}
	}
	if r := []rune(yy); len(r) == 0 || !isUniDigit(r[0]) {
		yy, tz = tz, yy
	}
	tm = strings.TrimSuffix(tm, ",")
	var thh, tmm, tss string
	parts := strings.Split(tm, ":")
	switch {
	case len(parts) == 2:
		thh, tmm, tss = parts[0], parts[1], "0"
	case len(parts) == 3:
		thh, tmm, tss = parts[0], parts[1], parts[2]
	case len(parts) == 1 && strings.Contains(parts[0], "."):
		p := strings.Split(parts[0], ".")
		switch len(p) {
		case 2:
			thh, tmm, tss = p[0], p[1], "0"
		case 3:
			thh, tmm, tss = p[0], p[1], p[2]
		default:
			return mailTime{}, false
		}
	default:
		return mailTime{}, false
	}
	var nums [5]int64
	for i, s := range []string{yy, dd, thh, tmm, tss} {
		n, ok := pyIntStr(s)
		if !ok {
			return mailTime{}, false
		}
		nums[i] = n
	}
	y, day, hh, mi, ss := nums[0], nums[1], nums[2], nums[3], nums[4]
	if y < 100 {
		if y > 68 {
			y += 1900
		} else {
			y += 2000
		}
	}
	var off *int64
	tzu := strings.ToUpper(tz)
	if z, ok := mailZones[tzu]; ok {
		v := int64(z)
		off = &v
	} else if n, ok := pyIntStr(tzu); ok {
		off = &n
		if n == 0 && strings.HasPrefix(tzu, "-") {
			off = nil
		}
	}
	if off != nil && *off != 0 {
		o := *off
		sign := int64(1)
		if o < 0 {
			sign, o = -1, -o
		}
		v := sign * ((o/100)*3600 + (o%100)*60)
		off = &v
	}
	// datetime(): the fields must be in range
	if y < 1 || y > 9999 || hh < 0 || hh > 23 || mi < 0 || mi > 59 || ss < 0 || ss > 59 || day < 1 ||
		day > int64(daysIn(int(y), month)) {
		return mailTime{}, false
	}
	if off == nil {
		return mailTime{time.Date(int(y), time.Month(month), int(day), int(hh), int(mi), int(ss), 0, time.UTC), false}, true
	}
	if *off <= -86400 || *off >= 86400 {
		return mailTime{}, false
	}
	zone := time.FixedZone("", int(*off))
	return mailTime{time.Date(int(y), time.Month(month), int(day), int(hh), int(mi), int(ss), 0, zone), true}, true
}

func isUniDigit(r rune) bool { return pyIsDigitStr(string(r)) }

func daysIn(y, m int) int {
	return time.Date(y, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// secsBetween is (a - b).total_seconds() for two datetimes of the same kind.
func secsBetween(a, b mailTime) int64 {
	if a.aware {
		return a.t.Unix() - b.t.Unix()
	}
	wall := func(t time.Time) int64 {
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC).Unix()
	}
	return wall(a.t) - wall(b.t)
}

var (
	receivedFromRe = mustPy(`(?i)from\s+(\S+)(?:\s+\(([^)]*)\))?`)
	receivedByRe   = mustPy(`(?i)\bby\s+(\S+)`)
	mailIPRe       = mustPy(`(?i)\[?((?:\d{1,3}\.){3}\d{1,3}|[0-9a-f]{0,4}(?::[0-9a-f]{0,4}){2,7})\]?`)
	domainOfRe     = mustPy(`@([\w.-]+)`)
	dkimDomainRe   = mustPy(`\bd=([\w.-]+)`)
	authMechRe     = map[string]*regexp.Regexp{}
)

func init() {
	for _, m := range []string{"spf", "dkim", "dmarc", "arc"} {
		authMechRe[m] = mustPy(`(?i)\b` + m + `=(\w+)`)
	}
}

func domainOf(addr string) string {
	m := domainOfRe.FindStringSubmatch(addr)
	if m == nil {
		return ""
	}
	return strings.TrimRight(strings.ToLower(m[1]), ">")
}

type hop struct {
	from, by string
	ips      []string
	when     *mailTime
}

// analyzeHeaders is analyze_headers.
func analyzeHeaders(raw string) string {
	hs := parseMailHeaders(strings.ReplaceAll(raw, "\r\n", "\n"))
	var out []string
	for _, k := range []string{"From", "Reply-To", "Return-Path", "Sender", "To", "Subject", "Date", "Message-ID"} {
		if v := hget(hs, k); v != "" {
			out = append(out, k+": "+v)
		}
	}
	var hops []hop
	rec := hgetAll(hs, "Received")
	for i := len(rec) - 1; i >= 0; i-- { // oldest first
		flat := strings.Join(pyFields(rec[i]), " ")
		hp := hop{from: "?", by: "?"}
		frm := receivedFromRe.FindStringSubmatch(flat)
		if frm != nil {
			hp.from = frm[1]
			for _, m := range mailIPRe.FindAllStringSubmatch(frm[0], -1) {
				if ip := m[1]; strings.Contains(ip, ".") || strings.Count(ip, ":") >= 2 {
					hp.ips = append(hp.ips, ip)
				}
			}
		}
		if by := receivedByRe.FindStringSubmatch(flat); by != nil {
			hp.by = by[1]
		}
		if j := strings.LastIndex(flat, ";"); j >= 0 {
			if t, ok := parseMailDate(pyStripStr(flat[j+1:])); ok {
				hp.when = &t
			}
		}
		hops = append(hops, hp)
	}
	if len(hops) > 0 {
		out = append(out, fmt.Sprintf("\nReceived chain (%d hops, oldest first):", len(hops)))
		var prev *mailTime
		for i, hp := range hops {
			delay := ""
			if hp.when != nil && prev != nil && hp.when.aware == prev.aware {
				secs := secsBetween(*hp.when, *prev)
				delay = fmt.Sprintf("  +%ds", secs)
				if secs < 0 {
					delay += "  [clock skew or reordering]"
				} else if secs > 600 {
					delay += "  [slow]"
				}
			}
			if hp.when != nil {
				prev = hp.when
			}
			var ipt []string
			for _, ip := range hp.ips {
				if isPublicIP(ip) {
					ipt = append(ipt, ip)
				} else {
					ipt = append(ipt, ip+" (private)")
				}
			}
			ipTxt := strings.Join(ipt, ", ")
			if ipTxt == "" {
				ipTxt = "-"
			}
			line := fmt.Sprintf("  %d. %s → %s  ip %s", i+1, hp.from, hp.by, ipTxt)
			if hp.when != nil {
				line += "  " + hp.when.iso()
			}
			out = append(out, line+delay)
		}
		origin := ""
	find:
		for _, hp := range hops {
			for _, ip := range hp.ips {
				if isPublicIP(ip) {
					origin = ip
					break find
				}
			}
		}
		if origin == "" {
			origin = "none found"
		}
		out = append(out, "likely originating public IP: "+origin+" (first public hop; webmail hides the sender's IP)")
	}
	var authParts []string
	for _, v := range hgetAll(hs, "Authentication-Results") {
		authParts = append(authParts, strings.Join(pyFields(v), " "))
	}
	auth := strings.Join(authParts, " ")
	spfHdr := strings.Join(hgetAll(hs, "Received-SPF"), " ")
	type res struct{ k, v string }
	var results []res
	get := func(k string) (string, bool) {
		for _, r := range results {
			if r.k == k {
				return r.v, true
			}
		}
		return "", false
	}
	for _, mech := range []string{"spf", "dkim", "dmarc", "arc"} {
		if m := authMechRe[mech].FindStringSubmatch(auth); m != nil {
			results = append(results, res{mech, strings.ToLower(m[1])})
		}
	}
	if _, ok := get("spf"); !ok && spfHdr != "" {
		f := pyFields(spfHdr)
		if len(f) == 0 {
			raise(&pyTyped{"IndexError", "list index out of range"})
		}
		results = append(results, res{"spf", strings.ToLower(f[0])})
	}
	var rs []string
	for _, r := range results {
		rs = append(rs, r.k+"="+r.v)
	}
	if len(rs) == 0 {
		out = append(out, "\nauthentication: no results recorded")
	} else {
		out = append(out, "\nauthentication: "+strings.Join(rs, ", "))
	}
	var dkimD []string
	for _, m := range dkimDomainRe.FindAllStringSubmatch(strings.Join(hgetAll(hs, "DKIM-Signature"), " "), -1) {
		dkimD = append(dkimD, m[1])
	}
	fromD, rpD, rtD := domainOf(hget(hs, "From")), domainOf(hget(hs, "Return-Path")), domainOf(hget(hs, "Reply-To"))
	var flags []string
	if rpD != "" && fromD != "" && !(rpD == fromD || strings.HasSuffix(rpD, "."+fromD) || strings.HasSuffix(fromD, "."+rpD)) {
		flags = append(flags, fmt.Sprintf("Return-Path domain %s differs from From %s (normal for mailing services, suspicious otherwise)", rpD, fromD))
	}
	if rtD != "" && fromD != "" && rtD != fromD {
		flags = append(flags, fmt.Sprintf("Reply-To goes to %s, not the From domain %s", rtD, fromD))
	}
	if len(dkimD) > 0 && fromD != "" {
		aligned := false
		for _, d := range dkimD {
			if d == fromD || strings.HasSuffix(fromD, "."+d) {
				aligned = true
			}
		}
		if !aligned {
			flags = append(flags, fmt.Sprintf("DKIM signed by %s, not the From domain (no DMARC alignment by DKIM)", strings.Join(dkimD, ", ")))
		}
	}
	for _, r := range results {
		switch r.v {
		case "fail", "softfail", "permerror", "temperror", "none":
			flags = append(flags, strings.ToUpper(r.k)+" "+r.v)
		}
	}
	midD := domainOf(hget(hs, "Message-ID"))
	if midD != "" && fromD != "" && !strings.Contains(midD, fromD) && !strings.Contains(fromD, midD) {
		flags = append(flags, fmt.Sprintf("Message-ID domain %s differs from From %s", midD, fromD))
	}
	if len(flags) == 0 {
		out = append(out, "flags:\n  - none")
	} else {
		fl := make([]string, len(flags))
		for i, f := range flags {
			fl[i] = "  - " + f
		}
		out = append(out, "flags:\n"+strings.Join(fl, "\n"))
	}
	failed := false
	for _, k := range []string{"dmarc", "spf", "dkim"} {
		if v, _ := get(k); v == "fail" {
			failed = true
		}
	}
	verdict := "consistent"
	switch {
	case failed && rtD != fromD:
		verdict = "likely spoofed or phishing"
	case len(flags) > 0:
		verdict = "authentication problems"
	}
	out = append(out, "verdict: "+verdict+" (headers alone; the body and links need their own check)")
	return strings.Join(out, "\n")
}

// osFileErr is the OSError Python's read_text raises.
func osFileErr(err error, p string) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &pyTyped{"FileNotFoundError", "[Errno 2] No such file or directory: " + pyQuoteStr(p)}
	case errors.Is(err, fs.ErrPermission):
		return &pyTyped{"PermissionError", "[Errno 13] Permission denied: " + pyQuoteStr(p)}
	case strings.Contains(err.Error(), "is a directory"):
		return &pyTyped{"IsADirectoryError", "[Errno 21] Is a directory: " + pyQuoteStr(p)}
	}
	return &pyTyped{"OSError", err.Error()}
}

func emailHeaders(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	headers, path := a.Str("headers", ""), a.Str("path", "")
	if path != "" {
		p, err := agent.ResolveInWorkspace(env.Workspace, path)
		if err != nil {
			return "", err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return "", osFileErr(err, p)
		}
		// read_text: universal newlines
		headers = strings.ReplaceAll(strings.ReplaceAll(PyDecodeUTF8(b), "\r\n", "\n"), "\r", "\n")
	}
	if pyStripStr(headers) == "" {
		return "", agent.Errorf("give headers text or a path")
	}
	return truncate(analyzeHeaders(headers)), nil
}

// ==================================================================== reddit

var redditSignals = []struct {
	kind string
	rx   *regexp.Regexp
	grp  bool
}{
	{"email", mustPy(`\b[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}\b`), false},
	{"telegram", mustPy(`(?i)(?:t\.me/|telegram:\s*@)([a-zA-Z0-9_]{5,32})\b`), true},
	{"btc", mustPy(`\b(?:bc1[a-zA-HJ-NP-Z0-9]{25,59}|[13][a-km-zA-HJ-NP-Z1-9]{25,34})\b`), false},
	{"eth", mustPy(`\b0x[a-fA-F0-9]{40}\b`), false},
	{"mention", mustPy(`(?:^|[\s/])u/([a-zA-Z0-9_-]{3,30})`), true},
}

// arctic is _arctic: one Arctic Shift API call, retried on rate limits and server errors.
func arctic(ctx context.Context, timeout time.Duration, path string, params [][2]string) []any {
	last := ""
	for attempt := 0; attempt < 4; attempt++ {
		r := must(osGet(ctx, timeout, "", ArcticShiftURL+path, params))
		if r.Status == 200 {
			return piter(por(pget(r.JSON(), "data", nil), []any{}))
		}
		last = fmt.Sprintf("HTTP %d: %s", r.Status, headN(r.Text, 150))
		switch r.Status {
		case 422, 429, 500, 502, 503, 504:
			time.Sleep(arcticRetryDelay * time.Duration(attempt+1))
			continue
		}
		break
	}
	raise(agent.Errorf("Reddit archive: %s", last))
	return nil
}

// idKey is a JSON id as a set member.
func idKey(v any) string { return pyType(v) + ":" + pstr(v) }

// arcticPages is _arctic_pages: pages of 100 oldest first until max items.
func arcticPages(ctx context.Context, timeout time.Duration, kind string, params [][2]string, after any, maxItems int) []any {
	var out []any
	seen := map[string]bool{}
	for len(out) < maxItems {
		ps := append([][2]string(nil), params...)
		ps = append(ps, [2]string{"limit", "100"}, [2]string{"sort", "asc"})
		if pyTruthy(after) {
			ps = setParam(ps, "after", httpxParam(after))
		}
		page := arctic(ctx, timeout, "/api/"+kind+"/search", ps)
		var fresh []any
		for _, p := range page {
			if !seen[idKey(pget(p, "id", nil))] {
				fresh = append(fresh, p)
			}
		}
		for _, p := range fresh {
			seen[idKey(pget(p, "id", nil))] = true
		}
		out = append(out, fresh...)
		if len(page) < 100 || len(fresh) == 0 {
			break
		}
		var mx int64
		for i, p := range page {
			n := pyInt(por(pget(p, "created_utc", nil), json.Number("0")))
			if i == 0 || n > mx {
				mx = n
			}
		}
		after = json.Number(fmt.Sprint(mx + 1))
		time.Sleep(arcticPageDelay)
	}
	if len(out) > maxItems {
		out = out[:maxItems]
	}
	return out
}

func setParam(ps [][2]string, k, v string) [][2]string {
	for i := range ps {
		if ps[i][0] == k {
			ps[i][1] = v
			return ps
		}
	}
	return append(ps, [2]string{k, v})
}

// guessTimezone is guess_timezone: a region from the quietest 6-hour UTC window.
func guessTimezone(hours []int) string {
	sum := 0
	for _, h := range hours {
		sum += h
	}
	if sum < 30 {
		return "not enough activity to guess"
	}
	scores := make([]int, 24)
	best := 0
	for s := 0; s < 24; s++ {
		for i := 0; i < 6; i++ {
			scores[s] += hours[(s+i)%24]
		}
		if scores[s] < scores[best] {
			best = s
		}
	}
	mx := scores[0]
	for _, s := range scores {
		mx = max(mx, s)
	}
	if mx-scores[best] <= 1 {
		return "no clear sleep window"
	}
	region := "unclear"
	switch {
	case 5 <= best && best <= 9:
		region = "Americas (UTC-8..-5)"
	case best >= 22 || best <= 3:
		region = "Europe / Africa / Middle East (UTC+0..+3)"
	case 14 <= best && best <= 20:
		region = "Asia / Oceania (UTC+7..+11)"
	}
	return fmt.Sprintf("quietest 6h starts %02d:00 UTC → %s", best, region)
}

func fromTS(n int64) time.Time {
	if n < -62135596800 || n > 253402300799 {
		raiseT("ValueError", "year is out of range")
	}
	return time.Unix(n, 0).UTC()
}

// orStr is f"{v or ”}".
func orStr(v any) string {
	if pyTruthy(v) {
		return pstr(v)
	}
	return ""
}

func isRemovedText(v any) bool {
	s, ok := v.(string)
	return ok && (s == "[removed]" || s == "[deleted]")
}

func redditUser(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	user := pyStripStr(a.Str("username", ""))
	user = strings.TrimPrefix(user, "/u/")
	user = strings.TrimPrefix(user, "u/")
	user = strings.Trim(strings.TrimLeft(user, "@"), "/")
	maxItems, err := intArg(a, "max_items", 1000)
	if err != nil {
		return "", err
	}
	var posts, comments []any
	errs := make([]error, 2)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for i, kind := range []string{"posts", "comments"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var got []any
			errs[i] = pyTry(func() { got = arcticPages(ctx, 40*time.Second, kind, [][2]string{{"author", user}}, nil, maxItems) })
			mu.Lock()
			defer mu.Unlock()
			if errs[i] != nil && firstErr == nil {
				firstErr = errs[i]
			}
			if i == 0 {
				posts = got
			} else {
				comments = got
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return "", firstErr
	}
	type item struct {
		kind string
		p    any
	}
	var items []item
	for _, p := range posts {
		items = append(items, item{"post", p})
	}
	for _, p := range comments {
		items = append(items, item{"comment", p})
	}
	if len(items) == 0 {
		return "u/" + user + ": nothing in the archive (wrong name, never posted, or excluded)", nil
	}
	times := make([]int64, len(items))
	subs := newCounter[string]()
	for i, it := range items {
		times[i] = pyInt(por(pget(it.p, "created_utc", nil), json.Number("0")))
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	for _, it := range items {
		subs.add(pstr(pget(it.p, "subreddit", nil)))
	}
	hours := make([]int, 24)
	days := map[string]int{}
	for _, it := range items {
		dt := fromTS(pyInt(por(pget(it.p, "created_utc", nil), json.Number("0"))))
		hours[dt.Hour()]++
		days[dt.Weekday().String()[:3]]++
	}
	var removed []item
	for _, it := range items {
		if isRemovedText(por(pget(it.p, "body", nil), pget(it.p, "selftext", nil))) || pyTruthy(pget(it.p, "removed_by_category", nil)) {
			removed = append(removed, it)
		}
	}
	signals := newCounter[[2]string]()
	for _, it := range items {
		text := orStr(pget(it.p, "title", nil)) + " " + orStr(pget(it.p, "selftext", nil)) + " " + orStr(pget(it.p, "body", nil))
		for _, s := range redditSignals {
			for _, m := range s.rx.FindAllStringSubmatch(text, -1) {
				v := m[0]
				if s.grp {
					v = m[1]
				}
				signals.add([2]string{s.kind, strings.ToLower(v)})
			}
		}
	}
	peak := 0
	for _, h := range hours {
		peak = max(peak, h)
	}
	if peak == 0 {
		peak = 1
	}
	first := fmt.Sprintf("u/%s: %d posts, %d comments, %s → %s", user, len(posts), len(comments),
		utcDate(json.Number(fmt.Sprint(times[0]))), utcDate(json.Number(fmt.Sprint(times[len(times)-1]))))
	if maxItems == len(posts) || maxItems == len(comments) {
		first += fmt.Sprintf(" (capped at %d per kind)", maxItems)
	}
	var top []string
	for _, s := range subs.mostCommon(15) {
		top = append(top, fmt.Sprintf("r/%s %d", s, subs.n[s]))
	}
	bars := []rune("▁▂▃▄▅▆▇█")
	var hs []string
	for h := 0; h < 24; h++ {
		hs = append(hs, fmt.Sprintf("%02d%c", h, bars[min(7, hours[h]*8/(peak+1))]))
	}
	var wd []string
	for _, d := range []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"} {
		wd = append(wd, fmt.Sprintf("%s %d", d, days[d]))
	}
	lines := []string{first, "top subreddits: " + strings.Join(top, ", "), "hours (UTC): " + strings.Join(hs, " "),
		"timezone: " + guessTimezone(hours), "weekdays: " + strings.Join(wd, ", "), fmt.Sprintf("removed/deleted: %d", len(removed))}
	for _, it := range removed[:min(8, len(removed))] {
		lines = append(lines, fmt.Sprintf("  - %s r/%s %s: %s https://www.reddit.com%s", utcDate(pget(it.p, "created_utc", nil)),
			pstr(pget(it.p, "subreddit", nil)), it.kind, headN(pstr(por(pget(it.p, "title", nil), "")), 80),
			pstr(pget(it.p, "permalink", ""))))
	}
	if len(signals.keys) > 0 {
		var parts []string
		for _, k := range signals.mostCommon(25) {
			parts = append(parts, fmt.Sprintf("%s:%s ×%d", k[0], k[1], signals.n[k]))
		}
		lines = append(lines, "identifiers in their text: "+strings.Join(parts, ", "))
	}
	lines = append(lines, "Timezone and identifiers are leads ([HYPOTHESIS]) until corroborated elsewhere.")
	return truncate(strings.Join(lines, "\n")), nil
}

func redditSearch(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	sub := pyStripStr(a.Str("subreddit", ""))
	sub = strings.TrimPrefix(sub, "/r/")
	sub = strings.Trim(strings.TrimPrefix(sub, "r/"), "/")
	since, until, keywords := a.Str("since", ""), a.Str("until", ""), a.Str("keywords", "")
	kind := "posts"
	if a.Str("kind", "posts") == "comments" {
		kind = "comments"
	}
	maxItems, err := intArg(a, "max_items", 300)
	if err != nil {
		return "", err
	}
	rows := arcticPages(ctx, 60*time.Second, kind, [][2]string{{"subreddit", sub}, {"after", since}, {"before", until}}, since,
		max(1, min(maxItems, 2000)))
	var words []string
	for _, w := range pyFields(keywords) {
		words = append(words, strings.ToLower(w))
	}
	var hits []any
	for _, p := range rows {
		text := strings.ToLower(orStr(pget(p, "title", nil)) + " " + orStr(pget(p, "selftext", nil)) + " " + orStr(pget(p, "body", nil)))
		ok := true
		for _, w := range words {
			if !strings.Contains(text, w) {
				ok = false
				break
			}
		}
		if ok {
			hits = append(hits, p)
		}
	}
	scores := make(map[int]float64, len(hits))
	idx := make([]int, len(hits))
	for i, p := range hits {
		idx[i] = i
		scores[i] = pyNum(por(pget(p, "score", nil), json.Number("0")))
	}
	sort.SliceStable(idx, func(i, j int) bool { return scores[idx[i]] > scores[idx[j]] })
	head := fmt.Sprintf("r/%s %s %s → %s: %d fetched", sub, kind, since, until, len(rows))
	if len(words) > 0 {
		head += fmt.Sprintf(", %d match '%s'", len(hits), keywords)
	}
	if len(rows) >= maxItems {
		head += fmt.Sprintf(" (capped at %d; narrow the dates for more)", maxItems)
	}
	lines := []string{head}
	for _, i := range idx[:min(40, len(idx))] {
		p := hits[i]
		var text string
		if kind == "posts" {
			text = pstr(pget(p, "title", nil))
		} else {
			text = strings.ReplaceAll(headN(pstr(por(pget(p, "body", nil), "")), 160), "\n", " ")
		}
		flag := ""
		if isRemovedText(por(pget(p, "selftext", nil), pget(p, "body", nil))) {
			flag = " [removed]"
		}
		lines = append(lines, fmt.Sprintf("- %s ▲%s u/%s%s: %s https://www.reddit.com%s", utcDate(pget(p, "created_utc", nil)),
			pstr(pget(p, "score", json.Number("0"))), pstr(pget(p, "author", nil)), flag, text, pstr(pget(p, "permalink", ""))))
	}
	return truncate(strings.Join(lines, "\n")), nil
}

// ==================================================================== social

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

func socialLookup(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	h := strings.TrimLeft(pyStripStr(a.Str("handle", "")), "@")
	mUser, mHost, _ := strings.Cut(h, "@")
	instance := a.Str("mastodon_instance", "mastodon.social")
	const timeout = 20 * time.Second
	var out []string
	cands := []string{h}
	if !strings.Contains(h, ".") {
		cands = []string{h + ".bsky.social", h}
	}
	found := false
	for _, cand := range cands {
		r, err := osGet(ctx, timeout, "", BlueskyProfileURL, [][2]string{{"actor", cand}})
		if err != nil {
			return "", err
		}
		if r.Status == 200 {
			d := r.JSON()
			out = append(out, fmt.Sprintf("Bluesky @%s (%s): %s followers, %s posts, since %s\n  bio: %s\n  https://bsky.app/profile/%s",
				pstr(pget(d, "handle", nil)), pstr(por(pget(d, "displayName", nil), "-")),
				pstr(pget(d, "followersCount", json.Number("0"))), pstr(pget(d, "postsCount", json.Number("0"))),
				headN(pstr(pget(d, "createdAt", "?")), 10), headN(pyStripStr(pstr(por(pget(d, "description", nil), ""))), 300),
				pstr(pget(d, "handle", nil))))
			found = true
			break
		}
	}
	if !found {
		out = append(out, "Bluesky: no exact profile")
	}
	q := mUser
	if q == "" {
		q = h
	}
	r, err := osGet(ctx, timeout, "", BlueskySearchURL, [][2]string{{"q", q}, {"limit", "8"}})
	if err != nil {
		return "", err
	}
	if r.Status == 200 {
		var similar []string
		for _, ac := range piter(pget(r.JSON(), "actors", []any{})) {
			if hv := pget(ac, "handle", nil); pyTruthy(hv) {
				similar = append(similar, pstr(hv))
			}
		}
		if len(similar) > 0 {
			out = append(out, "  similar on Bluesky: "+strings.Join(similar, ", "))
		}
	}
	host := mHost
	if host == "" {
		host = instance
	}
	host = strings.Trim(strings.TrimPrefix(host, "https://"), "/")
	r, err = osGet(ctx, timeout, "", strings.ReplaceAll(MastodonLookupURL, "{host}", host), [][2]string{{"acct", q}})
	if err != nil {
		return "", err
	}
	if r.Status == 200 {
		d := r.JSON()
		note := htmlTagRe.ReplaceAllString(pstr(por(pget(d, "note", nil), "")), " ")
		var fields []string
		for _, f := range piter(pget(d, "fields", []any{})) {
			v := pget(f, "value", "")
			vs, ok := v.(string)
			if !ok {
				raiseT("TypeError", "expected string or bytes-like object, got '%s'", pyType(v))
			}
			fields = append(fields, pstr(pget(f, "name", nil))+": "+htmlTagRe.ReplaceAllString(vs, ""))
		}
		s := fmt.Sprintf("Mastodon @%s@%s (%s): %s followers, %s posts, since %s\n  bio: %s",
			pstr(pget(d, "acct", nil)), host, pstr(por(pget(d, "display_name", nil), "-")),
			pstr(pget(d, "followers_count", json.Number("0"))), pstr(pget(d, "statuses_count", json.Number("0"))),
			headN(pstr(pget(d, "created_at", "?")), 10), headN(strings.Join(pyFields(note), " "), 300))
		if fs := strings.Join(fields, "; "); fs != "" {
			s += "\n  fields: " + fs
		}
		out = append(out, s+"\n  "+pstr(pget(d, "url", nil)))
	} else {
		out = append(out, "Mastodon ("+host+"): no account")
	}
	return strings.Join(out, "\n"), nil
}
