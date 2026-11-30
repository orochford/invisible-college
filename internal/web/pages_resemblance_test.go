package web

import (
	"context"
	"strings"
	"testing"
)

func TestResemblancePages(t *testing.T) {
	ctx := context.Background()
	pool, _, get := anTestServer(t)
	if code, body := get("/resemblance"); code != 200 || !strings.Contains(body, "Not built yet") {
		t.Fatalf("empty resemblance page: %d", code)
	}
	for _, q := range []string{
		`INSERT INTO resemblance_runs(created_at, model_version, params, metrics, importances, n_train, seconds) VALUES
			('2026-11-15 20:36:59+00', 'lr-1',
			 '{"model": "logistic regression", "cv": "5-fold", "features": "words", "min_class": 25, "merged_into_other": [],
			   "mislabel_rule": "p < 0.15", "sizes": {"GEIPAN": {"hoax": 10, "balloon / lantern": 574}, "Books": {"unexplained": 9}}}',
			 '{"grouped_cv": {"all": {"n": 12574, "accuracy": 0.798, "macro_f1": 0.285, "auc_explained_vs_unexplained": 0.943},
			   "by_source": {"GEIPAN": {"n": 2121, "accuracy": 0.461}}},
			   "leave_one_source_out": {"GEIPAN": {"n": 2121, "accuracy": 0.048, "auc_explained_vs_unexplained": 0.61}},
			   "calibration": [{"n": 16, "observed": 0.5, "predicted": 0.25}]}',
			 '{"hoax": [{"label": "word \"hoax\"", "weight": 1.234}], "balloon / lantern": [{"label": "word \"balloon\"", "weight": -0.5}]}',
			 12574, 92.1)`,
		`INSERT INTO resemblance_scores(sighting_id, kind, run_id, family, p, stated, model_version, top_features, neighbours) VALUES
			(1, 'resembles', 1, 'balloon / lantern', 0.82, 'unresolved', 'lr-1', '[{"label": "word \"orange\""}]',
			 '[{"id": 2, "date": "1954", "place": "Paris", "family": "balloon / lantern", "explanation": "weather balloon", "summary": "A glowing ball", "coll": "UFO books", "similarity": 0.4}]'),
			(3, 'resembles', 1, 'hoax', 0.3, NULL, 'lr-1', '[]', '[]'),
			(2, 'mislabel', 1, 'star / planet / moon', 0.6, 'resolved', 'lr-1', '[]', '[]')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	code, body := get("/resemblance")
	if code != 200 {
		t.Fatalf("/resemblance: %d", code)
	}
	mustContain(t, "index", body, "<title>Resembles explained · Test</title>", "run 1, 15 Nov 2026", "0.943",
		"GEIPAN AUC 0.61", "GEIPAN (trained on the other sources)", "<span class='k'>+1.23</span>", "<span class='k'>-0.50</span>",
		`<text x="172.0" y="214"`, "predicted 0.25, observed 0.50, 16 reports", `joined "other": none.`, "2026-11-15 20:36",
		"reports in 92 s", "<td>hoax</td><td class='n'>0</td><td class='n'>10</td>",
		`data-help="resemblance"`, "No language model is involved.", "not a report family", "How well it tells them apart",
		"0.5 is a coin toss", "By type of explanation")
	noJargon(t, "resemblance intro", body)
	if strings.Index(body, "<td>balloon / lantern</td><td class='n'><a") > strings.Index(body, "<td>hoax</td><td class='n'><a") {
		t.Error("families with more strong resemblances first")
	}
	_, body = get("/resemblance/list/resembles")
	mustContain(t, "list", body, "2 report(s); showing 1–2", "Orange lights in formation", "pushed by: word &quot;orange&quot;",
		"<i>weather balloon</i>", "similarity 0.40", "stated: <b>unresolved</b>", "class='hi' style='width:82%'", "review</a>")
	_, body = get("/resemblance/list/resembles?fam=hoax")
	mustContain(t, "family filter", body, "1 report(s) in hoax", "<option value='hoax' selected>")
	_, body = get("/resemblance/list/mislabel")
	mustContain(t, "mislabel", body, "Explained reports that look unlike their stated explanation", "(weather balloon)")
	if code, body := get("/resemblance/list/other"); code != 404 || body != "no such list" {
		t.Errorf("unknown list: %d %q", code, body)
	}
}
