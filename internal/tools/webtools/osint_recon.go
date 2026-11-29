package webtools

// OSINT domain and web recon: subdomains, ip_info, reverse_ip, web_fingerprint, js_secrets.

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"dixie/internal/agent"
)

// ============================================================ domain recon

func subdomainsTool(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	domain := osintHost(a.Str("domain", ""))
	if !strings.Contains(domain, ".") {
		return "", agent.Errorf("give a domain like example.com")
	}
	var mu sync.Mutex
	found := map[string]map[string]bool{}
	var notes []string
	note := func(s string) { mu.Lock(); notes = append(notes, s); mu.Unlock() }
	addNames := func(src string, names []string) {
		mu.Lock()
		defer mu.Unlock()
		for _, n := range names {
			n = strings.TrimRight(strings.TrimPrefix(strings.ToLower(pyStripStr(n)), "*."), ".")
			if n == domain || strings.HasSuffix(n, "."+domain) {
				if found[n] == nil {
					found[n] = map[string]bool{}
				}
				found[n][src] = true
			}
		}
	}
	const timeout = 45 * time.Second
	crtsh := func() {
		var r *hResp
		for attempt := 0; attempt < 2; attempt++ {
			r = must(osGet(ctx, timeout, "", CrtShURL, [][2]string{{"q", "%." + domain}, {"output", "json"}}))
			if r.Status == 200 {
				var names []string
				for _, row := range piter(r.JSON()) {
					names = append(names, strings.Split(pstr(pget(row, "name_value", "")), "\n")...)
				}
				addNames("crt.sh", names)
				return
			}
			time.Sleep(crtshRetryDelay)
		}
		note(fmt.Sprintf("crt.sh HTTP %d", r.Status))
	}
	certspotter := func() {
		r := must(osGet(ctx, timeout, "", CertSpotterURL, [][2]string{{"domain", domain}, {"include_subdomains", "true"},
			{"expand", "dns_names"}}))
		if r.Status != 200 {
			note(fmt.Sprintf("Cert Spotter HTTP %d", r.Status))
			return
		}
		var names []string
		for _, row := range piter(r.JSON()) {
			for _, n := range piter(pget(row, "dns_names", []any{})) {
				names = append(names, pstr(n))
			}
		}
		addNames("certspotter", names)
	}
	hackertarget := func() {
		r := must(osGet(ctx, timeout, "", HackerTargetHosts, [][2]string{{"q", domain}}))
		if r.Status == 200 && strings.Contains(r.Text, ",") {
			var names []string
			for _, ln := range pySplitlines(r.Text) {
				n, _, _ := strings.Cut(ln, ",")
				names = append(names, n)
			}
			addNames("hackertarget", names)
		} else if strings.Contains(r.Text, "API count exceeded") {
			note("HackerTarget daily limit reached")
		}
	}
	otx := func() {
		key := os.Getenv("OTX_API_KEY")
		if key == "" {
			return
		}
		r := must(osGet(ctx, timeout, "", OTXDomainBase+domain+"/passive_dns", nil, [2]string{"X-OTX-API-KEY", key}))
		if r.Status != 200 {
			note(fmt.Sprintf("OTX HTTP %d", r.Status))
			return
		}
		var names []string
		for _, row := range piter(pget(r.JSON(), "passive_dns", []any{})) {
			names = append(names, pstr(pget(row, "hostname", "")))
		}
		addNames("otx", names)
	}
	jobs := []func(){crtsh, certspotter, hackertarget, otx}
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = pyTry(j) }()
	}
	wg.Wait()
	for i, name := range []string{"crt.sh", "Cert Spotter", "HackerTarget", "OTX"} {
		if errs[i] != nil {
			notes = append(notes, name+": "+excName(errs[i]))
		}
	}
	head := fmt.Sprintf("%d name(s) under %s", len(found), domain)
	if len(notes) > 0 {
		head += "  [" + strings.Join(notes, "; ") + "]"
	}
	lines := []string{head}
	names := make([]string, 0, len(found))
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		lines = append(lines, fmt.Sprintf("- %s  (%s)", n, strings.Join(sortedKeys(found[n]), ", ")))
	}
	return truncate(strings.Join(lines, "\n")), nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var cdnHints = []string{"cloudflare", "akamai", "fastly", "cloudfront", "amazon", "google", "microsoft", "azure", "vercel",
	"netlify", "incapsula", "imperva", "sucuri", "digitalocean", "ovh", "hetzner", "linode"}

