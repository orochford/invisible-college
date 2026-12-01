package web

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"dixie/internal/dossierchat"
)

func ntHas(t *testing.T, what, body string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(body, w) {
			t.Errorf("%s: missing %q", what, w)
		}
	}
}

func ntHasNot(t *testing.T, what, body string, nots ...string) {
	t.Helper()
	for _, w := range nots {
		if strings.Contains(body, w) {
			t.Errorf("%s: should not have %q", what, w)
		}
	}
}

// newNotesFix is the chat fixture plus a news item, a highlight and an extracted sighting.
func newNotesFix(t *testing.T) *dcFix {
	f := newDcFix(t, true)
	ctx := context.Background()
	for _, q := range []string{
		"INSERT INTO rss_feeds(id, url, title) VALUES (1, 'https://news.example/feed', 'UFO Desk')",
		`INSERT INTO rss_items(id, feed_id, guid, title, link, published, summary) VALUES (7, 1, 'g7', 'Lights over Socorro again',
			'https://news.example/socorro', '2026-11-20 10:00+00', '<p>Residents saw <b>three lights</b> on Friday.</p>')`,
		`INSERT INTO annotations(id, document_id, page_idx, quote, note, kind, tags, created_by) VALUES
			(3, 1, 0, 'a shiny object land near Socorro', 'key claim #landing', 'note', '{landing}', 'you')`,
		"INSERT INTO collections(id, name, slug) VALUES (5, 'Blue Book', 'blue-book')",
		"UPDATE documents SET collection_id=5 WHERE id=2",
		`INSERT INTO sightings(id, document_id, page_idx, date, year, location, country, lat, lon, geo_precision, summary, quote, quote_located)
			VALUES (40, 2, 0, '1964-04-24', 1964, 'Socorro, New Mexico', 'USA', 34.06, -106.89, 'place', 'A police officer saw an object land.',
			'Socorro', true)`,
		"SELECT setval('sightings_id_seq', 100)", "SELECT setval('annotations_id_seq', 100)",
	} {
		if _, err := f.pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return f
}

func TestDossierAddPaths(t *testing.T) {
	f := newNotesFix(t)
	ctx := context.Background()
	add := func(body map[string]any) map[string]any {
		t.Helper()
		body["slug"] = "socorro-1964"
		return f.ok("POST", "/dossier/items/add", body)
	}
	// a news item: title, source, date, link, the summary as text
	r := add(map[string]any{"kind": "news", "news_item_id": 7, "note": "same place #followup"})
	news := r["item"].(map[string]any)
	if news["title"] != "Lights over Socorro again" || news["source"] != "UFO Desk" || news["date"] != "2026-11-20" ||
		news["url"] != "https://news.example/socorro" || news["body"] != "Residents saw three lights on Friday." ||
		news["added_by"] != "you" || news["by_you"] != true {
		t.Fatalf("news item: %v", news)
	}
	if tags := fmt.Sprint(news["tags"]); tags != "[followup]" {
		t.Errorf("news tags from the note: %s", tags)
	}
	// a reader highlight, and a passage by document, page and quote (linked back to the page)
	pa := add(map[string]any{"kind": "passage", "annotation_id": 3})["item"].(map[string]any)
	if pa["body"] != "a shiny object land near Socorro" || pa["page_label"] != "12" || pa["href"] != "/doc/1?p=0" || pa["quote_found"] != true {
		t.Fatalf("passage from a highlight: %v", pa)
	}
	pb := add(map[string]any{"kind": "passage", "document_id": 1, "page": 0, "quote": "two small figures in white coveralls"})["item"].(map[string]any)
	if pb["title"] != "The Socorro Landing" || pb["quote_found"] != true {
		t.Fatalf("passage: %v", pb)
	}
	pc := add(map[string]any{"kind": "passage", "document_id": 1, "quote": "words that are not there"})["item"].(map[string]any)
	if pc["quote_found"] != false {
		t.Errorf("a quote not on the page is flagged: %v", pc)
	}
	// an extracted sighting
	sg := add(map[string]any{"kind": "sighting", "sighting_id": 40})["item"].(map[string]any)
	if sg["title"] != "1964-04-24 · Socorro, New Mexico, USA" || sg["manual"] != nil || sg["href"] != "/atlas?s=40" {
		t.Fatalf("sighting: %v", sg)
	}
	// a chat answer: the existing route still works, and the chat page carries the shared picker
	ch := f.ok("POST", "/dossier/chats/add", map[string]any{"message_id": 3, "slug": "socorro-1964"})
	if ids := ch["ids"].([]any); len(ids) != 1 {
		t.Fatalf("chat add: %v", ch)
	}
	// a note, a link, a file (a document already in the library)
	nt := add(map[string]any{"kind": "note", "title": "To check", "text": "Ask the county archive. #archive #followup"})["item"].(map[string]any)
	if fmt.Sprint(nt["tags"]) != "[archive followup]" {
		t.Errorf("note tags: %v", nt["tags"])
	}
	lk := add(map[string]any{"kind": "link", "url": "https://www.nicap.org/socorro.htm", "text": "A good summary"})["item"].(map[string]any)
	if lk["title"] != "nicap.org" || lk["source"] != "nicap.org" {
		t.Errorf("link: %v", lk)
	}
	fl := add(map[string]any{"kind": "file", "document_id": 2})["item"].(map[string]any)
	if fl["title"] != "Blue Book case file 8766" || fl["href"] != "/doc/2" {
		t.Errorf("file: %v", fl)
	}
	// a sighting entered by hand
	ms := add(map[string]any{"kind": "manual_sighting", "date": "1964-04", "time": "17:45", "place": "Socorro, New Mexico",
		"lat": "34.05", "lon": "-106.9", "description": "A second witness saw a flame in the gully.", "witnesses": "Two tourists",
		"source": "Interview notes, 1965", "confidence": "medium"})["item"].(map[string]any)
	man := ms["manual"].(map[string]any)
	if man["date_precision"] != "month" || man["geo_source"] != "researcher" || man["added_by"] != "you" || ms["kind"] != "sighting" {
		t.Fatalf("manual sighting: %v", ms)
	}
	sid := int64(man["sighting_id"].(float64))
	var origin, coll string
	var docSrc string
	if err := f.pool.QueryRow(ctx, `SELECT s.origin, c.slug, d.source FROM sightings s JOIN documents d ON d.id=s.document_id
		JOIN collections c ON c.id=d.collection_id WHERE s.id=$1`, sid).Scan(&origin, &coll, &docSrc); err != nil {
		t.Fatal(err)
	}
	if origin != "manual" || coll != "researcher" || docSrc != dossierchat.ManualSource {
		t.Errorf("manual row: %s %s %s", origin, coll, docSrc)
	}
	// bad input is a 400
	for _, b := range []map[string]any{{"kind": "note", "text": " "}, {"kind": "news", "news_item_id": 999},
		{"kind": "link", "url": "javascript:alert(1)"}, {"kind": "manual_sighting", "description": "x", "source": ""},
		{"kind": "manual_sighting", "description": "x", "source": "y", "date": "1964", "lat": "95", "lon": "1"},
		{"kind": "what"}, {"kind": "note", "text": "x", "slug": "nope"}} {
		if _, ok := b["slug"]; !ok {
			b["slug"] = "socorro-1964"
		}
		if code, out := f.req("POST", "/dossier/items/add", b, nil); code != 400 {
			t.Errorf("%v: %d %s", b, code, out)
		}
	}
	// without the page's origin: refused
	if code, _ := f.req("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "note", "text": "x"},
		map[string]string{"Origin": "https://evil.example"}); code != 403 {
		t.Errorf("cross-site add: %d", code)
	}
	// a new dossier from a news item
	nd := f.ok("POST", "/dossier/items/add", map[string]any{"new_title": "Lights 2026", "kind": "news", "news_item_id": 7})
	if nd["created"] != true || nd["slug"] != "lights-2026" {
		t.Fatalf("new dossier: %v", nd)
	}
	ntHas(t, "new dossier md", f.file("lights-2026.md"), "# Dossier: Lights 2026", "## Notes and additions", "### News item: Lights over Socorro again")

	// the dossier's files: the generated part, the additions, then the chat answers
	md := f.file("socorro-1964.md")
	ntHas(t, "md", md, dcBase, "## Notes and additions", "### News item: Lights over Socorro again", "added by you",
		"### Passage: The Socorro Landing", "_“a shiny object land near Socorro”_", "### Sighting entered by hand: 1964-04 · Socorro, New Mexico",
		"- **Source:** Interview notes, 1965", "### Note: To check", "**Tags:** archive, followup", "## From research chats")
	if strings.Index(md, "## Notes and additions") > strings.Index(md, "## From research chats") {
		t.Error("the additions come before the chat answers")
	}
	if got := dossierchat.Base(md); got != dcBase {
		t.Errorf("Base: %q", got)
	}
	var js map[string]any
	json.Unmarshal([]byte(f.file("socorro-1964.json")), &js)
	if items, _ := js["items"].([]any); len(items) != 9 {
		t.Errorf(".json items: %d", len(items))
	}
	// the view: the section, the Add menu, who added what
	_, view := f.req("GET", "/dossier/view/socorro-1964", nil, nil)
	ntHas(t, "view", view, `id="items"`, "Notes and additions", `id="dxi-add"`, `data-add="note"`, `data-add="sighting"`, `data-add="link"`,
		"added by you", "Sighting entered by hand", ">extracted<", `id="dxi-sighting"`, "From research chats", `href="/notes?dossier=socorro-1964`)
	_, idx := f.req("GET", "/dossier", nil, nil)
	ntHas(t, "index", idx, "9 added</a>")
	// the pages with "Add to dossier" carry the shared picker
	for _, p := range []string{"/news", "/chat", "/doc/1", "/review", "/atlas"} {
		_, body := f.req("GET", p, nil, nil)
		ntHas(t, p, body, `id="dxdp"`, "window.dossierPick")
	}
	_, chat := f.req("GET", "/chat", nil, nil)
	ntHasNot(t, "chat", chat, `id="dpick"`)
}

func TestDossierItemEditRemove(t *testing.T) {
	f := newNotesFix(t)
	ctx := context.Background()
	note := f.ok("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "note", "text": "First thought #a"})["item"].(map[string]any)
	id := note["id"]
	ed := f.ok("POST", "/dossier/items/edit", map[string]any{"id": id, "text": "Second thought #b", "title": "Idea"})["item"].(map[string]any)
	if ed["body"] != "Second thought #b" || fmt.Sprint(ed["tags"]) != "[b]" || ed["updated_by"] != "you" || ed["updated_at"] == nil || ed["title"] != "Idea" {
		t.Fatalf("edited: %v", ed)
	}
	ntHas(t, "md after edit", f.file("socorro-1964.md"), "Second thought #b", "edited ")
	if code, _ := f.req("POST", "/dossier/items/edit", map[string]any{"id": id, "text": ""}, nil); code != 400 {
		t.Errorf("an empty note: %d", code)
	}
	// an extracted sighting can't be edited as a manual one; its note can be
	sg := f.ok("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "sighting", "sighting_id": 40})["item"].(map[string]any)
	if code, _ := f.req("POST", "/dossier/items/edit", map[string]any{"id": sg["id"], "sighting": map[string]any{"description": "x"}}, nil); code != 400 {
		t.Errorf("editing an extracted sighting: %d", code)
	}
	f.ok("POST", "/dossier/items/edit", map[string]any{"id": sg["id"], "note": "Compare with the 1967 case"})
	// a manual sighting: edit its fields, then remove it (the row goes too)
	ms := f.ok("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "manual_sighting", "date": "1964-04-24",
		"place": "Socorro", "description": "Flame seen.", "source": "Letter"})["item"].(map[string]any)
	sid := int64(ms["manual"].(map[string]any)["sighting_id"].(float64))
	me := f.ok("POST", "/dossier/items/edit", map[string]any{"id": ms["id"], "sighting": map[string]any{"date": "1964", "place": "Socorro, NM",
		"description": "A flame and a roar.", "source": "Letter of 1965", "confidence": "low", "lat": "34", "lon": "-106.9"}})["item"].(map[string]any)
	m := me["manual"].(map[string]any)
	if m["date"] != "1964" || m["date_precision"] != "year" || m["description"] != "A flame and a roar." || m["updated_by"] != "you" ||
		me["body"] != "A flame and a roar." || me["title"] != "1964 · Socorro, NM" {
		t.Fatalf("manual edit: %v", me)
	}
	var year int
	f.pool.QueryRow(ctx, "SELECT year FROM sightings WHERE id=$1", sid).Scan(&year)
	if year != 1964 {
		t.Errorf("year: %d", year)
	}
	hist := f.ok("GET", fmt.Sprintf("/dossier/items/history?id=%v", ms["id"]), nil)["history"].([]any)
	var acts []string
	for _, h := range hist {
		e := h.(map[string]any)
		acts = append(acts, e["action"].(string)+"/"+e["by"].(string))
	}
	if strings.Join(acts, " ") != "created/you created/you updated/you" { // the sighting and its item created, the sighting updated
		t.Errorf("history: %v", acts)
	}
	f.ok("POST", "/dossier/items/remove", map[string]any{"id": ms["id"]})
	var n int
	f.pool.QueryRow(ctx, "SELECT count(*) FROM sightings WHERE id=$1", sid).Scan(&n)
	if n != 0 {
		t.Error("removing the item removes the sighting entered by hand")
	}
	f.pool.QueryRow(ctx, "SELECT count(*) FROM manual_edits WHERE action='removed'").Scan(&n)
	if n != 2 {
		t.Errorf("removals logged: %d", n)
	}
	// removing an extracted sighting's item leaves the sighting
	f.ok("POST", "/dossier/items/remove", map[string]any{"id": sg["id"]})
	f.pool.QueryRow(ctx, "SELECT count(*) FROM sightings WHERE id=40").Scan(&n)
	if n != 1 {
		t.Error("an extracted sighting stays")
	}
	if code, _ := f.req("POST", "/dossier/items/remove", map[string]any{"id": 9999}, nil); code != 404 {
		t.Errorf("no such item: %d", code)
	}
	md := f.file("socorro-1964.md")
	ntHasNot(t, "md after removals", md, "A flame and a roar.")
}

func TestManualSightingsEverywhere(t *testing.T) {
	f := newNotesFix(t)
	ctx := context.Background()
	ms := f.ok("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "manual_sighting", "date": "1964-04-25",
		"place": "Socorro, New Mexico", "country": "USA", "lat": "34.1", "lon": "-106.8", "description": "Orange light over the mesa.",
		"source": "https://example.org/witness"})["item"].(map[string]any)
	sid := int64(ms["manual"].(map[string]any)["sighting_id"].(float64))
	// the Atlas: on the map and in the list, flagged manual; its case card says so
	_, atlas := f.req("GET", "/atlas", nil, nil)
	ntHas(t, "atlas", atlas, "entered by hand")
	_, cs := f.req("GET", fmt.Sprintf("/atlas/api/case/%d", sid), nil, nil)
	ntHas(t, "atlas case", cs, `"manual":true`, `Orange light over the mesa.`)
	_, list := f.req("GET", "/atlas/api/list", nil, nil)
	ntHas(t, "atlas list", list, fmt.Sprintf(`"id":%d`, sid), `"manual":true`)
	// several reports to a dossier at once (the Atlas's selection)
	added := f.ok("POST", "/atlas/api/dossier-add", map[string]any{"slug": "socorro-1964", "sighting_ids": []any{40, sid}})
	if added["added"] != float64(2) || added["slug"] != "socorro-1964" {
		t.Errorf("atlas dossier-add: %v", added)
	}
	// Trends counts it (no error on the manual rows)
	for _, p := range []string{"/trends", "/trends/data"} {
		if code, body := f.req("GET", p, nil, nil); code != 200 {
			t.Errorf("%s: %d %s", p, code, cutRunes(body, 300))
		}
	}
	// Review: the row says where it comes from
	r := f.ok("GET", fmt.Sprintf("/review/s/%d", sid), nil)
	if r["origin"] != "manual" || r["collection"] != "Researcher" {
		t.Errorf("review: %v %v", r["origin"], r["collection"])
	}
	// the researcher's document lists it
	var text string
	f.pool.QueryRow(ctx, "SELECT p.text FROM doc_pages p JOIN documents d ON d.id=p.document_id WHERE d.source=$1", dossierchat.ManualSource).Scan(&text)
	ntHas(t, "researcher page", text, fmt.Sprintf("Sighting %d, entered by hand (added by you", sid), "Orange light over the mesa.")
	// offline geocoding: coordinates in the text, then the places already looked up
	g := f.ok("GET", "/dossier/items/geocode?place="+strings.ReplaceAll("34°03'N 106°53'W", " ", "%20"), nil)
	if g["found"] != true || g["precision"] != "coordinates" {
		t.Errorf("geocode from text: %v", g)
	}
	f.pool.Exec(ctx, "INSERT INTO geocache(query, lat, lon, label, precision, source) VALUES ('socorro, new mexico', 34.06, -106.89, 'Socorro, NM, USA', 'place', 'nominatim')")
	g = f.ok("GET", "/dossier/items/geocode?place=Socorro,%20New%20Mexico", nil)
	if g["found"] != true || g["source"] != "nominatim (cached)" {
		t.Errorf("geocode from the cache: %v", g)
	}
	if g = f.ok("GET", "/dossier/items/geocode?place=Nowhere%20Town", nil); g["found"] != false {
		t.Errorf("not found: %v", g)
	}
	// a manual sighting with a known place and no coordinates is placed from the cache
	m2 := f.ok("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "manual_sighting", "date": "1964",
		"place": "Socorro, New Mexico", "description": "Another light.", "source": "Diary"})["item"].(map[string]any)["manual"].(map[string]any)
	if m2["lat"] == nil || m2["geo_precision"] != "place" {
		t.Errorf("placed from the cache: %v", m2)
	}
}

