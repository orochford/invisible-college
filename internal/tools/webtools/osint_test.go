package webtools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"dixie/internal/agent"
	"dixie/internal/config"
)

// ------------------------------------------------------------------ the fake providers

// osintHandler stands in for every provider. Paths are /<provider host>/<path> (the URL variables and the
// Python side's request rewrite both put the host first); the target sites of web_fingerprint and js_secrets
// are served at their own paths.
func osintHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p := r.URL.Path
	js := func(s string) { w.Header().Set("Content-Type", "application/json"); io.WriteString(w, s) }
	status := func(code int, body string) { w.WriteHeader(code); io.WriteString(w, body) }
	switch {
	// ---- archives
	case p == "/archive.org/wayback/available":
		switch q.Get("url") {
		case "https://example.com/page":
			js(`{"url":"https://example.com/page","archived_snapshots":{"closest":{"status":"200","available":true,` +
				`"url":"http://web.archive.org/web/20200101000000/https://example.com/page","timestamp":"20200101000000"}}}`)
		case "nothing.example/":
			if q.Get("timestamp") != "20200101" {
				status(400, "bad timestamp")
				return
			}
			js(`{"url":"nothing.example/","archived_snapshots":{"closest":{"status":"302","url":"http://web.archive.org/web/20191231/nothing.example/","timestamp":"20191231235959"}}}`)
		case "https://broken.example":
			io.WriteString(w, "<html>oops</html>")
		default:
			js(`{"url":"x","archived_snapshots":{}}`)
		}
	case strings.HasPrefix(p, "/archive.ph/newest/"):
		if strings.Contains(p, "example.com/page") {
			http.Redirect(w, r, "/archive.ph/AbCd1", http.StatusFound)
			return
		}
		status(404, "nope")
	case p == "/archive.ph/AbCd1":
		io.WriteString(w, "archived copy")
	case p == "/web.archive.org/cdx/search/cdx":
		switch q.Get("url") {
		case "example.com/page":
			rows := `[["timestamp","original","statuscode","mimetype","digest","length"],` +
				`["20200101120000","https://example.com/page","200","text/html","AAA","1234"],` +
				`["20210315083000","https://example.com/page","301","text/html","BBB","-"]`
			if q.Get("collapse") == "" {
				rows += `,["20210315090000","https://example.com/page","301","text/html","BBB","-"]`
			}
			if q.Get("limit") != "200" && q.Get("collapse") == "" {
				status(400, "limit")
				return
			}
			js(rows + "]")
		case "empty.example":
			js("[]")
		case "short.example":
			js(`[["timestamp","statuscode"],["2019","200"]]`)
		default:
			status(503, "busy")
		}
	case strings.HasPrefix(p, "/web.archive.org/save/"):
		if strings.Contains(p, "blocked.example") {
			status(523, "origin unreachable")
			return
		}
		w.Header().Set("Content-Location", "/web/20240101000000/"+strings.TrimPrefix(p, "/web.archive.org/save/"))
		io.WriteString(w, "saved")
	// ---- domain recon
	case p == "/crt.sh/":
		switch q.Get("q") {
		case "%.example.com":
			js(`[{"name_value":"www.example.com\n*.example.com"},{"name_value":"MAIL.example.com."}]`)
		case "%.fail.test":
			time.Sleep(50 * time.Millisecond)
			io.WriteString(w, "<html>busy</html>")
		default:
			status(502, "bad gateway")
		}
	case p == "/api.certspotter.com/v1/issuances":
		if q.Get("domain") == "example.com" && q.Get("expand") == "dns_names" {
			js(`[{"dns_names":["api.example.com","www.example.com","other.org"]}]`)
			return
		}
		status(429, "slow down")
	case p == "/api.hackertarget.com/hostsearch/":
		switch q.Get("q") {
		case "example.com":
			io.WriteString(w, "www.example.com,93.184.216.34\nDev.Example.com,93.184.216.35\nnotexample.com,1.1.1.1\n")
		case "fail.test":
			time.Sleep(400 * time.Millisecond)
			io.WriteString(w, "API count exceeded - Increase Quota with Membership")
		default:
			io.WriteString(w, "")
		}
	case p == "/otx.alienvault.com/api/v1/indicators/domain/example.com/passive_dns":
		if r.Header.Get("X-OTX-API-KEY") != "otx-key" {
			status(403, "no key")
			return
		}
		js(`{"passive_dns":[{"hostname":"otx.example.com"},{"hostname":"elsewhere.net"}]}`)
	case p == "/api.hackertarget.com/reverseiplookup/":
		if q.Get("q") == "8.8.8.8" {
			io.WriteString(w, "dns.google\nExample.org\nb.co\n")
			return
		}
		io.WriteString(w, "error check your search parameter")
	case p == "/internetdb.shodan.io/8.8.8.8":
		js(`{"cpes":[],"hostnames":["dns.google","x.test"],"ip":"8.8.8.8","ports":[53,443],"tags":["cdn"],"vulns":["CVE-2020-1","CVE-2021-2"]}`)
	case strings.HasPrefix(p, "/internetdb.shodan.io/"):
		w.WriteHeader(404)
		js(`{"detail":"No information available"}`)
	case p == "/ipinfo.io/8.8.8.8/json":
		js(`{"ip":"8.8.8.8","city":"Mountain View","region":"California","country":"US","org":"AS15169 Google LLC"}`)
	case strings.HasPrefix(p, "/ipinfo.io/"):
		io.WriteString(w, "<html>rate limited</html>")
	// ---- leaks
	case p == "/cavalier.hudsonrock.com/api/json/v2/osint-tools/search-by-email":
		if q.Get("email") != "a@b.com" {
			js(`{"message":"This email address is not associated with a computer infected by an info-stealer.","stealers":[]}`)
			return
		}
		js(`{"message":"infected","stealers":[{"total_corporate_services":2,"total_user_services":15,` +
			`"date_compromised":"2023-04-01T10:00:00.000Z","stealer_family":"RedLine","operating_system":"Windows 10"},` +
			`{"date_compromised":null,"stealer_family":null}]}`)
	case p == "/cavalier.hudsonrock.com/api/json/v2/osint-tools/search-by-domain":
		js(`{"employees":3,"users":120,"third_parties":0,"last_employee_compromised":"2024-02-02T00:00:00Z",` +
			`"last_user_compromised":null,"stealerFamilies":{"total":123,"RedLine":50,"Raccoon":50,"Vidar":23},` +
			`"data":{"employees_urls":[{"url":"https://login.example.com","occurrence":5}]}}`)
	case p == "/cavalier.hudsonrock.com/api/json/v2/osint-tools/search-by-username":
		status(404, "not found")
	case p == "/haveibeenpwned.com/api/v3/breachedaccount/a@b.com":
		if r.Header.Get("hibp-api-key") != "hibp-key" || !strings.Contains(r.URL.EscapedPath(), "a%40b.com") {
			status(401, "unauthorised")
			return
		}
		js(`[{"Name":"Adobe","BreachDate":"2013-10-04","DataClasses":["Email addresses","Passwords"]},` +
			`{"Name":"LinkedIn","BreachDate":"2012-05-05","DataClasses":["Email addresses"]},` +
			`{"Name":"Canva","BreachDate":"2019-05-24","DataClasses":["Names"]}]`)
	case strings.HasPrefix(p, "/haveibeenpwned.com/"):
		status(404, "")
	// ---- reddit
	case p == "/arctic-shift.photon-reddit.com/api/posts/search" || p == "/arctic-shift.photon-reddit.com/api/comments/search":
		arcticHandler(w, r, strings.Contains(p, "/comments/"))
	// ---- social
	case p == "/public.api.bsky.app/xrpc/app.bsky.actor.getProfile":
		if q.Get("actor") == "alice.bsky.social" {
			js(`{"handle":"alice.bsky.social","displayName":"Alice","followersCount":12,"postsCount":340,` +
				`"createdAt":"2023-05-01T12:00:00.000Z","description":"  Researcher.\nLikes cats  "}`)
			return
		}
		w.WriteHeader(400)
		js(`{"error":"InvalidRequest"}`)
	case p == "/public.api.bsky.app/xrpc/app.bsky.actor.searchActors":
		if q.Get("q") == "alice" && q.Get("limit") == "8" {
			js(`{"actors":[{"handle":"alice.bsky.social"},{"handle":"alicex.bsky.social"},{"did":"did:plc:x"}]}`)
			return
		}
		js(`{"actors":[]}`)
	case p == "/mastodon.social/api/v1/accounts/lookup":
		if q.Get("acct") != "alice" {
			status(404, `{"error":"Record not found"}`)
			return
		}
		js(`{"acct":"alice","display_name":"","followers_count":5,"statuses_count":7,"created_at":"2022-11-01T00:00:00.000Z",` +
			`"note":"<p>Hello <b>world</b></p><p>second   line</p>","fields":[{"name":"Site","value":"<a href=\"https://alice.example\">alice.example</a>"},` +
			`{"name":"Pronouns","value":"she/her"}],"url":"https://mastodon.social/@alice"}`)
	case strings.HasSuffix(p, "/api/v1/accounts/lookup"):
		status(404, `{"error":"Record not found"}`)
	// ---- sites probed directly (web_fingerprint, js_secrets)
	case p == "/fp/start":
		http.Redirect(w, r, "/fp/home", http.StatusMovedPermanently)
	case p == "/fp/home":
		h := w.Header()
		h.Set("Server", "nginx/1.25")
		h.Set("X-Powered-By", "PHP/8.2")
		h.Set("CF-Ray", "8a1b-AMS")
		h.Set("Strict-Transport-Security", "max-age=1")
		h.Set("X-Frame-Options", "DENY")
		h.Add("Set-Cookie", "sid=abc; Path=/; Secure; HttpOnly")
		h.Add("Set-Cookie", "theme=dark; Path=/")
		h.Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<html><head><meta name="generator" content="WordPress 6.4"><title>x</title></head></html>`)
	case p == "/robots.txt":
		io.WriteString(w, "User-agent: *\nDisallow: /admin\nDisallow:\nDisallow: /tmp\nSitemap: https://x.test/sitemap.xml\n")
	case p == "/.well-known/security.txt":
		io.WriteString(w, "# comment\nContact: mailto:sec@x.test\n\nExpires: 2030-01-01T00:00:00Z\n")
	case p == "/js/page":
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<html><script src="/js/app.js"></script><script src='https://cdn.test/lib.js'></script>`+
			`<SCRIPT type="module" src="/js/app.js"></SCRIPT><script>var k="AKIAABCDEFGHIJKLMNOP"; fetch("/api/v1/users?id=1");</script></html>`)
	case p == "/js/app.js":
		io.WriteString(w, `const t = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"; const db="postgres://u:p@db.internal/app";`+
			` var api_key = "abcdefgh12345"; fetch('/graphql'); fetch('/admin/x'); const short = "sk-abc";`)
	// ---- username_search sites (rerouted by the test transport)
	case strings.HasPrefix(p, "/www.1337x.to/user/"):
		if strings.Contains(p, "/zq") {
			io.WriteString(w, "<title>Error something went wrong.</title>")
			return
		}
		io.WriteString(w, "<title>blue123 profile</title>")
	case strings.HasPrefix(p, "/2Dimensions.com/a/"), strings.HasPrefix(p, "/2dimensions.com/a/"):
		if r.Method != http.MethodHead || strings.Contains(p, "/zq") {
			status(404, "")
			return
		}
		status(200, "")
	case strings.HasPrefix(p, "/www.github.com/"):
		status(200, "any name")
	case strings.HasPrefix(p, "/www.avizo.cz/"):
		if strings.Contains(p, "/zq") {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		io.WriteString(w, "profile")
	case p == "/discord.com/api/v9/unique-username/username-attempt-unauthed":
		var body struct{ Username string }
		json.NewDecoder(r.Body).Decode(&body)
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || strings.HasPrefix(body.Username, "zq") {
			js(`{"taken":false}`)
			return
		}
		js(`{"taken":true}`)
	case strings.HasPrefix(p, "/apclips.com/"):
		io.WriteString(w, `<div class="cf-browser-verification">checking</div>`)
	default:
		status(404, "no route "+p)
	}
}

