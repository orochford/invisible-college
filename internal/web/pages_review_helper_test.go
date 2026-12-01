package web

// The review helper: reading the model's reply, the grounding checks, and the routes against a throwaway
// database with a fake model (no paid model is ever called).

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/db"
	"dixie/internal/testdb"
	"dixie/migrations"
)

func TestReviewHelperParse(t *testing.T) {
	raw, err := rhParse("<think>hmm</think>Here it is:\n```json\n{\"verdict\": \"Fix\", \"confidence\": \"high\", \"reason\": \"r\", " +
		"\"evidence\": \"e\", \"changes\": [{\"field\": \"date\", \"value\": 1965, \"evidence\": \"in 1965\"}]}\n```")
	if err != nil || raw.Verdict != "fix" || raw.Confidence != 0.9 || len(raw.Changes) != 1 || raw.Changes[0].Value != "1965" ||
		raw.Changes[0].Evidence != "in 1965" {
		t.Fatalf("parse: %+v %v", raw, err)
	}
	raw, err = rhParse(`{"verdict": "keep", "confidence": 80, "changes": {"shape": {"value": "disc", "evidence": "a disc"}, "color": "red"}}`)
	if err != nil || raw.Confidence != 0.8 || len(raw.Changes) != 2 || raw.Changes[0].Field != "color" || raw.Changes[0].Value != "red" ||
		raw.Changes[1].Field != "shape" || raw.Changes[1].Evidence != "a disc" {
		t.Fatalf("parse object changes: %+v %v", raw, err)
	}
	if _, err := rhParse("I think it should be dropped."); err == nil {
		t.Error("a reply with no JSON must fail")
	}
	if _, err := rhParse(`{"verdict": "drop", `); err == nil {
		t.Error("broken JSON must fail")
	}
}

const rhTestPage = `REPORT OF UNIDENTIFIED FLYING OBJECT
On August 25, 1965 at 9:30 p.m. two state troopers near Exeter, N.H., watched a
bright red disc-shaped object hover over the field for about ten minutes before it
moved off to the west at great speed. Officer Bertrand said it made no sound.`