// joinStrs is ", ".join(xs[:n]) of JSON values (str() each; n < 0 = all).
func joinStrs(v any, n int) string {
	xs := piter(v)
	if n >= 0 && len(xs) > n {
		xs = xs[:n]
	}
	parts := make([]string, len(xs))
	for i, x := range xs {
		s, ok := x.(string)
		if !ok {
			raiseT("TypeError", "sequence item %d: expected str instance, %s found", i, pyType(x))
		}
		parts[i] = s
	}
	return strings.Join(parts, ", ")
}

// dnsExcName is the dnspython exception class for a dnsResolve error.
func dnsExcName(err error) string {
	switch {
	case errors.Is(err, errNXDomain):
		return "NXDOMAIN"
	case errors.Is(err, errNoAnswer):
		return "NoAnswer"
	}
	var de dnsErr
	if errors.As(err, &de) {
		return string(de)
	}
	return excName(err)
}

func ipInfo(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	ip := pyStripStr(a.Str("ip", ""))
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "", agent.Errorf("give an IP address (use dns_lookup to resolve a name first)")
	}
	if !isPublicIP(ip) {
		return ip + " is a private or reserved address: nothing public to look up", nil
	}
	const timeout = 20 * time.Second
	idb := func() string {
		r := must(osGet(ctx, timeout, "", InternetDBBase+ip, nil))
		if r.Status == 404 {
			return "InternetDB: no data (never seen scanning or no open ports)"
		}
		d := r.JSON()
		var ports []string
		for _, p := range piter(pget(d, "ports", []any{})) {
			ports = append(ports, pstr(p))
		}
		pj := strings.Join(ports, ", ")
		if pj == "" {
			pj = "-"
		}
		parts := []string{"ports " + pj}
		if pyTruthy(pget(d, "hostnames", nil)) {
			parts = append(parts, "hostnames "+joinStrs(pidx(d, "hostnames"), 15))
		}
		if pyTruthy(pget(d, "cpes", nil)) {
			parts = append(parts, "cpes "+joinStrs(pidx(d, "cpes"), 10))
		}
		if pyTruthy(pget(d, "tags", nil)) {
			parts = append(parts, "tags "+joinStrs(pidx(d, "tags"), -1))
		}
		if v := pget(d, "vulns", nil); pyTruthy(v) {
			parts = append(parts, fmt.Sprintf("vulns (%d) ", len(piter(v)))+joinStrs(v, 20))
		}
		return "InternetDB: " + strings.Join(parts, "; ")
	}
	owner := func() string {
		var params [][2]string
		if token := os.Getenv("IPINFO_TOKEN"); token != "" {
			params = [][2]string{{"token", token}}
		}
		r := must(osGet(ctx, timeout, "", IPInfoBase+ip+"/json", params))
		d := r.JSON()
		orgV := pget(d, "org", "?")
		org, ok := orgV.(string)
		if !ok {
			raiseT("AttributeError", "'%s' object has no attribute 'lower'", pyType(orgV))
		}
		cdn := false
		for _, h := range cdnHints {
			if strings.Contains(strings.ToLower(org), h) {
				cdn = true
			}
		}
		s := fmt.Sprintf("owner: %s; %s, %s, %s", org, pstr(pget(d, "city", "?")), pstr(pget(d, "region", "?")),
			pstr(pget(d, "country", "?")))
		if cdn {
			s += "  [CDN/hosting: location is the provider's, not a person's]"
		}
		return s
	}
	ptr := func() string {
		recs, _, err := dnsResolve(ctx, reverseName(addr.AsSlice()), "PTR", time.Now().Add(8*time.Second))
		if err != nil {
			raise(&pyTyped{dnsExcName(err), err.Error()})
		}
		for i, r := range recs {
			recs[i] = strings.TrimRight(r, ".")
		}
		return "PTR: " + strings.Join(recs, ", ")
	}
	jobs := []func() string{idb, owner, ptr}
	res := make([]string, len(jobs))
	var wg sync.WaitGroup
	for i, name := range []string{"InternetDB", "ipinfo", "PTR"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := pyTry(func() { res[i] = jobs[i]() }); err != nil {
				res[i] = name + ": " + excName(err)
			}
		}()
	}
	wg.Wait()
	return ip + "\n" + strings.Join(res, "\n"), nil
}