func arcticHandler(w http.ResponseWriter, r *http.Request, comments bool) {
	q := r.URL.Query()
	js := func(v any) {
		b, _ := json.Marshal(map[string]any{"data": v})
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	}
	if q.Get("limit") != "100" || q.Get("sort") != "asc" {
		w.WriteHeader(400)
		return
	}
	switch {
	case q.Get("subreddit") == "golang" && !comments:
		if q.Get("after") != "2024-01-01" || q.Get("before") != "2024-02-01" {
			js([]any{})
			return
		}
		js([]map[string]any{
			{"id": "a1", "created_utc": 1704200000, "score": 10, "author": "gopher", "title": "Generics are great",
				"selftext": "I love generics", "permalink": "/r/golang/comments/a1/x/"},
			{"id": "a2", "created_utc": 1704300000, "score": 42, "author": "rob", "title": "Go 1.22 released",
				"selftext": "[removed]", "permalink": "/r/golang/comments/a2/y/"},
			{"id": "a3", "created_utc": 1704400000, "score": nil, "author": "ken", "title": "generics question",
				"selftext": "", "permalink": "/r/golang/comments/a3/z/"},
			{"id": "a3", "created_utc": 1704400000, "score": 1, "author": "ken", "title": "generics question (dup)",
				"permalink": "/r/golang/comments/a3/z/"},
		})
	case q.Get("subreddit") == "golang" && comments:
		js([]map[string]any{
			{"id": "c1", "created_utc": "1704250000", "score": 3, "author": "x", "body": "see https://go.dev\nfor generics docs",
				"permalink": "/r/golang/comments/a1/x/c1/"},
			{"id": "c2", "created_utc": 1704260000, "score": 7, "author": "y", "body": "[deleted]",
				"permalink": "/r/golang/comments/a1/x/c2/"},
		})
	case q.Get("subreddit") == "missing":
		w.WriteHeader(404)
		io.WriteString(w, "subreddit not found")
	case q.Get("subreddit") == "busy":
		w.WriteHeader(503)
		io.WriteString(w, "busy")
	case q.Get("author") == "spez" && !comments:
		js([]map[string]any{
			{"id": "p1", "created_utc": 1700000000, "subreddit": "announcements", "title": "Hello, contact me at Foo@Bar.com",
				"selftext": "join t.me/someone_x or telegram: @other_handle", "permalink": "/r/announcements/comments/p1/"},
			{"id": "p2", "created_utc": 1700003600, "subreddit": "announcements", "title": "removed one", "selftext": "[removed]",
				"permalink": "/r/announcements/comments/p2/", "removed_by_category": "moderator"},
		})
	case q.Get("author") == "spez" && comments:
		js([]map[string]any{
			{"id": "k1", "created_utc": 1700007200, "subreddit": "AskReddit", "body": "ask u/other_user about 0x52908400098527886E0F7030069857D2E4169EE7"},
			{"id": "k2", "created_utc": 1700010800, "subreddit": "announcements", "body": "mail foo@bar.com"},
			{"id": "k3", "created_utc": 1700100000, "subreddit": "AskReddit", "body": "[deleted]"},
		})
	case q.Get("author") == "many" && !comments:
		var page []map[string]any
		if q.Get("after") == "" {
			for i := 0; i < 100; i++ {
				page = append(page, map[string]any{"id": fmt.Sprint("m", i), "created_utc": 1700000000 + i*3600*5,
					"subreddit": []string{"golang", "rust", "python"}[i%3], "body": "x"})
			}
		} else if q.Get("after") == fmt.Sprint(1700000000+99*3600*5+1) {
			for i := 0; i < 5; i++ {
				page = append(page, map[string]any{"id": fmt.Sprint("n", i), "created_utc": 1702000000 + i, "subreddit": "golang"})
			}
		}
		js(page)
	default:
		js([]any{})
	}
}

