package webtools

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func webServer(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "dixie-flatline/0.1" {
			t.Errorf("UA %q", r.Header.Get("User-Agent"))
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html><head><title>T &amp; U</title><style>p{color:red}</style><SCRIPT>var x='<b>';</script></head>\n"+
			"<body><h1>Socorro&nbsp;1964</h1>\n\n\n   <p>Lonnie   Zamora\t\tsaw &lt;it&gt; &#8212; &eacute; &copy</p>\n \n<noscript>no js</noscript></body></html>")
	})
	mux.HandleFunc("/plain", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "  <b>not stripped</b>\n\n\n\nend  ")
	})
	mux.HandleFunc("/latin", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=iso-8859-1")
		w.Write([]byte("caf\xe9"))
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/page?x=1", http.StatusFound) })
	mux.HandleFunc("/gone", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "gone", 410) })
	mux.HandleFunc("/html/", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("q") == "fail" {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		var b strings.Builder
		b.WriteString("<html><body>")
		for i := 1; i <= 30; i++ {
			href := fmt.Sprintf("//duckduckgo.com/l/?uddg=https%%3A%%2F%%2Fexample.org%%2Fcase%%2F%d%%3Fa%%3D1%%26b%%3D%%25C3%%25A9&amp;rut=abc", i)
			if i == 3 {
				href = "https://duckduckgo.com/y.js?ad_domain=x"
			}
			if i == 4 {
				href = "https://direct.example/plain"
			}
			fmt.Fprintf(&b, `<div class="result results_links results_links_deep web-result"><h2><a rel="nofollow" class="result__a" href="%s">Case <b>%d</b> &amp; more</a></h2>`, href, i)
			if i%2 == 0 {
				fmt.Fprintf(&b, `<a class="result__snippet" href="x">Snippet <b>%d</b> &quot;quoted&quot;</a>`, i)
			}
			b.WriteString("</div>")
		}
		b.WriteString(`<div class="result results_links"><a class="nothing">no link</a></div></body></html>`)
		fmt.Fprint(w, b.String())
	})
	mux.HandleFunc("/domain/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/domain/")
		switch name {
		case "nothing.example":
			http.NotFound(w, r)
			return
		case "broken.example":
			w.WriteHeader(500)
			return
		case "moved.example":
			http.Redirect(w, r, "/registry/domain/moved.example", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/rdap+json")
		fmt.Fprint(w, `{"ldhName":"EXAMPLE.ORG","handle":"D1","status":["active","client transfer prohibited"],
			"events":[{"eventAction":"registration","eventDate":"1995-08-31T04:00:00Z"},{"eventAction":"expiration"}],
			"nameservers":[{"ldhName":"A.IANA-SERVERS.NET"},{}],
			"entities":[{"roles":["registrar"],"handle":"376","vcardArray":["vcard",[["version",{},"text","4.0"],["fn",{},"text","Registrar Inc."],["email",{},"text","abuse@reg.example"]]],
			  "entities":[{"roles":["abuse"],"vcardArray":["vcard",[["fn",{},"text",""],["email",{},"text","REDACTED FOR PRIVACY"]]]}]},
			 {"roles":["registrant"],"vcardArray":["vcard",[["org",{},"text","Example Org"]]]}]}`)
	})
	mux.HandleFunc("/registry/domain/moved.example", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ldhName":"moved.example","port43":"whois.x"}`)
	})
	mux.HandleFunc("/ip/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"handle":"NET-1","startAddress":"1.1.1.0","endAddress":"1.1.1.255","country":"AU","type":"ASSIGNED",
			"cidr0_cidrs":[{"v4prefix":"1.1.1.0","length":24}],"name":"APNIC-LABS"}`)
	})
	mux.HandleFunc("/autnum/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"handle":"AS13335","name":"CLOUDFLARENET","entities":[]}`)
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func TestWebToolsParity(t *testing.T) {
	d := newDB(t)
	s := webServer(t)
	oldDDG, oldRDAP := DuckDuckGoURL, RDAPBase
	DuckDuckGoURL, RDAPBase = s.URL+"/html/", s.URL
	defer func() { DuckDuckGoURL, RDAPBase = oldDDG, oldRDAP }()
	calls := []tcall{
		{Name: "http_get", Args: `{"url":"` + s.URL + `/page"}`},
		{Name: "http_get", Args: `{"url":"` + s.URL + `/plain"}`},
		{Name: "http_get", Args: `{"url":"` + s.URL + `/latin"}`},
		{Name: "http_get", Args: `{"url":"` + s.URL + `/moved"}`},
		{Name: "http_get", Args: `{"url":"` + s.URL + `/gone"}`},
		{Name: "http_get", Args: `{"url":"ftp://example.org/x"}`},
		{Name: "http_get", Args: `{"url":"` + s.URL + `"}`},
		{Name: "web_search", Args: `{"query":"socorro"}`},
		{Name: "web_search", Args: `{"query":"socorro","max_results":40}`},
		{Name: "web_search", Args: `{"query":"socorro","max_results":2}`},
		{Name: "web_search", Args: `{"query":"socorro","max_results":0}`},
		{Name: "web_search", Args: `{"query":"fail"}`},
		{Name: "rdap_lookup", Args: `{"query":" example.org "}`},
		{Name: "rdap_lookup", Args: `{"query":"nothing.example"}`},
		{Name: "rdap_lookup", Args: `{"query":"broken.example"}`},
		{Name: "rdap_lookup", Args: `{"query":"moved.example"}`},
		{Name: "rdap_lookup", Args: `{"query":"1.1.1.1"}`},
		{Name: "rdap_lookup", Args: `{"query":"2606:4700::1111"}`},
		{Name: "rdap_lookup", Args: `{"query":"as13335"}`},
	}
	py := pyRun(t, d, calls, map[string]string{"https://html.duckduckgo.com": s.URL, "https://rdap.org": s.URL})
	gol := goRun(t, d.env(), d.AgentID, calls)
	same(t, calls, py, gol)
	for _, i := range []int{0, 7, 12} {
		t.Logf("%s", gol[i].Output)
	}
}
