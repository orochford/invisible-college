package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// newNotesDosFix: the notes fixture (reader note 3, with a quote) plus highlight 4, a page note 5 (no quote) and
// highlight 6, whose quote is added to the dossier from a selection in the reader (no highlight id).
func newNotesDosFix(t *testing.T) *dcFix {
	f := newNotesFix(t)
	for _, q := range []string{
		`INSERT INTO annotations(id, document_id, page_idx, quote, note, kind, tags, created_by) VALUES
			(4, 1, 0, 'two small figures in white coveralls', '', 'highlight', '{}', 'you'),
			(5, 1, 0, '', 'check the page numbering', 'note', '{}', 'you'),
			(6, 2, 0, 'Witness: Patrolman L. Zamora', '', 'highlight', '{}', 'you')`,
	} {
		if _, err := f.pool.Exec(context.Background(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return f
}

func TestNotesHighlightToDossier(t *testing.T) {
	f := newNotesDosFix(t)
	ctx := context.Background()

	// the page: a button and a checkbox on each highlight and quoted reader note, none on a note without a quote
	_, page := f.req("GET", "/notes", nil, nil)
	ntHas(t, "notes", page, `data-ann="3"`, `data-ann="4"`, `data-ann="6"`, `data-act="dos"`, `class="npick"`,
		`id="nt-bulkadd"`, "Add selected to dossier", "Select all highlights shown", `id="dxdp"`, "window.dossierPick",
		`data-quote="two small figures in white coveralls"`, `data-meta="The Socorro Landing · p. 12"`)
	ntHasNot(t, "notes", page, `data-ann="5"`, `class="k indos">In`)
	if n := strings.Count(page, `data-act="dos"`); n != 3 {
		t.Errorf("Add to dossier buttons: %d, want 3", n)
	}
	// a page with no highlights has no bulk bar and no picker
	_, none := f.req("GET", "/notes?kind=saved-note", nil, nil)
	ntHasNot(t, "no highlights", none, `id="nt-bulk"`, `id="dxdp"`)

	// one highlight (the Notes button): the same item as the reader's "Dossier" button makes
	one := f.ok("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "passage", "annotation_ids": []any{4}})
	if one["added"] != float64(1) || one["skipped"] != float64(0) || one["label"] != "Socorro, 1964" || one["warning"] != nil {
		t.Fatalf("one: %v", one)
	}
	reader := f.ok("POST", "/dossier/items/add", map[string]any{"new_title": "Compare", "kind": "passage", "annotation_id": 4})["item"].(map[string]any)
	var notesItem map[string]any
	{
		r := f.ok("GET", "/dossier/items/history?id="+ntdNum(one["id"]), nil) // the item exists and its creation is logged
		if h := r["history"].([]any); len(h) != 1 || h[0].(map[string]any)["by"] != "you" {
			t.Errorf("history: %v", r)
		}
		var b []byte
		f.pool.QueryRow(ctx, `SELECT json_build_object('kind', kind, 'title', title, 'body', body, 'document_id', document_id,
			'page_idx', page_idx, 'page_label', page_label, 'annotation_id', annotation_id, 'added_by', added_by)
			FROM dossier_items WHERE id=$1`, one["id"]).Scan(&b)
		json.Unmarshal(b, &notesItem)
	}
	for k, want := range map[string]any{"kind": reader["kind"], "title": reader["title"], "body": reader["body"],
		"document_id": reader["document_id"], "page_idx": reader["page_idx"], "page_label": reader["page_label"],
		"annotation_id": reader["annotation_id"], "added_by": "you"} {
		if notesItem[k] != want {
			t.Errorf("%s: notes %v, reader %v", k, notesItem[k], want)
		}
	}
	if reader["href"] != "/doc/1?p=0" || reader["by_you"] != true || notesItem["kind"] != "passage" {
		t.Errorf("provenance: %v / %v", reader, notesItem)
	}

	// several: those already in the dossier are skipped and the answer says so
	bulk := f.ok("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "passage", "annotation_ids": []any{3, 4, 6},
		"note": "for the timeline"})
	if bulk["added"] != float64(2) || bulk["skipped"] != float64(1) || ntdList(bulk["annotation_ids"]) != "3 6" ||
		ntdList(bulk["skipped_ids"]) != "4" || len(bulk["ids"].([]any)) != 2 {
		t.Fatalf("bulk: %v", bulk)
	}
	if w, _ := bulk["warning"].(string); w != "1 highlight was already in this dossier, so it was skipped." {
		t.Errorf("warning: %q", w)
	}
	var n int
	f.pool.QueryRow(ctx, "SELECT count(*) FROM dossier_items WHERE dossier_slug='socorro-1964' AND kind='passage' AND added_by='you'").Scan(&n)
	if n != 3 {
		t.Errorf("passages in the dossier: %d, want 3", n)
	}
	var note string
	f.pool.QueryRow(ctx, "SELECT note FROM dossier_items WHERE dossier_slug='socorro-1964' AND annotation_id=6").Scan(&note)
	if note != "for the timeline" {
		t.Errorf("note: %q", note)
	}
	md := f.file("socorro-1964.md")
	ntHas(t, "md", md, "_“two small figures in white coveralls”_", "_“a shiny object land near Socorro”_", "_“Witness: Patrolman L. Zamora”_",
		"### Passage: Blue Book case file 8766")
	// all of them already there: refused, nothing written
	code, body := f.req("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "passage", "annotation_ids": []any{3, 4}}, nil)
	if code != http.StatusConflict || !strings.Contains(body, "all 2 highlights are already in “Socorro, 1964”") {
		t.Errorf("all skipped: %d %s", code, body)
	}
	code, body = f.req("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "passage", "annotation_ids": []any{4}}, nil)
	if code != http.StatusConflict || !strings.Contains(body, "that highlight is already in “Socorro, 1964”") {
		t.Errorf("one skipped: %d %s", code, body)
	}
	// the same quote added from a selection in the reader (no highlight id) counts as already there
	f.ok("POST", "/dossier/items/add", map[string]any{"new_title": "Witnesses", "kind": "passage", "document_id": 2, "page": 0,
		"quote": "Witness: Patrolman L. Zamora"})
	if code, body = f.req("POST", "/dossier/items/add", map[string]any{"slug": "witnesses", "kind": "passage", "annotation_ids": []any{6}}, nil); code != http.StatusConflict {
		t.Errorf("same quote, same page: %d %s", code, body)
	}
	// a new dossier, made once for all of them
	nd := f.ok("POST", "/dossier/items/add", map[string]any{"new_title": "Landing details", "kind": "passage", "annotation_ids": []any{3, 4}})
	if nd["created"] != true || nd["slug"] != "landing-details" || nd["added"] != float64(2) {
		t.Fatalf("new dossier: %v", nd)
	}
	ntHas(t, "new md", f.file("landing-details.md"), "# Dossier: Landing details", "_“two small figures in white coveralls”_")

	// the page shows where each highlight is
	_, page = f.req("GET", "/notes", nil, nil)
	ntHas(t, "notes after", page, `In dossiers <a href="/dossier/view/socorro-1964?t=tok" data-slug="socorro-1964">“Socorro, 1964”</a>, `+
		`<a href="/dossier/view/compare?t=tok" data-slug="compare">“Compare”</a> and <a href="/dossier/view/landing-details?t=tok" data-slug="landing-details">“Landing details”</a>`,
		`In dossiers <a href="/dossier/view/socorro-1964?t=tok" data-slug="socorro-1964">“Socorro, 1964”</a> and <a href="/dossier/view/landing-details?t=tok"`)
	ntHas(t, "notes after", page, `In dossiers <a href="/dossier/view/socorro-1964?t=tok" data-slug="socorro-1964">“Socorro, 1964”</a> and <a href="/dossier/view/witnesses?t=tok"`)

	// bad input
	for _, b := range []map[string]any{
		{"slug": "socorro-1964", "kind": "passage", "annotation_ids": []any{}},
		{"slug": "socorro-1964", "kind": "passage", "annotation_ids": []any{"x"}},
		{"slug": "socorro-1964", "kind": "passage", "annotation_ids": []any{999}},
		{"slug": "nope", "kind": "passage", "annotation_ids": []any{3}},
		{"kind": "passage", "annotation_ids": []any{3}},
	} {
		if code, out := f.req("POST", "/dossier/items/add", b, nil); code != 400 {
			t.Errorf("%v: %d %s", b, code, out)
		}
	}
	// the guards: another site's page, no JSON, no token
	add := map[string]any{"slug": "landing-details", "kind": "passage", "annotation_ids": []any{6}}
	if code, _ := f.req("POST", "/dossier/items/add", add, map[string]string{"Origin": "https://evil.example"}); code != 403 {
		t.Errorf("cross-site: %d", code)
	}
	if code, _ := f.req("POST", "/dossier/items/add", add, map[string]string{"Content-Type": "text/plain"}); code != 403 {
		t.Errorf("not JSON: %d", code)
	}
	b, _ := json.Marshal(add)
	req, _ := http.NewRequest("POST", f.ts.URL+"/dossier/items/add", strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", f.ts.URL)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode == 200 {
		t.Errorf("no token: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}
	f.pool.QueryRow(ctx, "SELECT count(*) FROM dossier_items WHERE dossier_slug='landing-details' AND annotation_id=6").Scan(&n)
	if n != 0 {
		t.Error("a refused request added the highlight")
	}
}

func ntdNum(v any) string { b, _ := json.Marshal(v); return string(b) }

func ntdList(v any) string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, ntdNum(x))
	}
	return strings.Join(out, " ")
}