// rerouteTransport sends requests for other hosts to the test server as /<host>/<path>, and http://127.0.0.1
// (no port: web_fingerprint's robots.txt) to the server itself.
type rerouteTransport struct{ host string }

func (rt rerouteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == rt.host {
		return http.DefaultTransport.RoundTrip(req)
	}
	r2 := req.Clone(req.Context())
	u := *req.URL
	if u.Hostname() == "127.0.0.1" && u.Port() == "" {
		u.Host = rt.host
	} else if u.Hostname() != "127.0.0.1" {
		u.Scheme, u.Path, u.RawPath, u.Host = "http", "/"+u.Hostname()+u.Path, "", rt.host
	}
	r2.URL = &u
	resp, err := http.DefaultTransport.RoundTrip(r2)
	if resp != nil {
		resp.Request = req
	}
	return resp, err
}

// osintFakeDNS answers PTR 8.8.8.8 with dns.google and NXDOMAIN for everything else.
func osintFakeDNS(t *testing.T) string {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var p dnsmessage.Parser
			h, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			hdr := dnsmessage.Header{ID: h.ID, Response: true, RecursionDesired: true, RecursionAvailable: true}
			ok := q.Name.String() == "8.8.8.8.in-addr.arpa." && q.Type == dnsmessage.TypePTR
			if !ok {
				hdr.RCode = dnsmessage.RCodeNameError
			}
			b := dnsmessage.NewBuilder(nil, hdr)
			b.StartQuestions()
			b.Question(q)
			b.StartAnswers()
			if ok {
				b.PTRResource(dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET, TTL: 60},
					dnsmessage.PTRResource{PTR: dnsmessage.MustNewName("dns.google.")})
			}
			msg, _ := b.Finish()
			pc.WriteTo(msg, addr)
		}
	}()
	return pc.LocalAddr().String()
}

// osintServer starts the fake providers and points every OSINT endpoint at them for the test.
func osintServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(osintHandler))
	t.Cleanup(srv.Close)
	vars := map[*string]string{
		&WaybackAvailableURL: "/archive.org/wayback/available", &ArchiveTodayNewest: "/archive.ph/newest/",
		&WaybackCDXURL: "/web.archive.org/cdx/search/cdx", &WaybackSaveBase: "/web.archive.org/save/",
		&CrtShURL: "/crt.sh/", &CertSpotterURL: "/api.certspotter.com/v1/issuances",
		&HackerTargetHosts: "/api.hackertarget.com/hostsearch/", &HackerTargetRevIP: "/api.hackertarget.com/reverseiplookup/",
		&OTXDomainBase: "/otx.alienvault.com/api/v1/indicators/domain/", &InternetDBBase: "/internetdb.shodan.io/",
		&IPInfoBase: "/ipinfo.io/", &HudsonRockBase: "/cavalier.hudsonrock.com/api/json/v2/osint-tools/search-by-",
		&HIBPBase: "/haveibeenpwned.com/api/v3/breachedaccount/", &ArcticShiftURL: "/arctic-shift.photon-reddit.com",
		&BlueskyProfileURL: "/public.api.bsky.app/xrpc/app.bsky.actor.getProfile",
		&BlueskySearchURL:  "/public.api.bsky.app/xrpc/app.bsky.actor.searchActors",
		&MastodonLookupURL: "/{host}/api/v1/accounts/lookup",
	}
	for p, path := range vars {
		old := *p
		*p = srv.URL + path
		t.Cleanup(func() { *p = old })
	}
	oldT, oldD, oldC, oldR, oldP := OsintTransport, DNSServers, crtshRetryDelay, arcticRetryDelay, arcticPageDelay
	OsintTransport = rerouteTransport{strings.TrimPrefix(srv.URL, "http://")}
	DNSServers = []string{osintFakeDNS(t)}
	crtshRetryDelay, arcticRetryDelay, arcticPageDelay = time.Millisecond, time.Millisecond, time.Millisecond
	t.Cleanup(func() {
		OsintTransport, DNSServers, crtshRetryDelay, arcticRetryDelay, arcticPageDelay = oldT, oldD, oldC, oldR, oldP
	})
	for _, k := range []string{"HIBP_API_KEY", "OTX_API_KEY", "IPINFO_TOKEN"} {
		t.Setenv(k, "")
	}
	return srv
}

type ocall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type oout struct {
	OK     bool   `json:"ok"`
	Output string `json:"output"`
}

func oc(name, args string) ocall { return ocall{name, json.RawMessage(args)} }

// goOsint runs one call through the registered Go tool.
func goOsint(t *testing.T, ws string, c ocall) oout {
	t.Helper()
	for _, nt := range agent.Natives() {
		if nt.Spec.Name != c.Name {
			continue
		}
		ex := nt.New(&agent.NativeEnv{Workspace: ws})
		o, err := ex.Exec(context.Background(), agent.Call{Name: c.Name, Args: c.Args})
		if err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		return oout{o.OK, o.Output}
	}
	t.Fatalf("no native tool %s", c.Name)
	return oout{}
}

// pyOsintCode calls dixie.osint_tools handlers directly with every request rewritten to the test server.
const pyOsintCode = `
import os, sys, json, asyncio, types, pathlib, dotenv
dotenv.load_dotenv = lambda *a, **k: False
os.environ["DATABASE_URL"] = "postgresql://nobody@127.0.0.1:1/dixie_gotest_none"
for k in ("HIBP_API_KEY", "OTX_API_KEY", "IPINFO_TOKEN"):
    os.environ.pop(k, None)
import httpx
SRV = httpx.URL(sys.argv[1])
_orig = httpx.AsyncClient._send_single_request
async def _send(self, request):
    u = request.url
    if u.host == "127.0.0.1":
        if u.port is None:
            request.url = u.copy_with(port=SRV.port)
    else:
        request.url = httpx.URL(str(SRV).rstrip("/") + "/" + u.host + u.raw_path.decode("ascii"))
    return await _orig(self, request)
httpx.AsyncClient._send_single_request = _send
_sleep = asyncio.sleep
async def _fast(d, *a, **k):
    return await _sleep(0)
asyncio.sleep = _fast
from dixie.config import settings
if not settings.database_url.endswith("dixie_gotest_none"):
    sys.exit("refusing to run: database is " + settings.database_url)
import dixie.osint_tools as ot
from dixie.tools import ToolError
async def main():
    ctx = types.SimpleNamespace(workspace=pathlib.Path(sys.argv[2]))
    out = []
    for c in json.load(open(sys.argv[3])):
        try:
            out.append({"ok": True, "output": await getattr(ot, c["name"])(ctx, **c["args"])})
        except ToolError as e:
            out.append({"ok": False, "output": "Error: " + str(e)})
        except Exception as e:
            out.append({"ok": False, "output": "Error: " + type(e).__name__ + ": " + str(e)})
    print("@@OUT@@" + json.dumps(out))
asyncio.run(main())
`