func reverseIP(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	ip := pyStripStr(a.Str("ip", ""))
	if !isPublicIP(ip) {
		return "", agent.Errorf("give a public IP address")
	}
	names := map[string]map[string]bool{}
	put := func(n, src string) {
		n = strings.ToLower(n)
		if names[n] == nil {
			names[n] = map[string]bool{}
		}
		names[n][src] = true
	}
	r, err := osGet(ctx, 25*time.Second, "", HackerTargetRevIP, [][2]string{{"q", ip}})
	if err != nil {
		return "", err
	}
	if r.Status == 200 && !strings.Contains(strings.ToLower(r.Text), "error") && !strings.Contains(r.Text, "API count") {
		for _, n := range pyFields(r.Text) {
			put(n, "hackertarget")
		}
	}
	r2, err := osGet(ctx, 25*time.Second, "", InternetDBBase+ip, nil)
	if err != nil {
		return "", err
	}
	if r2.Status == 200 {
		for _, n := range piter(pget(r2.JSON(), "hostnames", []any{})) {
			s, ok := n.(string)
			if !ok {
				raiseT("AttributeError", "'%s' object has no attribute 'lower'", pyType(n))
			}
			put(s, "internetdb")
		}
	}
	if len(names) == 0 {
		return "no domains found on " + ip, nil
	}
	keys := make([]string, 0, len(names))
	for n := range names {
		keys = append(keys, n)
	}
	sort.Slice(keys, func(i, j int) bool {
		li, lj := runeLen(keys[i]), runeLen(keys[j])
		if li != lj {
			return li < lj
		}
		return keys[i] < keys[j]
	})
	if len(keys) > 150 {
		keys = keys[:150]
	}
	note := ""
	if len(names) > 150 {
		note = fmt.Sprintf(" (showing 150; %d names usually means shared hosting or a CDN, so most are unrelated)", len(names))
	}
	lines := make([]string, len(keys))
	for i, n := range keys {
		lines[i] = fmt.Sprintf("- %s (%s)", n, strings.Join(sortedKeys(names[n]), ", "))
	}
	return truncate(fmt.Sprintf("%d name(s) on %s%s\n", len(names), ip, note) + strings.Join(lines, "\n")), nil
}

var wafSignatures = []struct {
	name string
	sigs []string
}{{"cloudflare", []string{"cf-ray", "cloudflare"}}, {"akamai", []string{"akamai", "akamaighost"}},
	{"cloudfront", []string{"cloudfront", "x-amz-cf-id"}}, {"fastly", []string{"fastly", "x-fastly"}},
	{"sucuri", []string{"sucuri", "x-sucuri-id"}}, {"imperva", []string{"imperva", "incap_ses", "x-iinfo"}},
	{"fortiweb", []string{"fortiweb"}}, {"barracuda", []string{"barracuda", "barra_counter"}},
	{"f5", []string{"bigip", "x-wa-info"}}, {"ddos-guard", []string{"ddos-guard"}}, {"vercel", []string{"x-vercel-id"}},
	{"netlify", []string{"x-nf-request-id"}}}

