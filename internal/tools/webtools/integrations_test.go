package webtools

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIntegrationToolsParity(t *testing.T) {
	d := newDB(t)
	t.Setenv("DIXIE_TEST_API_KEY", "sekrit-123456")
	t.Setenv("DIXIE_TEST_MISSING_KEY", "")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/v1/echo":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"method": r.Method, "query": r.URL.RawQuery, "auth": r.Header.Get("X-Api-Key"),
				"ua": r.Header.Get("User-Agent"), "body": string(body), "ctype": r.Header.Get("Content-Type"), "n": 1.5, "big": 12345678901,
				"nested": map[string]any{"z": []any{1, "é"}, "a": nil}})
		case "/v1/page":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<p>Key: sekrit-123456</p>\n\n\n<script>x</script><b>bold &amp; more</b>")
		case "/v1/redirect":
			http.Redirect(w, r, "/v1/echo", http.StatusFound)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, "not here")
		}
	}))
	defer api.Close()
	d.exec(t, "INSERT INTO documents (id, title, source) VALUES (7, 'Echo API docs', 'integration')")
	d.exec(t, "INSERT INTO doc_pages (document_id, idx, label, text) VALUES (7, 0, '1', 'GET /v1/echo returns the request.'), (7, 1, 'ii', 'POST works too.')")
	d.exec(t, "INSERT INTO integrations(name, description, base_url, auth_header, auth_template, secret_name, approval, docs_document_id) VALUES "+
		"('Echo', 'echoes requests', $1, 'X-Api-Key', 'key={secret}', 'DIXIE_TEST_API_KEY', 'writes', 7),"+
		"('Locked', '', $2, 'Authorization', 'Bearer {secret}', 'DIXIE_TEST_MISSING_KEY', 'always', NULL),"+
		"('Open', 'no key', $1, 'Authorization', 'Bearer {secret}', NULL, 'never', NULL)", api.URL+"/v1/", api.URL+"/locked")
	calls := []tcall{
		{Name: "list_integrations", Args: `{}`},
		{Name: "read_integration_docs", Args: `{"integration":"echo"}`},
		{Name: "read_integration_docs", Args: `{"integration":"open"}`},
		{Name: "read_integration_docs", Args: `{"integration":"nope"}`},
		{Name: "call_api", Args: `{"integration":"Echo","method":"get","path":"/echo","query":{"b":"2","a":true,"n":3,"l":["x","y"],"s":"a b&c"}}`},
		{Name: "call_api", Args: `{"integration":"Echo","method":"POST","path":"echo","json_body":{"z":1,"a":"é","n":null}}`, Approved: true},
		{Name: "call_api", Args: `{"integration":"Echo","method":"POST","path":"echo","json_body":{"z":1}}`},
		{Name: "call_api", Args: `{"integration":"Echo","method":"GET","path":"page"}`},
		{Name: "call_api", Args: `{"integration":"Echo","method":"GET","path":"missing"}`},
		{Name: "call_api", Args: `{"integration":"Echo","method":"GET","path":"redirect"}`},
		{Name: "call_api", Args: `{"integration":"Echo","method":"GET","path":"//evil.example/x"}`},
		{Name: "call_api", Args: `{"integration":"Echo","method":"GET","path":"../other"}`},
		{Name: "call_api", Args: `{"integration":"Locked","method":"GET","path":"x"}`, Approved: true},
		{Name: "call_api", Args: `{"integration":"Open","method":"DELETE","path":"echo"}`},
		{Name: "call_api", Args: `{"integration":"Ghost","method":"GET","path":"x"}`},
	}
	py := pyRun(t, d, calls, nil)
	gol := goRun(t, d.env(), d.AgentID, calls)
	same(t, calls, py, gol)
}