// pyOsint runs the calls through the Python tools against the same server (skipped without .venv).
func pyOsint(t *testing.T, srv *httptest.Server, ws string, calls []ocall) []oout {
	t.Helper()
	repo := config.FindRepo()
	py := filepath.Join(repo, ".venv", "bin", "python")
	if _, err := os.Stat(py); repo == "" || err != nil {
		t.Skip("no .venv: Python side not run")
	}
	in, _ := json.Marshal(calls)
	f := filepath.Join(t.TempDir(), "calls.json")
	os.WriteFile(f, in, 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	args := []string{py, "-I", "-c", pyOsintCode, srv.URL, ws, f}
	cmd := exec.CommandContext(ctx, "systemd-run", append([]string{"--user", "--scope", "-q", "-p", "MemoryMax=1500M"}, args...)...)
	if _, err := exec.LookPath("systemd-run"); err != nil {
		cmd = exec.CommandContext(ctx, args[0], args[1:]...)
	}
	cmd.Dir = repo
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "DATABASE_URL", "HIBP_API_KEY", "OTX_API_KEY", "IPINFO_TOKEN", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY",
			"http_proxy", "https_proxy", "all_proxy":
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "DATABASE_URL=postgresql://nobody@127.0.0.1:1/dixie_gotest_none", "PYTHONDONTWRITEBYTECODE=1",
		"NO_PROXY=*")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v\n%s\n%s", err, out.String(), errb.String())
	}
	_, js, ok := strings.Cut(out.String(), "@@OUT@@")
	if !ok {
		t.Fatalf("python printed no result:\n%s\n%s", out.String(), errb.String())
	}
	var res []oout
	if err := json.Unmarshal([]byte(strings.TrimSpace(js)), &res); err != nil {
		t.Fatalf("python result: %v\n%s", err, js)
	}
	return res
}

// ------------------------------------------------------------------ cases with their expected text

type ocase struct {
	call ocall
	ok   bool
	want string // SRV stands for the server URL
}

const emailSample1 = "Received: by 2002:a05:6a10:1234 with SMTP id abc;\n" +
	"        Mon, 1 Jan 2024 10:00:05 -0800 (PST)\n" +
	"Received: from mail-sor-f41.google.com (mail-sor-f41.google.com [209.85.220.41])\n" +
	"        by mx.google.com with SMTPS id x;\n" +
	"        Mon, 01 Jan 2024 10:00:03 -0800 (PST)\n" +
	"Received: from [192.168.1.5] (cpe-1-2-3-4.example.net [203.0.113.9])\n" +
	"        by smtp.example.com with ESMTPSA id y;\n" +
	"        Mon, 1 Jan 2024 17:59:00 +0000\n" +
	"Authentication-Results: mx.google.com;\n" +
	"       dkim=pass header.i=@example.com;\n" +
	"       spf=pass (google.com: domain of a@example.com) smtp.mailfrom=a@example.com;\n" +
	"       dmarc=pass (p=NONE) header.from=example.com\n" +
	"DKIM-Signature: v=1; a=rsa-sha256; d=example.com; s=s1;\n" +
	"From: Alice <alice@example.com>\n" +
	"To: bob@example.org\n" +
	"Subject: Hello\n" +
	" folded subject\n" +
	"Date: Mon, 1 Jan 2024 09:59:00 -0800\n" +
	"Message-ID: <abc@mail.example.com>\n" +
	"\n" +
	"Body here\n" +
	"Received: from fake\n"

const emailSample2 = "From MAILER-DAEMON Tue Jan  2 03:00:00 2024\n" +
	"Received: from evil.example (unknown [10.1.2.3]) by mx.victim.org; Tue, 2 Jan 2024 03:00:00 -0000\n" +
	"Received: from relay.victim.org (relay.victim.org [2001:db8::1]) by mx2.victim.org; Tue, 2 Jan 2024 03:00:10 +0000\n" +
	"Received-SPF: Fail (protection.outlook.com: domain of bank.com does not designate)\n" +
	"Authentication-Results: spf=fail smtp.mailfrom=bank.com; dkim=none; dmarc=fail action=quarantine header.from=bank.com\n" +
	"DKIM-Signature: v=1; d=mailer.net; s=x\n" +
	"From: \"Bank\" <security@bank.com>\n" +
	"Reply-To: <collect@evil.example>\n" +
	"Return-Path: <bounce@mailer.net>\n" +
	"Message-ID: <123@evil.example>\n"

const emailSample3 = "Received: from e (e [1.1.1.1]) by f; Fri, Jan 5 2024 15:00:00 +0530\r\n" +
	"Received: from c by d; garbage date\r\n" +
	"Received: from a.example (a.example [8.8.4.4]) by b.example; 5 Jan 24 10:00 EST\r\n" +
	"Received-SPF: SoftFail (sender not permitted)\r\n" +
	"From: x@sub.corp.example\r\n" +
	"Return-Path: <y@corp.example>\r\n" +
	"Reply-To: x@sub.corp.example\r\n" +
	"Message-ID: <1@other.example>\r\n"

const emailTricky = " leading continuation\n" +
	"X-Weird: v1\n" +
	":no name\n" +
	" orphan continuation\n" +
	"From: Ünïcode <me@Sub.Example.com>\n" +
	"From somebody misplaced\n" +
	"Authentication-Results: a; arc=pass; dkim=pass header.d=example.com\n" +
	"Authentication-Results: b;\n\tdmarc=PASS\n" +
	"Received-SPF: Neutral (x)\n" +
	"DKIM-Signature: v=1; d=example.com;\n\ts=sel\n" +
	"DKIM-Signature: v=1; d=other.org; s=sel\n" +
	"Received: from [IPv6:2a00:1450:4864:20::42f] (mail.example.com [2a00:1450:4864:20::42f]) by mx.x; Tue, 2 Jan 2024 03:00:00 GMT\n" +
	"Return-Path: <b@example.com>\n" +
	"Message-ID: <m@example.com>\n" +
	"Ünvalid: header ends here\n" +
	"To: never@seen.test\n"

const emailDates = "Received: from a (a [8.8.8.8]) by b; Tue, 02-Jan-24 03:00:00 GMT\n" +
	"Received: from c (c [8.8.8.9]) by d; 2 Jan 2024 03:00 +0000\n" +
	"Received: from e by f; Tue 2 Jan 2024 3.00.00 PDT\n" +
	"Received: from g by h; Tue, 2 Jan 2024 03:00:00 +9999\n" +
	"Received: from i by j; Jan 2024 2 03:00:00 -0100\n" +
	"Received: from k by l; 2 Jan 99 03:00:00 +0100\n" +
	"Received: from m by n; 2 jan ２０２４ 03:00:00 -0000\n" +
	"Received: from o by p; 2, Jan, 2024, 03:00:00, EST\n" +
	"Received: from q by r; Tuesday 2 January 2024 03:00:00 Z\n" +
	"From: d@x.test\n"

func jsonStr(s string) string { b, _ := json.Marshal(s); return string(b) }