func TestReviewHelperGrounding(t *testing.T) {
	sg := grObj{{"date", "1965"}, {"time_of_day", nil}, {"location", "Exeter"}, {"shape", "cigar"}, {"quote", "an object hovered"}}
	raw := rhRaw{Verdict: "fix", Confidence: 0.8, Reason: "The page dates it.", Evidence: "On August 25, 1965",
		Changes: []rhRawChange{
			{"date", "1965-08-25", "On August 25, 1965"},                                                   // backed: month name and day
			{"time_of_day", "21:30", "at 9:30 p.m."},                                                       // backed: 12-hour clock
			{"shape", "disc", "bright red disc-shaped object"},                                             // backed
			{"color", "green", "bright red disc-shaped object"},                                            // the evidence doesn't say green
			{"duration", "about twenty minutes", "for about ten minutes"},                                  // wrong number
			{"witnesses", "two state troopers", "two state troopers near"},                                 // backed (number word)
			{"region", "New Hampshire", "near Exeter, N.H."},                                               // not written out on the page
			{"country", "United States", "near Exeter, N.H."},                                              // the page doesn't name it
			{"location", "Exeter, N.H.", "watched a bright blue saucer"},                                   // the evidence isn't on the page
			{"outcome", "explained", "it made no sound"},                                                   // not an outcome the table uses
			{"quote", "two state troopers near Exeter, N.H., watched a bright red disc-shaped object", ""}, // on the page
			{"summary", "Two troopers saw a red disc hover near Exeter for ten minutes.", ""},
			{"shape", "sphere", "a sphere"}, // a second shape: ignored
			{"date", "", "x"},               // empty: ignored
		}}
	got := rhCheck(raw, sg, []string{rhTestPage}, []fxPage{{0, rhTestPage}}, false)
	want := map[string]bool{"date": true, "time_of_day": true, "shape": true, "color": false, "duration": false,
		"witnesses": true, "region": false, "country": false, "location": false, "outcome": false, "quote": true, "summary": true}
	if len(got.Changes) != len(want) {
		t.Fatalf("changes: %+v", got.Changes)
	}
	for _, c := range got.Changes {
		if w, ok := want[c.Field]; !ok || w != c.Supported {
			t.Errorf("%s = %q: supported %v (%s), want %v", c.Field, c.Value, c.Supported, c.Note, w)
		}
		if !c.Supported && c.Note == "" {
			t.Errorf("%s: an unsupported value must say why", c.Field)
		}
	}
	if got.Verdict != "fix" || !got.EvidenceFound || got.Confidence != 0.8 {
		t.Errorf("verdict %q evidence %v confidence %v", got.Verdict, got.EvidenceFound, got.Confidence)
	}
	if got.Changes[0].Field != "date" || got.Changes[len(got.Changes)-1].Field != "quote" {
		t.Errorf("changes in the page's order: %+v", got.Changes)
	}

	// nothing it proposes is on the page: not a fix, and it says so; an invented reason quote halves confidence
	raw = rhRaw{Verdict: "fix", Confidence: 0.8, Reason: "It was a cigar.", Evidence: "a long silver cigar",
		Changes: []rhRawChange{{"shape", "cigar-shaped", "a long silver cigar"}, {"date", "1966-01-02", "On August 25, 1965"}}}
	got = rhCheck(raw, sg, []string{rhTestPage}, []fxPage{{0, rhTestPage}}, false)
	if got.Verdict != "unsure" || got.EvidenceFound || got.Confidence != 0.4 || !strings.Contains(got.Note, "doesn't support") {
		t.Errorf("unsupported fix: %+v", got)
	}
	// a quote read from the page image must be in the stored text too
	raw = rhRaw{Verdict: "fix", Changes: []rhRawChange{{"quote", "the craft rose silently over the trees", ""}}}
	got = rhCheck(raw, sg, []string{"the craft rose silently over the trees"}, []fxPage{{0, "garbled ocr"}}, true)
	if got.Changes[0].Supported || !strings.Contains(got.Changes[0].Note, "page image") || got.Verdict != "unsure" {
		t.Errorf("image quote: %+v", got)
	}
	// drop carries no changes; keep with supported changes is a fix
	if g := rhCheck(rhRaw{Verdict: "drop", Changes: raw.Changes}, sg, []string{rhTestPage}, nil, false); g.Verdict != "drop" || len(g.Changes) != 0 {
		t.Errorf("drop: %+v", g)
	}
	if g := rhCheck(rhRaw{Verdict: "keep", Changes: []rhRawChange{{"shape", "disc", "disc-shaped"}}}, sg, []string{rhTestPage}, nil, false); g.Verdict != "fix" {
		t.Errorf("keep with a change: %+v", g)
	}
	if !rhPoorText("~~ ,. 1l| ;; ..") || rhPoorText(rhTestPage) {
		t.Error("poor text")
	}
	// evidence elided with "..." is found when its parts are in order
	if i, _ := rhFind(rhNorm(rhTestPage), "On August 25, 1965 … watched a bright red"); i < 0 {
		t.Error("elided evidence")
	}
	if i, _ := rhFind(rhNorm(rhTestPage), "watched a bright red ... On August 25"); i >= 0 {
		t.Error("elided evidence out of order")
	}
}

// rhEnv is a throwaway database with one document, a fake model and the web server.
type rhEnv struct {
	t      *testing.T
	pool   *pgxpool.Pool
	ts     *httptest.Server
	mu     sync.Mutex
	reply  string
	bodies []string
}