var securityHeaders = []string{"strict-transport-security", "content-security-policy", "x-frame-options",
	"x-content-type-options", "referrer-policy", "permissions-policy"}

var generatorRe = regexp.MustCompile(`(?i)<meta[^>]+name=["']generator["'][^>]+content=["']([^"']+)`)

func webFingerprint(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	u := normURL(a.Str("url", ""))
	const timeout = 20 * time.Second
	r, err := osGet(ctx, timeout, osintUA, u, nil)
	if err != nil {
		return "", err
	}
	fu, _ := url.Parse(r.URL)
	base := fu.Scheme + "://" + fu.Hostname()
	extra := make([]*hResp, 2)
	var wg sync.WaitGroup
	for i, p := range []string{"/robots.txt", "/.well-known/security.txt"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res, err := osGet(ctx, timeout, osintUA, base+p, nil); err == nil {
				extra[i] = res
			}
		}()
	}
	wg.Wait()
	h := map[string]string{}
	var hkeys []string
	for k := range r.Header {
		lk := strings.ToLower(k)
		if _, ok := h[lk]; !ok {
			hkeys = append(hkeys, lk)
		}
		h[lk] = r.header(k)
	}
	sort.Strings(hkeys)
	first := fmt.Sprintf("%s: HTTP %d", u, r.Status)
	if len(r.History) > 0 {
		first += " via " + strings.Join(append(append([]string(nil), r.History...), r.URL), " → ")
	}
	var server []string
	for _, k := range []string{"server", "x-powered-by", "via", "x-generator"} {
		if v, ok := h[k]; ok {
			server = append(server, k+"="+v)
		}
	}
	lines := []string{first, "server: " + strings.Join(server, ", ")}
	if m := generatorRe.FindStringSubmatch(r.Text); m != nil {
		lines = append(lines, "generator: "+m[1])
	}
	var blob []string
	for _, k := range hkeys {
		blob = append(blob, k+": "+h[k])
	}
	blobS := strings.ToLower(strings.Join(blob, " ")) + " " + strings.ToLower(h["set-cookie"])
	var waf []string
	for _, w := range wafSignatures {
		for _, s := range w.sigs {
			if strings.Contains(blobS, s) {
				waf = append(waf, w.name)
				break
			}
		}
	}
	if len(waf) > 0 {
		lines = append(lines, "CDN/WAF: "+strings.Join(waf, ", "))
	} else {
		lines = append(lines, "CDN/WAF: none detected")
	}
	var missing []string
	for _, s := range securityHeaders {
		if _, ok := h[s]; !ok {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		lines = append(lines, "missing security headers: "+strings.Join(missing, ", "))
	} else {
		lines = append(lines, "missing security headers: none")
	}
	for _, ck := range r.Header.Values("Set-Cookie") {
		name, _, _ := strings.Cut(ck, "=")
		var flags []string
		for _, f := range []string{"secure", "httponly", "samesite"} {
			if strings.Contains(strings.ToLower(ck), f) {
				flags = append(flags, f)
			}
		}
		fl := strings.Join(flags, ", ")
		if fl == "" {
			fl = "no Secure/HttpOnly/SameSite"
		}
		lines = append(lines, fmt.Sprintf("cookie %s: %s", name, fl))
	}
	for i, label := range []string{"robots.txt", "security.txt"} {
		res := extra[i]
		if res == nil || res.Status != 200 || strings.Contains(strings.ToLower(headN(res.Text, 200)), "<html") {
			lines = append(lines, label+": none")
			continue
		}
		body := pyStripStr(res.Text)
		if label == "robots.txt" {
			var dis, sm []string
			for _, ln := range pySplitlines(body) {
				low := strings.ToLower(ln)
				if strings.HasPrefix(low, "disallow:") {
					_, v, _ := strings.Cut(ln, ":")
					dis = append(dis, pyStripStr(v))
				}
				if strings.HasPrefix(low, "sitemap:") {
					_, v, _ := strings.Cut(ln, ":")
					sm = append(sm, pyStripStr(v))
				}
			}
			s := fmt.Sprintf("robots.txt: %d disallow", len(dis))
			if len(dis) > 0 {
				var ds []string
				for _, d := range dis[:min(15, len(dis))] {
					if d != "" {
						ds = append(ds, d)
					}
				}
				s += " (" + strings.Join(ds, ", ") + ")"
			}
			if len(sm) > 0 {
				s += "; sitemaps " + strings.Join(sm[:min(3, len(sm))], ", ")
			}
			lines = append(lines, s)
		} else {
			var keep []string
			for _, ln := range pySplitlines(body) {
				if ln != "" && !strings.HasPrefix(ln, "#") {
					keep = append(keep, ln)
				}
			}
			lines = append(lines, "security.txt: "+headN(strings.Join(keep, "; "), 400))
		}
	}
	return strings.Join(lines, "\n"), nil
}