func osintCases(ws string) []ocase {
	return []ocase{
		// archive_lookup
		{oc("archive_lookup", `{"url":"example.com/page"}`), true, "https://example.com/page\n" +
			"Wayback: http://web.archive.org/web/20200101000000/https://example.com/page (2020-01-01, HTTP 200)\n" +
			"archive.today: SRV/archive.ph/AbCd1"},
		{oc("archive_lookup", `{"url":"https://nothing.example/","date":"2020-01-01"}`), true, "https://nothing.example/\n" +
			"Wayback: http://web.archive.org/web/20191231/nothing.example/ (2019-12-31, HTTP 302)\n" +
			"archive.today: none found (HTTP 404)"},
		{oc("archive_lookup", `{"url":"https://broken.example"}`), true, "https://broken.example\n" +
			"Wayback: error JSONDecodeError: Expecting value: line 1 column 1 (char 0)\n" +
			"archive.today: none found (HTTP 404)"},
		// archive_snapshots
		{oc("archive_snapshots", `{"url":"https://example.com/page"}`), true, "2 snapshot(s) of https://example.com/page (content changes only)\n" +
			"- 2020-01-01 12:00  HTTP 200  1234 bytes  https://web.archive.org/web/20200101120000/https://example.com/page\n" +
			"- 2021-03-15 08:30  HTTP 301  - bytes  https://web.archive.org/web/20210315083000/https://example.com/page"},
		{oc("archive_snapshots", `{"url":"example.com/page","changes_only":false,"limit":500,"since":"2020"}`), true,
			"3 snapshot(s) of example.com/page\n" +
				"- 2020-01-01 12:00  HTTP 200  1234 bytes  https://web.archive.org/web/20200101120000/https://example.com/page\n" +
				"- 2021-03-15 08:30  HTTP 301  - bytes  https://web.archive.org/web/20210315083000/https://example.com/page\n" +
				"- 2021-03-15 09:00  HTTP 301  - bytes  https://web.archive.org/web/20210315090000/https://example.com/page"},
		{oc("archive_snapshots", `{"url":"empty.example","since":"2019-01-01"}`), true, "No Wayback snapshots for empty.example in that range"},
		{oc("archive_snapshots", `{"url":"short.example"}`), false, "Error: KeyError: 'original'"},
		{oc("archive_snapshots", `{"url":"err.example"}`), false, "Error: Wayback CDX HTTP 503: busy"},
		// subdomains
		{oc("subdomains", `{"domain":"https://Example.com/path"}`), true, "5 name(s) under example.com\n" +
			"- api.example.com  (certspotter)\n- dev.example.com  (hackertarget)\n- example.com  (crt.sh)\n" +
			"- mail.example.com  (crt.sh)\n- www.example.com  (certspotter, crt.sh, hackertarget)"},
		{oc("subdomains", `{"domain":"*.fail.test"}`), true,
			"0 name(s) under fail.test  [Cert Spotter HTTP 429; HackerTarget daily limit reached; crt.sh: JSONDecodeError]"},
		{oc("subdomains", `{"domain":"localhost"}`), false, "Error: give a domain like example.com"},
		// reverse_ip
		{oc("reverse_ip", `{"ip":" 8.8.8.8 "}`), true, "4 name(s) on 8.8.8.8\n- b.co (hackertarget)\n- x.test (internetdb)\n" +
			"- dns.google (hackertarget, internetdb)\n- example.org (hackertarget)"},
		{oc("reverse_ip", `{"ip":"1.1.1.1"}`), true, "no domains found on 1.1.1.1"},
		{oc("reverse_ip", `{"ip":"10.0.0.1"}`), false, "Error: give a public IP address"},
		// web_fingerprint
		{oc("web_fingerprint", `{"url":"SRV/fp/start"}`), true, "SRV/fp/start: HTTP 200 via SRV/fp/start → SRV/fp/home\n" +
			"server: server=nginx/1.25, x-powered-by=PHP/8.2\n" +
			"generator: WordPress 6.4\n" +
			"CDN/WAF: cloudflare\n" +
			"missing security headers: content-security-policy, x-content-type-options, referrer-policy, permissions-policy\n" +
			"cookie sid: secure, httponly\n" +
			"cookie theme: no Secure/HttpOnly/SameSite\n" +
			"robots.txt: 3 disallow (/admin, /tmp); sitemaps https://x.test/sitemap.xml\n" +
			"security.txt: Contact: mailto:sec@x.test; Expires: 2030-01-01T00:00:00Z"},
		{oc("web_fingerprint", `{"url":"SRV/nowhere"}`), true, "SRV/nowhere: HTTP 404\nserver: \nCDN/WAF: none detected\n" +
			"missing security headers: strict-transport-security, content-security-policy, x-frame-options, x-content-type-options, referrer-policy, permissions-policy\n" +
			"robots.txt: 3 disallow (/admin, /tmp); sitemaps https://x.test/sitemap.xml\n" +
			"security.txt: Contact: mailto:sec@x.test; Expires: 2030-01-01T00:00:00Z"},
		// js_secrets
		{oc("js_secrets", `{"url":"SRV/js/page","max_files":0}`), true, "scanned SRV/js/page and 1 of 1 script(s): 4 possible secret(s)\n" +
			"- [HIGH] AWS access key: AKIAAB…MNOP (20 chars)  in inline page\n" +
			"- [HIGH] GitHub token: ghp_ab…6789 (40 chars)  in SRV/js/app.js\n" +
			"- [HIGH] Database URI: postgr…/app (30 chars)  in SRV/js/app.js\n" +
			"- [LOW] Generic secret assignment: api_ke…345\" (25 chars)  in SRV/js/app.js\n" +
			"\nAPI-like paths (3): /admin/x, /api/v1/users?id=1, /graphql\n" +
			"\nRegex matches include false positives (test keys, publishable keys, examples). Verify by hand."},
		{oc("js_secrets", `{"url":"SRV/js/page"}`), true, "scanned SRV/js/page and 1 of 2 script(s): 4 possible secret(s)\n" +
			"- [HIGH] AWS access key: AKIAAB…MNOP (20 chars)  in inline page\n" +
			"- [HIGH] GitHub token: ghp_ab…6789 (40 chars)  in SRV/js/app.js\n" +
			"- [HIGH] Database URI: postgr…/app (30 chars)  in SRV/js/app.js\n" +
			"- [LOW] Generic secret assignment: api_ke…345\" (25 chars)  in SRV/js/app.js\n" +
			"\nAPI-like paths (3): /admin/x, /api/v1/users?id=1, /graphql\n" +
			"\nRegex matches include false positives (test keys, publishable keys, examples). Verify by hand."},
		{oc("js_secrets", `{"url":"SRV/robots.txt"}`), true, "scanned SRV/robots.txt and 0 of 0 script(s): 0 possible secret(s)\n- none matched\n" +
			"\nRegex matches include false positives (test keys, publishable keys, examples). Verify by hand."},
		// leak_check (no keys)
		{oc("leak_check", `{"target":" example.com "}`), true, "example.com (domain)\n" +
			"Hudson Rock: 3 employee and 120 user machines infected\n" +
			"  last compromised: employee 2024-02-02, user -\n" +
			"  families: RedLine 50, Raccoon 50, Vidar 23\n" +
			"  employee login URLs seen in logs: https://login.example.com ×5\n" +
			"Absence means not found in these sources at query time, not that nothing leaked."},
		{oc("leak_check", `{"target":"a@b.com"}`), true, "a@b.com (email)\nHudson Rock: 2 infected machine(s)\n" +
			"  - 2023-04-01 RedLine Windows 10; 15 user and 2 corporate logins\n" +
			"  - None  ; ? user and ? corporate logins\n" +
			"HIBP: skipped (set HIBP_API_KEY with /key HIBP_API_KEY)\n" +
			"Absence means not found in these sources at query time, not that nothing leaked."},
		{oc("leak_check", `{"target":"nobody"}`), true, "nobody (username)\nHudson Rock: not found (HTTP 404)\n" +
			"Absence means not found in these sources at query time, not that nothing leaked."},
		// email_headers
		{oc("email_headers", `{"headers":`+jsonStr(emailSample1)+`}`), true, "From: Alice <alice@example.com>\n" +
			"To: bob@example.org\nSubject: Hello\n folded subject\nDate: Mon, 1 Jan 2024 09:59:00 -0800\n" +
			"Message-ID: <abc@mail.example.com>\n" +
			"\nReceived chain (3 hops, oldest first):\n" +
			"  1. [192.168.1.5] → smtp.example.com  ip 192.168.1.5 (private), 203.0.113.9 (private)  2024-01-01T17:59:00+00:00\n" +
			"  2. mail-sor-f41.google.com → mx.google.com  ip 209.85.220.41  2024-01-01T10:00:03-08:00  +63s\n" +
			"  3. ? → 2002:a05:6a10:1234  ip -  2024-01-01T10:00:05-08:00  +2s\n" +
			"likely originating public IP: 209.85.220.41 (first public hop; webmail hides the sender's IP)\n" +
			"\nauthentication: spf=pass, dkim=pass, dmarc=pass\n" +
			"flags:\n  - none\n" +
			"verdict: consistent (headers alone; the body and links need their own check)"},
		{oc("email_headers", `{"headers":`+jsonStr(emailSample2)+`}`), true, "From: \"Bank\" <security@bank.com>\n" +
			"Reply-To: <collect@evil.example>\nReturn-Path: <bounce@mailer.net>\nMessage-ID: <123@evil.example>\n" +
			"\nReceived chain (2 hops, oldest first):\n" +
			"  1. relay.victim.org → mx2.victim.org;  ip 2001:db8::1 (private)  2024-01-02T03:00:10+00:00\n" +
			"  2. evil.example → mx.victim.org;  ip 10.1.2.3 (private)  2024-01-02T03:00:00\n" +
			"likely originating public IP: none found (first public hop; webmail hides the sender's IP)\n" +
			"\nauthentication: spf=fail, dkim=none, dmarc=fail\n" +
			"flags:\n" +
			"  - Return-Path domain mailer.net differs from From bank.com (normal for mailing services, suspicious otherwise)\n" +
			"  - Reply-To goes to evil.example, not the From domain bank.com\n" +
			"  - DKIM signed by mailer.net, not the From domain (no DMARC alignment by DKIM)\n" +
			"  - SPF fail\n  - DKIM none\n  - DMARC fail\n" +
			"  - Message-ID domain evil.example differs from From bank.com\n" +
			"verdict: likely spoofed or phishing (headers alone; the body and links need their own check)"},
		{oc("email_headers", `{"headers":`+jsonStr(emailSample3)+`}`), true, "From: x@sub.corp.example\n" +
			"Reply-To: x@sub.corp.example\nReturn-Path: <y@corp.example>\nMessage-ID: <1@other.example>\n" +
			"\nReceived chain (3 hops, oldest first):\n" +
			"  1. a.example → b.example;  ip 8.8.4.4  2024-01-05T10:00:00-05:00\n" +
			"  2. c → d;  ip -\n" +
			"  3. e → f;  ip 1.1.1.1  2024-01-05T15:00:00+05:30  +-19800s  [clock skew or reordering]\n" +
			"likely originating public IP: 8.8.4.4 (first public hop; webmail hides the sender's IP)\n" +
			"\nauthentication: spf=softfail\n" +
			"flags:\n  - SPF softfail\n  - Message-ID domain other.example differs from From sub.corp.example\n" +
			"verdict: authentication problems (headers alone; the body and links need their own check)"},
		{oc("email_headers", `{"path":"msg.eml"}`), true, "From: Alice <alice@example.com>\n" +
			"To: bob@example.org\nSubject: Hello\n folded subject\nDate: Mon, 1 Jan 2024 09:59:00 -0800\n" +
			"Message-ID: <abc@mail.example.com>\n" +
			"\nReceived chain (3 hops, oldest first):\n" +
			"  1. [192.168.1.5] → smtp.example.com  ip 192.168.1.5 (private), 203.0.113.9 (private)  2024-01-01T17:59:00+00:00\n" +
			"  2. mail-sor-f41.google.com → mx.google.com  ip 209.85.220.41  2024-01-01T10:00:03-08:00  +63s\n" +
			"  3. ? → 2002:a05:6a10:1234  ip -  2024-01-01T10:00:05-08:00  +2s\n" +
			"likely originating public IP: 209.85.220.41 (first public hop; webmail hides the sender's IP)\n" +
			"\nauthentication: spf=pass, dkim=pass, dmarc=pass\n" +
			"flags:\n  - none\n" +
			"verdict: consistent (headers alone; the body and links need their own check)"},
		{oc("email_headers", `{"headers":"  \n "}`), false, "Error: give headers text or a path"},
		{oc("email_headers", `{"path":"nope.eml"}`), false, "Error: FileNotFoundError: [Errno 2] No such file or directory: '" +
			filepath.Join(ws, "nope.eml") + "'"},
		{oc("email_headers", `{"path":"../outside.eml"}`), false, "Error: path '../outside.eml' is outside the workspace " + ws},
		// reddit_search
		{oc("reddit_search", `{"subreddit":"/r/golang/","since":"2024-01-01","until":"2024-02-01","keywords":"Generics"}`), true,
			"r/golang posts 2024-01-01 → 2024-02-01: 4 fetched, 3 match 'Generics'\n" +
				"- 2024-01-02 ▲10 u/gopher: Generics are great https://www.reddit.com/r/golang/comments/a1/x/\n" +
				"- 2024-01-04 ▲1 u/ken: generics question (dup) https://www.reddit.com/r/golang/comments/a3/z/\n" +
				"- 2024-01-04 ▲None u/ken: generics question https://www.reddit.com/r/golang/comments/a3/z/"},
		{oc("reddit_search", `{"subreddit":"golang","since":"2024-01-01","until":"2024-02-01","max_items":2}`), true,
			"r/golang posts 2024-01-01 → 2024-02-01: 2 fetched (capped at 2; narrow the dates for more)\n" +
				"- 2024-01-03 ▲42 u/rob [removed]: Go 1.22 released https://www.reddit.com/r/golang/comments/a2/y/\n" +
				"- 2024-01-02 ▲10 u/gopher: Generics are great https://www.reddit.com/r/golang/comments/a1/x/"},
		{oc("reddit_search", `{"subreddit":"r/golang","since":"","until":"","kind":"comments"}`), true,
			"r/golang comments  → : 2 fetched\n" +
				"- 2024-01-03 ▲7 u/y [removed]: [deleted] https://www.reddit.com/r/golang/comments/a1/x/c2/\n" +
				"- 2024-01-03 ▲3 u/x: see https://go.dev for generics docs https://www.reddit.com/r/golang/comments/a1/x/c1/"},
		{oc("reddit_search", `{"subreddit":"missing","since":"2024-01-01","until":"2024-02-01"}`), false,
			"Error: Reddit archive: HTTP 404: subreddit not found"},
		{oc("reddit_search", `{"subreddit":"busy","since":"2024-01-01","until":"2024-02-01"}`), false,
			"Error: Reddit archive: HTTP 503: busy"},
		// reddit_user
		{oc("reddit_user", `{"username":"/u/spez"}`), true, "u/spez: 2 posts, 3 comments, 2023-11-14 → 2023-11-16\n" +
			"top subreddits: r/announcements 3, r/AskReddit 2\n" +
			"hours (UTC): 00▅ 01▅ 02▅ 03▁ 04▁ 05▁ 06▁ 07▁ 08▁ 09▁ 10▁ 11▁ 12▁ 13▁ 14▁ 15▁ 16▁ 17▁ 18▁ 19▁ 20▁ 21▁ 22▅ 23▅\n" +
			"timezone: not enough activity to guess\n" +
			"weekdays: Mon 0, Tue 2, Wed 2, Thu 1, Fri 0, Sat 0, Sun 0\n" +
			"removed/deleted: 2\n" +
			"  - 2023-11-14 r/announcements post: removed one https://www.reddit.com/r/announcements/comments/p2/\n" +
			"  - 2023-11-16 r/AskReddit comment:  https://www.reddit.com\n" +
			"identifiers in their text: email:foo@bar.com ×2, telegram:someone_x ×1, telegram:other_handle ×1, " +
			"eth:0x52908400098527886e0f7030069857d2e4169ee7 ×1, mention:other_user ×1\n" +
			"Timezone and identifiers are leads ([HYPOTHESIS]) until corroborated elsewhere."},
		{oc("reddit_user", `{"username":"nobody_here"}`), true, "u/nobody_here: nothing in the archive (wrong name, never posted, or excluded)"},
		// social_lookup
		{oc("social_lookup", `{"handle":"@alice"}`), true, "Bluesky @alice.bsky.social (Alice): 12 followers, 340 posts, since 2023-05-01\n" +
			"  bio: Researcher.\nLikes cats\n  https://bsky.app/profile/alice.bsky.social\n" +
			"  similar on Bluesky: alice.bsky.social, alicex.bsky.social\n" +
			"Mastodon @alice@mastodon.social (-): 5 followers, 7 posts, since 2022-11-01\n" +
			"  bio: Hello world second line\n" +
			"  fields: Site: alice.example; Pronouns: she/her\n" +
			"  https://mastodon.social/@alice"},
		{oc("social_lookup", `{"handle":"@bob@fosstodon.org"}`), true, "Bluesky: no exact profile\nMastodon (fosstodon.org): no account"},
		// dork_suggest
		{oc("dork_suggest", `{"category":"zzz"}`), false, "Error: no category matching 'zzz'; call without arguments to list them"},
	}
}