func newRHEnv(t *testing.T, withModel bool) *rhEnv {
	ctx := context.Background()
	e := &rhEnv{t: t}
	pool, err := pgxpool.New(ctx, testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	e.pool = pool
	c, _ := pool.Acquire(ctx)
	if _, err := db.Apply(ctx, c.Conn(), migrations.FS, 1024, ""); err != nil {
		t.Fatal(err)
	}
	c.Release()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		e.bodies = append(e.bodies, string(raw))
		answer := e.reply
		e.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": answer}}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 50}})
	}))
	t.Cleanup(model.Close)
	qs := []string{
		"INSERT INTO settings(key, value) VALUES('web_token', 'tok')",
		"INSERT INTO documents(id, title, source, kind, meta) VALUES(1, 'Blue Book', 'mem://1', 'text', '{}')",
		"INSERT INTO doc_pages(document_id, idx, label, text) VALUES(1, 0, '1', 'Contents. Chapter one.'), (1, 1, '2', $$" + rhTestPage + "$$)",
		"INSERT INTO sightings(id, document_id, page_idx, date, location, shape, quote, quote_located) VALUES" +
			"(1, 1, 1, '1965', 'Exeter', 'cigar', 'an object hovered', false), (2, 1, 0, NULL, NULL, NULL, 'Chapter one', false)," +
			"(3, 1, NULL, NULL, 'Exeter', NULL, 'state troopers near Exeter watched', false)",
	}
	if withModel {
		// a Hugging Face model id at a fake router, so the reasoning_effort field is sent
		t.Setenv("HF_TOKEN", "hf_test")
		qs = append(qs, "INSERT INTO model_aliases(alias, model, api_base) VALUES('extraction', 'huggingface/zai-org/GLM-test', '"+model.URL+"/v1')")
	}
	for _, q := range qs {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s := New(pool, "Test", "test", "")
	s.SetChat(ChatOptions{Models: fxEmbedFake{}})
	e.ts = httptest.NewServer(s)
	t.Cleanup(e.ts.Close)
	return e
}

func (e *rhEnv) do(method, path, tok string, body any, origin string) (int, map[string]any) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path+"?t="+tok, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var v map[string]any
	json.Unmarshal(raw, &v)
	if v == nil {
		v = map[string]any{"raw": string(raw)}
	}
	return resp.StatusCode, v
}

func (e *rhEnv) val(q string, args ...any) any {
	var v any
	if err := e.pool.QueryRow(context.Background(), q, args...).Scan(&v); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return v
}

func (e *rhEnv) calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.bodies)
}