func TestNotesPage(t *testing.T) {
	f := newNotesFix(t)
	ctx := context.Background()
	f.pool.Exec(ctx, `INSERT INTO documents(id, title, source, kind, tags, created_by) VALUES (20, 'Archive visit', 'note://Archive visit', 'note', '{archive}', 'Dixie')`)
	f.pool.Exec(ctx, `INSERT INTO doc_pages(document_id, idx, label, text) VALUES (20, 0, '1', 'The county archive has the 1964 police log.')`)
	f.ok("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "note", "text": "Call the archive #archive"})
	f.ok("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "news", "news_item_id": 7})
	f.ok("POST", "/dossier/items/add", map[string]any{"slug": "socorro-1964", "kind": "manual_sighting", "date": "1964-04-24",
		"place": "Socorro", "description": "A blue flame, seen from the highway.", "source": "Phone call", "witnesses": "a driver"})
	f.ok("POST", "/dossier/chats/add", map[string]any{"message_id": 3, "slug": "socorro-1964"})
	// a standalone manual sighting (an agent's, no dossier)
	m := &dossierchat.Manual{Date: "1965", Place: "Magdalena", Description: "Lights on the ridge.", Citation: "Newspaper clipping"}
	if err := dossierchat.CreateManual(ctx, f.pool, m, "", "Curator"); err != nil {
		t.Fatal(err)
	}
	_, page := f.req("GET", "/notes", nil, nil)
	ntHas(t, "notes", page, "Research notes", "Reader note", "key claim #landing", "Saved note (save_note)", "The county archive has the 1964 police log.",
		"Dossier note", "Call the archive #archive", "News item in a dossier", "Lights over Socorro again", "Sighting entered by hand",
		"A blue flame, seen from the highway.", "Lights on the ridge.", "by Curator · agent", "Chat answer in a dossier", "by you",
		`href="/doc/1?p=0&amp;t=tok"`, `href="/dossier/view/socorro-1964?t=tok#item-`, `href="/atlas?s=`, "dossier “Socorro, 1964”",
		`data-slug="notes"`, "Export Markdown", "/notes/sightings.csv")
	// newest first: the agent's sighting (made last) before the dossier note (made first)
	if strings.Index(page, "Lights on the ridge.") > strings.Index(page, "Call the archive") {
		t.Error("newest first")
	}
	// filters
	_, byTag := f.req("GET", "/notes?tag=archive", nil, nil)
	ntHas(t, "tag", byTag, "Call the archive", "The county archive has")
	ntHasNot(t, "tag", byTag, "Lights over Socorro again", "key claim")
	_, byKind := f.req("GET", "/notes?kind=manual-sighting", nil, nil)
	ntHas(t, "kind", byKind, "A blue flame", "Lights on the ridge.")
	ntHasNot(t, "kind", byKind, "Call the archive")
	_, byDoc := f.req("GET", "/notes?doc=1", nil, nil)
	ntHas(t, "doc", byDoc, "key claim")
	ntHasNot(t, "doc", byDoc, "Call the archive")
	_, byDos := f.req("GET", "/notes?dossier=socorro-1964", nil, nil)
	ntHas(t, "dossier", byDos, "Call the archive", "A blue flame")
	ntHasNot(t, "dossier", byDos, "Lights on the ridge.", "key claim")
	_, q := f.req("GET", "/notes?q=blue%20highway", nil, nil)
	ntHas(t, "search", q, "A blue flame")
	ntHasNot(t, "search", q, "Call the archive")
	_, agents := f.req("GET", "/notes?by=agents", nil, nil)
	ntHas(t, "agents", agents, "Lights on the ridge.", "The county archive")
	ntHasNot(t, "agents", agents, "Call the archive")
	// export: Markdown with the filters, CSV of the manual sightings
	code, md := f.req("GET", "/notes/export.md?kind=dossier-note", nil, nil)
	if code != 200 || !strings.HasPrefix(md, "# Research notes — Test") {
		t.Fatalf("export: %d %s", code, md)
	}
	ntHas(t, "export", md, "filtered by kind dossier-note", "## Dossier note", "Call the archive #archive", "by you", "Tags: #archive")
	ntHasNot(t, "export", md, "Lights over Socorro")
	code, c := f.req("GET", "/notes/sightings.csv", nil, nil)
	recs, err := csv.NewReader(strings.NewReader(c)).ReadAll()
	if code != 200 || err != nil || len(recs) != 3 || recs[0][0] != "sighting_id" || recs[1][1] != "manual" {
		t.Fatalf("csv: %d %v %v", code, err, recs)
	}
	if recs[1][10] != "Lights on the ridge." || recs[1][17] != "Curator" || recs[2][11] != "a driver" || recs[2][16] != "socorro-1964" {
		t.Errorf("csv rows: %v", recs[1:])
	}
}