func osintWorkspace(t *testing.T) string {
	ws, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(ws, "msg.eml"), []byte(strings.ReplaceAll(emailSample1, "\n", "\r\n")), 0o644)
	return ws
}

func TestOsintTools(t *testing.T) {
	srv := osintServer(t)
	ws := osintWorkspace(t)
	for _, c := range osintCases(ws) {
		args := json.RawMessage(strings.ReplaceAll(string(c.call.Args), "SRV", srv.URL))
		got := goOsint(t, ws, ocall{c.call.Name, args})
		want := strings.ReplaceAll(c.want, "SRV", srv.URL)
		if got.OK != c.ok || got.Output != want {
			t.Errorf("%s(%s):\n got (ok=%v): %q\nwant (ok=%v): %q", c.call.Name, c.call.Args, got.OK, got.Output, c.ok, want)
		}
	}
}

func TestOsintDorks(t *testing.T) {
	got := goOsint(t, "", oc("dork_suggest", `{}`)).Output
	if !strings.HasPrefix(got, "GHDB categories:\n- Advisories and Vulnerabilities (") || strings.Count(got, "\n") != 14 ||
		!strings.Contains(got, "\n- Web Server Detection (") {
		t.Errorf("categories: %q", got)
	}
	got = goOsint(t, "", oc("dork_suggest", `{"category":"LOGIN","domain":"https://Example.com/x","limit":2}`)).Output
	lines := strings.Split(got, "\n")
	if len(lines) != 3 || !strings.HasSuffix(lines[0], " dork(s) in Pages Containing Login Portals") ||
		!strings.HasPrefix(lines[1], "- site:example.com ") {
		t.Errorf("login: %q", got)
	}
	got = goOsint(t, "", oc("dork_suggest", `{"contains":"PHPMYADMIN","limit":0}`)).Output
	if lines := strings.Split(got, "\n"); len(lines) != 2 || !strings.Contains(lines[0], " in Advisories and Vulnerabilities, Error Messages,") ||
		!strings.HasSuffix(lines[0], " containing 'PHPMYADMIN'") || !strings.Contains(strings.ToLower(lines[1]), "phpmyadmin") {
		t.Errorf("contains: %q", got)
	}
}