type secretRule struct {
	name string
	rx   *regexp.Regexp
	sev  string
}

func mustPy(p string) *regexp.Regexp {
	r, err := pyRegex(p)
	if err != nil {
		panic("webtools: " + p + ": " + err.Error())
	}
	return r
}

var jsSecretRules = func() []secretRule {
	raw := [][3]string{
		{"AWS access key", `\bAKIA[0-9A-Z]{16}\b`, "HIGH"},
		{"AWS secret (assigned)", `(?i)aws_secret[^;'\"]{0,30}['\"][0-9A-Za-z/+]{40}['\"]`, "HIGH"},
		{"GitHub token", `\bgh[pousr]_[A-Za-z0-9]{36,}\b`, "HIGH"},
		{"GitLab token", `\bglpat-[A-Za-z0-9\-_]{20,}\b`, "HIGH"},
		{"Stripe live secret", `\bsk_live_[A-Za-z0-9]{16,}\b`, "HIGH"},
		{"Stripe test secret", `\bsk_test_[A-Za-z0-9]{16,}\b`, "MEDIUM"},
		{"Google API key", `\bAIza[0-9A-Za-z\-_]{35}\b`, "HIGH"},
		{"Slack token", `\bxox[apbors]-[A-Za-z0-9\-]{10,}\b`, "HIGH"},
		{"Slack webhook", `https://hooks\.slack\.com/services/T[A-Z0-9]+/B[A-Z0-9]+/\S+`, "HIGH"},
		{"OpenAI-style key", `\bsk-[A-Za-z0-9_\-]{20,}\b`, "MEDIUM"},
		{"JWT", `\beyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\b`, "MEDIUM"},
		{"Private key block", `-----BEGIN (?:RSA |OPENSSH |EC |DSA |PGP )?PRIVATE KEY`, "HIGH"},
		{"Generic secret assignment", `(?i)(api[_-]?key|secret|passwd|pwd|token)\s*[:=]\s*['\"][^'\"\s]{8,}['\"]`, "LOW"},
		{"Database URI", "(?:mongodb(?:\\+srv)?|postgres(?:ql)?|mysql|redis)://[^\\s'\\\"`]+", "HIGH"},
		{"S3 bucket", `https?://[a-z0-9.\-]+\.s3[.-][a-z0-9\-]*\.amazonaws\.com\S*`, "MEDIUM"},
		{"Firebase DB", `https://[a-z0-9\-]+\.firebaseio\.com`, "MEDIUM"},
	}
	out := make([]secretRule, len(raw))
	for i, r := range raw {
		out[i] = secretRule{r[0], mustPy(r[1]), r[2]}
	}
	return out
}()