func TestReviewHelperRoutes(t *testing.T) {
	e := newRHEnv(t, true)
	e.reply = `{"verdict": "fix", "confidence": 0.85, "reason": "The page gives the full date: \"On August 25, 1965\".",
		"evidence": "On August 25, 1965 at 9:30 p.m.",
		"changes": [{"field": "date", "value": "1965-08-25", "evidence": "On August 25, 1965"},
		            {"field": "shape", "value": "disc", "evidence": "bright red disc-shaped object"},
		            {"field": "color", "value": "green", "evidence": "bright red disc-shaped object"},
		            {"field": "quote", "value": "two state troopers near Exeter, N.H., watched a bright red disc-shaped object", "evidence": ""}]}`
	own := e.ts.URL

	code, st := e.do("GET", "/review/s/helper", "tok", nil, "")
	if code != 200 || st["ready"] != true || st["model"] != "huggingface/zai-org/GLM-test" {
		t.Fatalf("status: %d %v", code, st)
	}
	// the token and this site's origin are required; JSON too
	if code, _ := e.do("POST", "/review/s/1/suggest", "nope", map[string]any{}, own); code != 403 {
		t.Errorf("wrong token: %d", code)
	}
	if code, res := e.do("POST", "/review/s/1/suggest", "tok", map[string]any{}, ""); code != 403 || res["error"] != anGuardMsg {
		t.Errorf("no origin: %d %v", code, res)
	}
	if code, _ := e.do("POST", "/review/s/1/suggest", "tok", map[string]any{}, "http://evil.example"); code != 403 {
		t.Errorf("another origin: %d", code)
	}
	if e.calls() != 0 {
		t.Fatal("a refused request called the model")
	}
	if code, res := e.do("GET", "/review/s/1/suggest", "tok", nil, ""); code != 200 || res["suggestion"] != nil {
		t.Errorf("nothing cached yet: %d %v", code, res)
	}

	code, res := e.do("POST", "/review/s/1/suggest", "tok", map[string]any{}, own)
	if code != 200 {
		t.Fatalf("suggest: %d %v", code, res)
	}
	sg := res["suggestion"].(map[string]any)
	if sg["verdict"] != "fix" || sg["evidence_found"] != true || sg["page_label"] != "2" {
		t.Errorf("suggestion: %v", sg)
	}
	ok := map[string]bool{}
	for _, c := range sg["changes"].([]any) {
		c := c.(map[string]any)
		ok[c["field"].(string)] = c["supported"].(bool)
	}
	if !ok["date"] || !ok["shape"] || ok["color"] || !ok["quote"] {
		t.Errorf("checks: %v", ok)
	}
	body := e.bodies[0]
	if !strings.Contains(body, `"reasoning_effort":"low"`) || !strings.Contains(body, `"max_tokens":4000`) ||
		!strings.Contains(body, "Exeter, N.H.") || !strings.Contains(body, `\"shape\":\"cigar\"`) {
		t.Errorf("request: %s", body)
	}
	if n := e.val("SELECT count(*) FROM llm_usage WHERE kind='review_helper' AND model LIKE '%GLM-test%'"); n != int64(1) {
		t.Errorf("usage rows: %v", n)
	}
	// cached: neither a GET nor a second POST asks the model again; refresh does
	if code, res := e.do("GET", "/review/s/1/suggest", "tok", nil, ""); code != 200 || res["suggestion"] == nil {
		t.Errorf("cached: %d %v", code, res)
	}
	e.do("POST", "/review/s/1/suggest", "tok", map[string]any{}, own)
	if e.calls() != 1 {
		t.Errorf("a fresh suggestion was asked for again: %d calls", e.calls())
	}

	// a sighting with no page: the helper reads the page its words are on
	e.reply = `{"verdict": "keep", "confidence": 0.7, "reason": "ok", "evidence": "two state troopers", "changes": []}`
	if code, res := e.do("POST", "/review/s/3/suggest", "tok", map[string]any{}, own); code != 200 ||
		res["suggestion"].(map[string]any)["page_label"] != "2" || !strings.Contains(res["suggestion"].(map[string]any)["note"].(string), "No page is recorded") {
		t.Errorf("guessed page: %d %v", code, res)
	}
	// on a guessed page, "it isn't here" is not a reason to drop the sighting: the helper says it isn't sure
	e.reply = `{"verdict": "drop", "confidence": 0.9, "reason": "The page does not mention this sighting.", "changes": []}`
	if code, res := e.do("POST", "/review/s/3/suggest", "tok", map[string]any{"refresh": true}, own); code != 200 ||
		res["suggestion"].(map[string]any)["verdict"] != "unsure" ||
		!strings.Contains(res["suggestion"].(map[string]any)["note"].(string), "Open the document to find where it comes from") {
		t.Errorf("guessed page, drop: %d %v", code, res)
	}

	// accepting: the fix goes through the review's save path and records the model, what was taken as suggested
	// and what the person changed first
	if code, res := e.do("POST", "/review/s/2/act", "tok", map[string]any{"action": "ok", "ai": true}, ""); code != 400 ||
		!strings.Contains(res["error"].(string), "no helper suggestion") {
		t.Errorf("accept without a suggestion: %d %v", code, res)
	}
	code, res = e.do("POST", "/review/s/1/act", "tok", map[string]any{"action": "fix", "ai": true,
		"fields": map[string]any{"date": "1965-08-25", "shape": "disc-shaped", "witnesses": "two state troopers"}}, "")
	if code != 200 {
		t.Fatalf("accept: %d %v", code, res)
	}
	s := res["sighting"].(map[string]any)
	if s["date"] != "1965-08-25" || s["year"] != 1965.0 || s["shape"] != "disc-shaped" || s["witnesses"] != "two state troopers" || s["review"] != "fixed" {
		t.Errorf("fixed: %v", s)
	}
	prev := s["review_prev"].([]any)
	ai := prev[len(prev)-1].(map[string]any)["ai"].(map[string]any)
	if ai["model"] != "huggingface/zai-org/GLM-test" || ai["verdict"] != "fix" || ai["approved_by"] != "person" ||
		strings.Join(asStrs(ai["accepted"]), ",") != "date" || strings.Join(asStrs(ai["edited"]), ",") != "shape" ||
		strings.Join(asStrs(ai["own"]), ",") != "witnesses" {
		t.Errorf("provenance: %v", ai)
	}
	if a := e.val("SELECT decided_action FROM review_suggestions WHERE sighting_id=1"); a != "fix" {
		t.Errorf("decision on the suggestion: %v", a)
	}
	// the sighting changed, so its suggestion is stale now
	if code, res := e.do("GET", "/review/s/1/suggest", "tok", nil, ""); code != 200 || res["suggestion"] != nil || res["stale"] != true {
		t.Errorf("stale: %d %v", code, res)
	}
	// undo puts the values back and clears the decision
	if code, _ := e.do("POST", "/review/s/1/act", "tok", map[string]any{"action": "undo"}, ""); code != 200 {
		t.Errorf("undo: %d", code)
	}
	if a := e.val("SELECT decided_action FROM review_suggestions WHERE sighting_id=1"); a != nil {
		t.Errorf("decision after undo: %v", a)
	}
	// accepting a drop
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO review_suggestions(sighting_id, basis, model, verdict, confidence, suggestion)
		VALUES(2, 'x', 'm', 'drop', 0.9, '{"verdict": "drop", "changes": []}')`); err != nil {
		t.Fatal(err)
	}
	// the helper's order: likely drops first, the queue's own order otherwise; nothing is changed by it
	code, qh := e.doRaw("/review/queue?t=tok&order=helper")
	if ids := qh["ids"].([]any); code != 200 || len(ids) != 3 || ids[0] != 2.0 {
		t.Errorf("helper order: %d %v", code, qh)
	}
	if h := qh["helper"].(map[string]any)["2"].(map[string]any); h["verdict"] != "drop" || h["confidence"] != 0.9 {
		t.Errorf("hints: %v", qh["helper"])
	}
	if code, res := e.do("POST", "/review/s/2/act", "tok", map[string]any{"action": "drop", "ai": true}, ""); code != 200 ||
		res["sighting"].(map[string]any)["review"] != "dropped" {
		t.Errorf("accept drop: %d %v", code, res)
	}
	if a := e.val("SELECT decided_fields->>'model' FROM review_suggestions WHERE sighting_id=2"); a != "m" {
		t.Errorf("drop decision: %v", a)
	}
}

func (e *rhEnv) doRaw(pathQuery string) (int, map[string]any) {
	resp, err := http.Get(e.ts.URL + pathQuery)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	json.NewDecoder(resp.Body).Decode(&v)
	return resp.StatusCode, v
}

func asStrs(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func TestReviewHelperNoModel(t *testing.T) {
	t.Setenv("HF_TOKEN", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	e := newRHEnv(t, false)
	code, st := e.do("GET", "/review/s/helper", "tok", nil, "")
	if code != 200 || st["ready"] != false || !strings.Contains(st["reason"].(string), "Extraction model") ||
		!strings.Contains(st["reason"].(string), "System → Models") {
		t.Fatalf("status: %d %v", code, st)
	}
	code, res := e.do("POST", "/review/s/1/suggest", "tok", map[string]any{}, e.ts.URL)
	if code != 503 || res["error"] != st["reason"] || e.calls() != 0 {
		t.Errorf("suggest without a model: %d %v", code, res)
	}
	// a hosted model whose key is missing can't run either
	if _, err := e.pool.Exec(context.Background(), "INSERT INTO model_aliases(alias, model) VALUES('extraction', 'huggingface/zai-org/GLM-test')"); err != nil {
		t.Fatal(err)
	}
	if _, st := e.do("GET", "/review/s/helper", "tok", nil, ""); st["ready"] != false || !strings.Contains(st["reason"].(string), "HF_TOKEN") {
		t.Errorf("missing key: %v", st)
	}
}