func TestOsintKeys(t *testing.T) {
	osintServer(t)
	t.Setenv("HIBP_API_KEY", "hibp-key")
	t.Setenv("OTX_API_KEY", "otx-key")
	got := goOsint(t, "", oc("leak_check", `{"target":"a@b.com"}`))
	want := "a@b.com (email)\nHudson Rock: 2 infected machine(s)\n" +
		"  - 2023-04-01 RedLine Windows 10; 15 user and 2 corporate logins\n" +
		"  - None  ; ? user and ? corporate logins\n" +
		"HIBP: 3 breach(es)\n  - Canva (2019-05-24): Names\n  - Adobe (2013-10-04): Email addresses, Passwords\n" +
		"  - LinkedIn (2012-05-05): Email addresses\n" +
		"Absence means not found in these sources at query time, not that nothing leaked."
	if got.Output != want {
		t.Errorf("leak_check with HIBP:\n got %q\nwant %q", got.Output, want)
	}
	if strings.Contains(got.Output, "hibp-key") {
		t.Error("key printed")
	}
	got = goOsint(t, "", oc("leak_check", `{"target":"z@b.com"}`))
	if !strings.Contains(got.Output, "Hudson Rock: not found (This email address is not associated") || !strings.Contains(got.Output, "\nHIBP: not in any breach\n") {
		t.Errorf("leak_check not found: %q", got.Output)
	}
	got = goOsint(t, "", oc("subdomains", `{"domain":"example.com"}`))
	if !strings.HasPrefix(got.Output, "6 name(s) under example.com\n") || !strings.Contains(got.Output, "\n- otx.example.com  (otx)") {
		t.Errorf("subdomains with OTX: %q", got.Output)
	}
}

func TestOsintIPInfo(t *testing.T) {
	osintServer(t)
	for _, c := range []ocase{
		{oc("ip_info", `{"ip":"8.8.8.8"}`), true, "8.8.8.8\n" +
			"InternetDB: ports 53, 443; hostnames dns.google, x.test; tags cdn; vulns (2) CVE-2020-1, CVE-2021-2\n" +
			"owner: AS15169 Google LLC; Mountain View, California, US  [CDN/hosting: location is the provider's, not a person's]\n" +
			"PTR: dns.google"},
		{oc("ip_info", `{"ip":"9.9.9.9"}`), true, "9.9.9.9\nInternetDB: no data (never seen scanning or no open ports)\n" +
			"ipinfo: JSONDecodeError\nPTR: NXDOMAIN"},
		{oc("ip_info", `{"ip":"192.168.0.1"}`), true, "192.168.0.1 is a private or reserved address: nothing public to look up"},
		{oc("ip_info", `{"ip":"100.64.1.1"}`), true, "100.64.1.1 is a private or reserved address: nothing public to look up"},
		{oc("ip_info", `{"ip":"example.com"}`), false, "Error: give an IP address (use dns_lookup to resolve a name first)"},
	} {
		got := goOsint(t, "", c.call)
		if got.OK != c.ok || got.Output != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.call.Args, got.Output, c.want)
		}
	}
}

