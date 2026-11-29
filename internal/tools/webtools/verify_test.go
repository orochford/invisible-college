package webtools

import (
	"regexp"
	"testing"
)

// The source checker itself has its own parity tests (internal/sourcecheck); these run the three tools on two
// fresh databases with a library page whose stored text is checked. The URLs are on .invalid (RFC 2606): nothing is
// fetched from the web.
func TestVerifyToolsParity(t *testing.T) {
	seed := func(d *tdb) {
		d.exec(t, "INSERT INTO documents (id, title, source, url, published) VALUES (1, 'Socorro landing report', 'web', "+
			"'https://socorro.invalid/zamora', '1964-04-25')")
		d.exec(t, "INSERT INTO doc_pages (document_id, idx, label, text) VALUES (1, 0, '1', $1)",
			"Socorro landing report\n\nOn April 24, 1964, police officer Lonnie Zamora saw a shiny object land south of Socorro, "+
				"New Mexico. He reported two small figures in white coveralls standing beside it. Project Blue Book listed the case "+
				"as unidentified.\n")
	}
	calls := []tcall{
		{Name: "check_sources", Args: `{"citations":[{"url":"https://socorro.invalid/zamora","claim":"Lonnie Zamora saw a shiny object land near Socorro on April 24, 1964.",` +
			`"quote":"police officer Lonnie Zamora saw a shiny object land south of Socorro","title":"Socorro landing report"},` +
			`{"url":"https://socorro.invalid/zamora","claim":"Project Blue Book explained the case as a balloon in 1967."}]}`},
		{Name: "check_text", Args: `{"text":"On April 24, 1964, Lonnie Zamora saw a shiny object land south of Socorro, New Mexico [Socorro landing report](https://socorro.invalid/zamora). Short [x](https://socorro.invalid/zamora)."}`},
		{Name: "check_text", Args: `{"text":"No links here at all."}`},
		{Name: "check_sources", Args: `{"citations":[]}`},
		{Name: "check_sources", Args: `{"citations":[{"url":"ftp://x","claim":"c"}]}`},
		{Name: "check_sources", Args: `{"citations":[{"url":"https://socorro.invalid/zamora","claim":"   "}]}`},
		{Name: "check_sources", Args: `{"citations":[{"url":"https://socorro.invalid/zamora","claim":"A claim here."}],"policy":"lenient"}`},
		{Name: "check_page", Args: `{"url":"https://socorro.invalid/zamora"}`},
		{Name: "check_page", Args: `{"url":"socorro.invalid"}`},
	}
	pyDB, goDB := newDB(t), newDB(t)
	seed(pyDB)
	seed(goDB)
	py := pyRun(t, pyDB, calls, nil)
	gol := goRun(t, goDB.env(), goDB.AgentID, calls)
	runID := regexp.MustCompile(`"run_id": \d+`)
	for i := range py {
		py[i].Output = runID.ReplaceAllString(py[i].Output, `"run_id": N`)
		gol[i].Output = runID.ReplaceAllString(gol[i].Output, `"run_id": N`)
	}
	same(t, calls, py, gol)
	t.Log(gol[0].Output)
}