var (
	jsEndpointRe = mustPy(`["'](/(?:api|v\d|graphql|rest|oauth|auth|admin|internal)[A-Za-z0-9_\-./?=&%]*)["']`)
	scriptSrcRe  = regexp.MustCompile(`(?i)<script[^>]+src=["']([^"']+)["']`)
)

// maskSecret is mask_secret.
func maskSecret(v string) string {
	n := runeLen(v)
	if n < 12 {
		return v
	}
	return fmt.Sprintf("%s…%s (%d chars)", runeSlice(v, 0, 6), runeSlice(v, n-4, -1), n)
}

type secretHit struct{ sev, name, value string }

// scanSecrets is scan_text_for_secrets.
func scanSecrets(text string) []secretHit {
	var hits []secretHit
	seen := map[string]bool{}
	for _, r := range jsSecretRules {
		for _, v := range r.rx.FindAllString(text, -1) {
			if !seen[v] {
				seen[v] = true
				hits = append(hits, secretHit{r.sev, r.name, v})
			}
		}
	}
	return hits
}

// urlJoin is urllib.parse.urljoin for a page URL and a script src.
func urlJoin(base, ref string) string {
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

func jsSecrets(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	u := normURL(a.Str("url", ""))
	maxFiles, err := intArg(a, "max_files", 15)
	if err != nil {
		return "", err
	}
	const timeout = 15 * time.Second
	page, err := osGet(ctx, timeout, osintUA, u, nil)
	if err != nil {
		return "", err
	}
	var jsURLs []string
	seen := map[string]bool{}
	for _, m := range scriptSrcRe.FindAllStringSubmatch(page.Text, -1) {
		j := urlJoin(page.URL, m[1])
		if !seen[j] {
			seen[j] = true
			jsURLs = append(jsURLs, j)
		}
	}
	if n := max(1, min(maxFiles, 40)); len(jsURLs) > n {
		jsURLs = jsURLs[:n]
	}
	type body struct{ where, text string }
	bodies := []body{{"inline page", page.Text}}
	got := make([]*hResp, len(jsURLs))
	var wg sync.WaitGroup
	for i, j := range jsURLs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, err := osGet(ctx, timeout, osintUA, j, nil); err == nil {
				got[i] = r
			}
		}()
	}
	wg.Wait()
	for i, r := range got {
		if r != nil && r.Status == 200 {
			bodies = append(bodies, body{jsURLs[i], headN(r.Text, 2_000_000)})
		}
	}
	type finding struct{ sev, line string }
	var findings []finding
	endpoints := map[string]bool{}
	for _, b := range bodies {
		for _, h := range scanSecrets(b.text) {
			findings = append(findings, finding{h.sev, fmt.Sprintf("- [%s] %s: %s  in %s", h.sev, h.name, maskSecret(h.value), b.where)})
		}
		for _, m := range jsEndpointRe.FindAllStringSubmatch(b.text, -1) {
			endpoints[m[1]] = true
		}
	}
	order := map[string]int{"HIGH": 0, "MEDIUM": 1, "LOW": 2}
	sort.SliceStable(findings, func(i, j int) bool { return order[findings[i].sev] < order[findings[j].sev] })
	lines := []string{fmt.Sprintf("scanned %s and %d of %d script(s): %d possible secret(s)", u, len(bodies)-1, len(jsURLs), len(findings))}
	if len(findings) == 0 {
		lines = append(lines, "- none matched")
	}
	for _, f := range findings {
		lines = append(lines, f.line)
	}
	if len(endpoints) > 0 {
		eps := sortedKeys(endpoints)
		lines = append(lines, fmt.Sprintf("\nAPI-like paths (%d): ", len(eps))+strings.Join(eps[:min(60, len(eps))], ", "))
	}
	lines = append(lines, "\nRegex matches include false positives (test keys, publishable keys, examples). Verify by hand.")
	return truncate(strings.Join(lines, "\n")), nil
}