func TestOsintArchiveSave(t *testing.T) {
	osintServer(t)
	got := goOsint(t, "", oc("archive_save", `{"url":"example.com/page"}`))
	if got.Output != "saved: https://web.archive.org/web/20240101000000/https://example.com/page" {
		t.Errorf("save: %q", got.Output)
	}
	got = goOsint(t, "", oc("archive_save", `{"url":"blocked.example"}`))
	if got.OK || got.Output != "Error: Wayback save failed: HTTP 523 origin unreachable" {
		t.Errorf("save failed: %q", got.Output)
	}
}

func TestOsintUsername(t *testing.T) {
	osintServer(t)
	got := goOsint(t, "", oc("username_search", `{"username":" @blue123","include_nsfw":true,`+
		`"sites":["1337x","2dimensions","GitHub","Avizo","Discord","APClips"]}`))
	lines := strings.Split(got.Output, "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[0], "username 'blue123': 4 account(s) found on 6 sites checked in ") ||
		!strings.HasSuffix(lines[0], "s") {
		t.Fatalf("username: %q", got.Output)
	}
	want := "(left out: 1 sites that also 'found' a random control name, 1 blocked by WAF, 0 errors, 0 name not allowed)\n\n" +
		"- 1337x: https://www.1337x.to/user/blue123/\n- 2Dimensions: https://2Dimensions.com/a/blue123\n" +
		"- Avizo: https://www.avizo.cz/blue123/\n- Discord: https://discord.com\n" +
		"\nWAF-blocked (could not tell): APClips\n" +
		"\nA hit means the URL exists for that name, not that it is the same person; open profiles before linking identities."
	if rest := strings.Join(lines[1:], "\n"); rest != want {
		t.Errorf("username:\n got %q\nwant %q", rest, want)
	}
	got = goOsint(t, "", oc("username_search", `{"username":"bad--name","sites":["GitHub","1337x"]}`))
	if !strings.Contains(got.Output, ": 0 account(s) found on 2 sites checked") || !strings.Contains(got.Output, ", 2 name not allowed)") {
		t.Errorf("illegal names: %q", got.Output)
	}
	got = goOsint(t, "", oc("username_search", `{"username":" @ "}`))
	if got.OK || got.Output != "Error: empty username" {
		t.Errorf("empty: %q", got.Output)
	}
}

func TestOsintSherlockRegex(t *testing.T) {
	for rx, cases := range map[string]map[string]bool{
		`^(?![.-])[a-zA-Z0-9_.-]{3,20}$`:                      {"abc": true, ".abc": false, "-ab": false, "a.b-c": true, "ab": false},
		`^[a-zA-Z0-9](?:[a-zA-Z0-9]|-(?=[a-zA-Z0-9])){0,38}$`: {"a-b": true, "a--b": false, "ab-": false, strings.Repeat("a", 39): true, strings.Repeat("a", 40): false},
		`^(?!-)[a-zA-Z0-9_.-]{2,255}(?<!\.)$`:                 {"ab": true, "-ab": false, "ab.": false},
		`^(?!-)[a-zA-Z0-9-]{3,}(?<!-)$`:                       {"abc": true, "-abc": false, "abc-": false},
		`^((?!\.).)*$`:                                        {"abc": true, "a.b": false, "": true},
		`^(?! )[\w -]{1,12}(?<! )$`:                           {"é b": true, " ab": false, "ab ": false},
		`^[\w-]{,34}$`:                                        {"abc": true, strings.Repeat("a", 35): false, "": true},
		`^\w{3,20}$`:                                          {"żółw": true, "ab": false},
	} {
		f := sherlockRegex(rx)
		for s, want := range cases {
			if f(s) != want {
				t.Errorf("%s on %q: got %v", rx, s, !want)
			}
		}
	}
	// every site's pattern compiles for RE2 or has a hand rewrite
	for name, info := range sherlock() {
		if rx, ok := info["regexCheck"].(string); ok {
			if _, err := pyRegex(rx); err != nil && sherlockRewrites[rx] == nil {
				t.Errorf("%s: %s neither compiles nor is rewritten", name, rx)
			}
		}
	}
}

func TestOsintParity(t *testing.T) {
	srv := osintServer(t)
	ws := osintWorkspace(t)
	cases := osintCases(ws)
	cases = append(cases,
		ocase{call: oc("dork_suggest", `{}`)},
		ocase{call: oc("dork_suggest", `{"category":"login","domain":"https://Example.com/x","limit":3}`)},
		ocase{call: oc("dork_suggest", `{"contains":"phpmyadmin","limit":2}`)},
		ocase{call: oc("reddit_user", `{"username":"many"}`)},
		ocase{call: oc("reddit_user", `{"username":"spez","max_items":2}`)},
		ocase{call: oc("email_headers", `{"headers":"From: a@x.test\nReceived: from h ([1.2.3.4]) by m; Sat, 30 Feb 2024 10:00:00 +0000\n"}`)},
		ocase{call: oc("email_headers", `{"headers":`+jsonStr(emailTricky)+`}`)},
		ocase{call: oc("email_headers", `{"headers":`+jsonStr(emailDates)+`}`)},
		ocase{call: oc("email_headers", `{"headers":"Subject: only\rFrom: lone-cr@x.test\r\nTo: t@y.test\n"}`)},
		ocase{call: oc("leak_check", `{"target":"user.name+tag@sub.domain.co"}`)},
		ocase{call: oc("leak_check", `{"target":"üser@exämple.com"}`)},
		ocase{call: oc("leak_check", `{"target":"my-site.co.uk"}`)},
		ocase{call: oc("social_lookup", `{"handle":"carol.example","mastodon_instance":"https://mastodon.social/"}`)},
		ocase{call: oc("dork_suggest", `{"category":"server","domain":"*.Example.com:8080","contains":"apache","limit":3}`)},
		ocase{call: oc("archive_snapshots", `{"url":" http://example.com/page ","until":"2021-12","limit":-5}`)},
		ocase{call: oc("subdomains", `{"domain":"EXAMPLE.com."}`)},
	)
	var calls []ocall
	for _, c := range cases {
		calls = append(calls, ocall{c.call.Name, json.RawMessage(strings.ReplaceAll(string(c.call.Args), "SRV", srv.URL))})
	}
	py := pyOsint(t, srv, ws, calls)
	if len(py) != len(calls) {
		t.Fatalf("%d Python results for %d calls", len(py), len(calls))
	}
	var mu sync.Mutex
	for i, c := range calls {
		gol := goOsint(t, ws, c)
		mu.Lock()
		if os.Getenv("OSINT_DUMP") != "" {
			t.Logf("%s(%s):\n%s", c.Name, c.Args, py[i].Output)
		}
		if gol != py[i] {
			t.Errorf("%s(%s):\n py (ok=%v): %q\n go (ok=%v): %q", c.Name, c.Args, py[i].OK, py[i].Output, gol.OK, gol.Output)
		}
		mu.Unlock()
	}
}
