package web

// Phase 3 of the creatures module's pages (internal/creatures, docs/cryptozoology.md):
//   - the physical evidence register: GET /evidence (the list, with filters), /evidence/new and /evidence/<id>/edit
//     (the forms), /evidence/<id> (one item: its chain of custody, tests, documents and reports); POST /evidence
//     (add), /evidence/<id> (save), /evidence/<id>/{custody,test,source,report} (add a part),
//     /evidence/<id>/remove and /evidence/<id>/delete. Every POST goes through postGuard (the token and this site's
//     own page);
//   - the extinct-and-rediscovered species reference: GET /creatures/rediscoveries;
//   - on each creature page: its evidence, its traditions, how the story travelled (the claim-lineage engine,
//     clijobs.CreatureStory, through creatures.StoryBuilder), comparable cases, and the report tier of each linked report (POST
//     /creatures/<id>/tier).

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"dixie/internal/creatures"
	"dixie/webassets"
)

var evStatusPill = map[string]string{"unexamined": "muted", "inconclusive": "warn", "misidentified": "ok", "hoax": "bad",
	"unknown after examination": "h3"}

var rdKindPill = map[string]string{"rediscovered": "ok", "rediscovered, since lost": "warn", "rediscovery claimed": "muted",
	"new to Western science": "h4", "not rediscovered": "bad"}

var tierPill = map[string]string{"tradition": "h4", "historical account": "h3", "modern sighting": "ok"}

func (s *Server) registerEvidence() {
	s.Handle("/evidence", http.HandlerFunc(s.evidenceIndex))
	s.Handle("/evidence/", http.HandlerFunc(s.evidenceOne))
}

func (s *Server) evShell(w http.ResponseWriter, r *http.Request, title, body string) {
	s.anPyShell(w, r, title, "Evidence", "evidence", webassets.Get("flaps.css")+webassets.Get("creatures.css")+
		webassets.Get("evidence.css"), body)
}

func evStatus(st string) string {
	return `<span class="pill ` + evStatusPill[st] + `" title="` + H(creatures.EvidenceStatusHelp[st]) + `">` + H(st) + `</span>`
}

func tierHTML(tier string) string {
	if tier == "" {
		return `<span class="pill muted tier" title="no tier set yet">not graded</span>`
	}
	return `<span class="pill tier ` + tierPill[tier] + `" title="` + H(creatures.TierHelp[tier]) + `">` + H(tier) + `</span>`
}

func optS(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ---------------------------------------------------------------- the register

func (s *Server) evidenceIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		e, err := evFormItem(r)
		if err == nil {
			err = creatures.InsertEvidence(r.Context(), s.Pool, &e)
		}
		if err != nil {
			redirect(w, r, "/evidence/new", "!"+err.Error())
			return
		}
		redirect(w, r, fmt.Sprintf("/evidence/%d", e.ID), "item added")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	ctx, qp := r.Context(), r.URL.Query()
	t := qp.Get("t")
	f := creatures.EvidenceFilter{Q: anCut(strings.TrimSpace(qp.Get("q")), 100)}
	for _, k := range creatures.EvidenceKinds {
		if qp.Get("kind") == k {
			f.Kind = k
		}
	}
	for _, st := range creatures.EvidenceStatuses {
		if qp.Get("status") == st {
			f.Status = st
		}
	}
	f.CreatureID, _ = strconv.ParseInt(qp.Get("creature"), 10, 32)
	all, err := creatures.ListEvidence(ctx, s.Pool, creatures.EvidenceFilter{})
	if err != nil {
		anServerErr(w, err)
		return
	}
	shown, err := creatures.ListEvidence(ctx, s.Pool, f)
	if err != nil {
		anServerErr(w, err)
		return
	}
	reg, err := creatures.List(ctx, s.Pool, creatures.Filter{})
	if err != nil {
		anServerErr(w, err)
		return
	}
	s.evShell(w, r, "Evidence", flashHTML(r)+evIndexHTML(t, all, shown, reg, f))
}

func evIndexHTML(t string, all, shown []creatures.EvidenceItem, reg []creatures.Creature, f creatures.EvidenceFilter) string {
	cid := ""
	if f.CreatureID != 0 {
		cid = strconv.FormatInt(f.CreatureID, 10)
	}
	q := func(kv ...string) string {
		base := map[string]string{"q": f.Q, "kind": f.Kind, "status": f.Status, "creature": cid}
		for i := 0; i+1 < len(kv); i += 2 {
			base[kv[i]] = kv[i+1]
		}
		return Q(t, "/evidence", "q", base["q"], "kind", base["kind"], "status", base["status"], "creature", base["creature"])
	}
	var b strings.Builder
	b.WriteString(`<div class="phead"><div><h1>Physical evidence</h1><p>Tracks and casts, hair, DNA samples, scat, ` +
		`photographs, film, recordings, specimens and remains: where each came from, who holds it now, how it passed ` +
		`from hand to hand, and what examination found.</p></div><span class="filters"><a class="btn" href="` +
		H(Q(t, "/evidence/new", "creature", cid)) + `">Add an item</a></span></div>`)
	if len(all) == 0 {
		b.WriteString(`<div class="card"><b>The register is empty.</b> Add an item with the button above, or ask the ` +
			`curator to record one with <code>evidence_add</code> (it asks for your approval). Record only what a source ` +
			`says, and attach the library page that says it.</div>`)
		return b.String()
	}
	byStatus := map[string]int{}
	for _, e := range all {
		byStatus[e.Status]++
	}
	b.WriteString(`<div class="statgrid">`)
	b.WriteString(flapStat("Items", strconv.Itoa(len(all)), "", "in the register", q("status", ""), f.Status == ""))
	for _, st := range creatures.EvidenceStatuses {
		if byStatus[st] == 0 {
			continue
		}
		b.WriteString(flapStat(creatures.Label(st), strconv.Itoa(byStatus[st]), "", creatures.EvidenceStatusHelp[st],
			q("status", st), f.Status == st))
	}
	b.WriteString(`</div>`)
	opt := func(name, cur string, vals []string, label func(string) string, any string) string {
		o := `<select name="` + name + `" aria-label="` + H(any) + `" title="` + H(map[string]string{"kind": "Show only this kind of evidence",
			"status": "Show only items with this status", "creature": "Show only evidence for this creature"}[name]) + `"><option value="">` + H(any) + `</option>`
		for _, v := range vals {
			o += `<option value="` + H(v) + `"` + selected(cur, v) + `>` + H(label(v)) + `</option>`
		}
		return o + `</select>`
	}
	var cids, cnames []string
	names := map[string]string{}
	for _, c := range reg {
		id := strconv.FormatInt(c.ID, 10)
		cids, cnames = append(cids, id), append(cnames, c.Name)
		names[id] = c.Name
	}
	_ = cnames
	b.WriteString(`<form class="filters" method="get" action="/evidence"><input type="hidden" name="t" value="` + H(t) + `">` +
		`<input type="search" name="q" value="` + H(f.Q) + `" placeholder="Words: Bluff Creek, cast, Smithsonian" aria-label="Search the register">` +
		opt("kind", f.Kind, creatures.EvidenceKinds, func(k string) string { return creatures.EvidenceKindLabel[k] }, "Any kind") +
		opt("status", f.Status, creatures.EvidenceStatuses, creatures.Label, "Any status") +
		opt("creature", cid, cids, func(id string) string { return names[id] }, "Any creature") +
		`<button class="btn" title="Show the items that match the search and filters">Show</button></form>`)
	var rows strings.Builder
	for i := range shown {
		e := &shown[i]
		when := H(optS(e.CollectedOn))
		if e.CollectedUncertain {
			when += ` <span class="pill muted">uncertain</span>`
		}
		cr := ""
		if e.CreatureID != nil {
			cr = `<a href="` + H(Q(t, fmt.Sprintf("/creatures/%d", *e.CreatureID))) + `">` + H(e.CreatureName) + `</a>`
		}
		ident := ""
		if e.IdentifiedAs != nil {
			ident = `<span class="sub">as ` + H(*e.IdentifiedAs) + `</span>`
		}
		fmt.Fprintf(&rows, `<tr><td><a href="%s"><b>%s</b></a><span class="sub">%s</span><span class="sub sm-only">%s · %s</span></td>`+
			`<td class="sm-hide">%s</td><td class="sm-hide n">%s</td><td class="sm-hide">%s<span class="sub">%s</span></td>`+
			`<td class="sm-hide">%s</td><td>%s%s</td><td class="n sm-hide">%d · %d · %d</td></tr>`,
			H(Q(t, fmt.Sprintf("/evidence/%d", e.ID))), H(e.Title), H(creatures.EvidenceKindLabel[e.Kind]), H(e.CreatureName),
			H(optS(e.CollectedOn)), cr, when, H(optS(e.Place)), H(anJoinNonEmpty(" · ", optS(e.CollectedBy))),
			H(optS(e.HeldBy)), evStatus(e.Status), ident, e.Custody, e.Tests, e.Sources)
	}
	tbody := rows.String()
	if tbody == "" {
		tbody = `<tr><td colspan="7" class="k">No item matches.</td></tr>`
	}
	b.WriteString(`<div class="tblwrap"><table class="tbl"><thead><tr><th>Item</th><th class="sm-hide">Creature</th>` +
		`<th class="sm-hide n">Collected</th><th class="sm-hide">Where · by whom</th><th class="sm-hide">Held by now</th>` +
		`<th>Status</th><th class="n sm-hide" title="custody steps · tests · documents">Custody · tests · docs</th>` +
		`</tr></thead><tbody>` + tbody + `</tbody></table></div>`)
	fmt.Fprintf(&b, `<p class="k" style="margin:-8px 0 0">%d of %d items.</p>`, len(shown), len(all))
	var help []string
	for _, st := range creatures.EvidenceStatuses {
		help = append(help, "<b>"+H(st)+"</b>: "+H(creatures.EvidenceStatusHelp[st]))
	}
	b.WriteString(`<details class="how card"><summary title="Show or hide how the register works">How this works</summary><p>Each item has a chain of custody ` +
		`(who collected it, each hand-over, samples taken, where it is now) and its examinations (lab, method, date, ` +
		`result, report). A library document and page can back every step. An item with a recorded chain of custody ` +
		`and a test with a report is <b>tier 1</b> in the curator's evidence tiers: a primary record.</p><p>Status: ` +
		strings.Join(help, "; ") + `.</p></details>`)
	return b.String()
}

// ---------------------------------------------------------------- one item and its forms

func (s *Server) evidenceOne(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/evidence/"), "/")
	parts := strings.Split(rest, "/")
	ctx := r.Context()
	if rest == "new" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			s.notServed(w, r)
			return
		}
		e := creatures.EvidenceItem{Kind: "footprint", Status: "unexamined"}
		if id, err := strconv.ParseInt(r.URL.Query().Get("creature"), 10, 32); err == nil {
			e.CreatureID = &id
		}
		s.evForm(w, r, &e)
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 32)
	if err != nil || len(parts) > 2 {
		anPlain(w, http.StatusNotFound, "no such evidence item")
		return
	}
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}
	d, err := creatures.GetEvidence(ctx, s.Pool, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if d == nil {
		anPlain(w, http.StatusNotFound, "no such evidence item")
		return
	}
	if r.Method == http.MethodPost {
		if !postGuard(s, w, r) {
			return
		}
		s.evPost(w, r, d, action)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	switch action {
	case "edit":
		s.evForm(w, r, &d.EvidenceItem)
	case "":
		docs, err := s.evDocList(ctx)
		if err != nil {
			anServerErr(w, err)
			return
		}
		s.evShell(w, r, d.Title, flashHTML(r)+evOneHTML(r.URL.Query().Get("t"), d, docs))
	default:
		anPlain(w, http.StatusNotFound, "no such evidence item")
	}
}

func formStr(r *http.Request, k string) *string {
	v := strings.TrimSpace(r.PostForm.Get(k))
	if v == "" {
		return nil
	}
	return &v
}

func formFloat(r *http.Request, k string) (*float64, error) {
	v := strings.TrimSpace(r.PostForm.Get(k))
	if v == "" {
		return nil, nil
	}
	f, err := strconv.ParseFloat(strings.ReplaceAll(v, ",", "."), 64)
	if err != nil {
		return nil, fmt.Errorf("%s is not a number", k)
	}
	return &f, nil
}

func formID(r *http.Request, k string) (*int64, error) {
	v := strings.TrimSpace(r.PostForm.Get(k))
	if v == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("%s is not a number", k)
	}
	return &n, nil
}

// formPage is a 1-based page field as a page index.
func formPage(r *http.Request) (*int64, error) {
	p, err := formID(r, "page")
	if err != nil || p == nil {
		return nil, err
	}
	if *p < 1 {
		return nil, fmt.Errorf("pages count from 1")
	}
	v := *p - 1
	return &v, nil
}

func evFormItem(r *http.Request) (creatures.EvidenceItem, error) {
	e := creatures.EvidenceItem{Kind: r.PostForm.Get("kind"), Title: r.PostForm.Get("title"),
		Description: strings.TrimSpace(r.PostForm.Get("description")), CollectedOn: formStr(r, "collected_on"),
		CollectedUncertain: r.PostForm.Get("collected_uncertain") != "", Place: formStr(r, "place"),
		CollectedBy: formStr(r, "collected_by"), HeldBy: formStr(r, "held_by"), CatalogueNo: formStr(r, "catalogue_no"),
		Measurements: formStr(r, "measurements"), DermalRidges: formStr(r, "dermal_ridges"), Status: r.PostForm.Get("status"),
		IdentifiedAs: formStr(r, "identified_as"), HoaxSource: formStr(r, "hoax_source"), StatusNotes: formStr(r, "status_notes"),
		CreatedBy: "you"}
	var err error
	if e.CreatureID, err = formID(r, "creature_id"); err != nil {
		return e, err
	}
	for k, p := range map[string]**float64{"length_cm": &e.LengthCM, "width_cm": &e.WidthCM, "lat": &e.Lat, "lon": &e.Lon} {
		if *p, err = formFloat(r, k); err != nil {
			return e, err
		}
	}
	return e, nil
}

func (s *Server) evPost(w http.ResponseWriter, r *http.Request, d *creatures.EvidenceDetail, action string) {
	ctx := r.Context()
	back := fmt.Sprintf("/evidence/%d", d.ID)
	fail := func(err error) { redirect(w, r, back, "!"+err.Error()) }
	docID, err := formID(r, "document_id")
	if err != nil {
		fail(err)
		return
	}
	page, err := formPage(r)
	if err != nil {
		fail(err)
		return
	}
	if docID != nil {
		var ok bool
		s.Pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM documents WHERE id=$1)", *docID).Scan(&ok)
		if !ok {
			fail(fmt.Errorf("no document %d in the library", *docID))
			return
		}
	}
	switch action {
	case "":
		e, err := evFormItem(r)
		if err == nil {
			e.ID = d.ID
			err = creatures.UpdateEvidence(ctx, s.Pool, &e)
		}
		if err != nil {
			redirect(w, r, back+"/edit", "!"+err.Error())
			return
		}
		redirect(w, r, back, "saved")
	case "custody":
		c := creatures.Custody{Action: r.PostForm.Get("action"), OnDate: formStr(r, "on_date"), From: formStr(r, "from"),
			To: formStr(r, "to"), Note: strings.TrimSpace(r.PostForm.Get("note")), DocumentID: docID, PageIdx: page}
		if _, err := creatures.AddCustody(ctx, s.Pool, d.ID, c); err != nil {
			fail(err)
			return
		}
		if c.To != nil && r.PostForm.Get("now_held") != "" {
			s.Pool.Exec(ctx, "UPDATE evidence_items SET held_by=$2, updated_at=now() WHERE id=$1", d.ID, *c.To)
		}
		redirect(w, r, back, "custody step added")
	case "test":
		lt := creatures.LabTest{Lab: strings.TrimSpace(r.PostForm.Get("lab")), Method: strings.TrimSpace(r.PostForm.Get("method")),
			TestedOn: formStr(r, "tested_on"), Result: strings.TrimSpace(r.PostForm.Get("result")),
			IdentifiedAs: formStr(r, "identified_as"), PublishedRef: formStr(r, "published_ref"), DocumentID: docID, PageIdx: page}
		if _, err := creatures.AddTest(ctx, s.Pool, d.ID, lt); err != nil {
			fail(err)
			return
		}
		redirect(w, r, back, "test added")
	case "source":
		if docID == nil {
			fail(fmt.Errorf("choose a library document"))
			return
		}
		if _, err := creatures.AddItemSource(ctx, s.Pool, d.ID, *docID, page, strings.TrimSpace(r.PostForm.Get("note")), "you"); err != nil {
			fail(err)
			return
		}
		redirect(w, r, back, "document attached")
	case "report":
		sid, err := formID(r, "sighting_id")
		if err != nil || sid == nil {
			fail(fmt.Errorf("give the sighting report's id"))
			return
		}
		var ok bool
		s.Pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM sightings WHERE id=$1)", *sid).Scan(&ok)
		if !ok {
			fail(fmt.Errorf("no sighting %d", *sid))
			return
		}
		if _, err := creatures.LinkEvidenceReport(ctx, s.Pool, d.ID, *sid); err != nil {
			fail(err)
			return
		}
		redirect(w, r, back, "report linked")
	case "remove":
		pid, err := formID(r, "id")
		if err != nil || pid == nil {
			fail(fmt.Errorf("nothing to remove"))
			return
		}
		ok, err := creatures.DeleteEvidencePart(ctx, s.Pool, d.ID, r.PostForm.Get("part"), *pid)
		if err != nil {
			fail(err)
			return
		}
		if !ok {
			fail(fmt.Errorf("already gone"))
			return
		}
		redirect(w, r, back, "removed")
	case "delete":
		if r.PostForm.Get("confirm") != "yes" {
			fail(fmt.Errorf("tick the box to delete the item"))
			return
		}
		if _, err := creatures.DeleteEvidence(ctx, s.Pool, d.ID); err != nil {
			fail(err)
			return
		}
		redirect(w, r, "/evidence", "item deleted")
	default:
		http.NotFound(w, r)
	}
}

type evDoc struct {
	ID    int64
	Title string
}

// evDocList is the library's documents for the document fields (newest first, at most 500).
func (s *Server) evDocList(ctx context.Context) ([]evDoc, error) {
	rows, err := s.Pool.Query(ctx, "SELECT id, title FROM documents ORDER BY id DESC LIMIT 500")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []evDoc
	for rows.Next() {
		var d evDoc
		if err := rows.Scan(&d.ID, &d.Title); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func docField(docs []evDoc) string {
	var b strings.Builder
	b.WriteString(`<label>Library document<input type="number" name="document_id" list="evdocs" min="1" ` +
		`placeholder="document id"></label><label>Page<input type="number" name="page" min="1" placeholder="1"></label>`)
	_ = docs
	return b.String()
}

func docDatalist(docs []evDoc) string {
	var b strings.Builder
	b.WriteString(`<datalist id="evdocs">`)
	for _, d := range docs {
		b.WriteString(`<option value="` + strconv.FormatInt(d.ID, 10) + `">` + H(anCut(d.Title, 90)) + `</option>`)
	}
	b.WriteString(`</datalist>`)
	return b.String()
}

func docLink(t string, id *int64, title *string, page *int64) string {
	if id == nil {
		return ""
	}
	pg := ""
	var args []string
	if page != nil {
		pg = ", page " + strconv.FormatInt(*page+1, 10)
		args = []string{"p", strconv.FormatInt(*page, 10)}
	}
	return ` <a class="k" href="` + H(Q(t, fmt.Sprintf("/doc/%d", *id), args...)) + `">` + H(anCut(optS(title), 60)) + pg + `</a>`
}

func removeBtn(t string, itemID int64, part string, id int64) string {
	return `<form class="inline" method="post" action="` + H(Q(t, fmt.Sprintf("/evidence/%d/remove", itemID))) + `">` +
		`<input type="hidden" name="t" value="` + H(t) + `"><input type="hidden" name="part" value="` + part + `">` +
		`<input type="hidden" name="id" value="` + strconv.FormatInt(id, 10) + `"><button class="rm" ` +
		`aria-label="Remove" title="` + map[string]string{"custody": "Remove this custody step", "test": "Remove this examination",
		"source": "Detach this document from the item", "report": "Unlink this report from the item"}[part] + `">remove</button></form>`
}

func evOneHTML(t string, d *creatures.EvidenceDetail, docs []evDoc) string {
	var b strings.Builder
	b.WriteString(`<div class="phead"><div><h1>` + H(d.Title) + ` ` + evStatus(d.Status) + `</h1><p>` +
		H(creatures.EvidenceKindLabel[d.Kind]))
	if d.CreatureID != nil {
		b.WriteString(` · <a href="` + H(Q(t, fmt.Sprintf("/creatures/%d", *d.CreatureID))) + `">` + H(d.CreatureName) + `</a>`)
	}
	b.WriteString(`</p></div><span class="filters"><a class="btn" href="` + H(Q(t, fmt.Sprintf("/evidence/%d/edit", d.ID))) +
		`">Edit</a><a class="btn ghost" href="` + H(Q(t, "/evidence")) + `">All evidence</a></span></div>`)
	tier, tierSub := "not tier 1", "needs a chain of custody and a test with a report"
	if d.Tier() == 1 {
		tier, tierSub = "Tier 1", "primary record: custody and a reported test"
	}
	b.WriteString(`<div class="statgrid">` +
		flapStat("Custody steps", strconv.Itoa(len(d.Chain)), "", "hand-overs on record", "", false) +
		flapStat("Tests", strconv.Itoa(len(d.Tested)), "", "examinations on record", "", false) +
		flapStat("Documents", strconv.Itoa(len(d.Docs)), "", "library pages attached", "", false) +
		flapStat("Evidence tier", tier, "", tierSub, "", false) + `</div>`)
	b.WriteString(`<div class="card">`)
	if d.Description != "" {
		b.WriteString(`<p style="margin:0 0 10px">` + H(d.Description) + `</p>`)
	}
	b.WriteString(`<table class="fact">`)
	when := optS(d.CollectedOn)
	if when != "" {
		if d.CollectedUncertain {
			when += " (uncertain)"
		}
	}
	b.WriteString(crFact("Collected", &when) + crFact("Place", d.Place) + crFact("Collected by", d.CollectedBy) +
		crFact("Held by now", d.HeldBy) + crFact("Catalogue no.", d.CatalogueNo))
	if d.LengthCM != nil || d.WidthCM != nil {
		var m []string
		if d.LengthCM != nil {
			m = append(m, "length "+strconv.FormatFloat(*d.LengthCM, 'f', -1, 64)+" cm")
		}
		if d.WidthCM != nil {
			m = append(m, "width "+strconv.FormatFloat(*d.WidthCM, 'f', -1, 64)+" cm")
		}
		sz := strings.Join(m, ", ")
		b.WriteString(crFact("Size", &sz))
	}
	b.WriteString(crFact("Measurements", d.Measurements) + crFact("Dermal ridges", d.DermalRidges))
	b.WriteString(`<tr><th>Status</th><td>` + evStatus(d.Status))
	if d.IdentifiedAs != nil {
		b.WriteString(` identified as <b>` + H(*d.IdentifiedAs) + `</b>`)
	}
	if d.HoaxSource != nil {
		b.WriteString(`<p class="k" style="margin:6px 0 0">Shown a hoax by: ` + H(*d.HoaxSource) + `</p>`)
	}
	if d.StatusNotes != nil {
		b.WriteString(`<p class="k" style="margin:6px 0 0">` + H(*d.StatusNotes) + `</p>`)
	}
	b.WriteString(`</td></tr><tr><th>Entry</th><td class="k">by ` + H(d.CreatedBy) + `</td></tr></table></div>`)
	b.WriteString(docDatalist(docs))
	hidden := `<input type="hidden" name="t" value="` + H(t) + `">`
	action := func(a string) string { return H(Q(t, fmt.Sprintf("/evidence/%d/%s", d.ID, a))) }
	// chain of custody
	b.WriteString(`<div class="cols2"><div class="card"><h2>Chain of custody</h2>`)
	if len(d.Chain) == 0 {
		b.WriteString(`<p class="k">No custody step is recorded. Without one, nobody can say this is the object that was ` +
			`found, or what happened to it since.</p>`)
	} else {
		b.WriteString(`<ol class="chain">`)
		for _, c := range d.Chain {
			who := ""
			if c.From != nil {
				who += " from " + H(*c.From)
			}
			if c.To != nil {
				who += " to " + H(*c.To)
			}
			note := ""
			if c.Note != "" {
				note = `<span class="sub">` + H(c.Note) + `</span>`
			}
			b.WriteString(`<li><span class="when">` + H(anJoinNonEmpty(" ", optS(c.OnDate))) + `</span> <b>` + H(c.Action) +
				`</b>` + who + docLink(t, c.DocumentID, c.DocTitle, c.PageIdx) + note + ` <span class="k">by ` + H(c.CreatedBy) +
				`</span>` + removeBtn(t, d.ID, "custody", c.ID) + `</li>`)
		}
		b.WriteString(`</ol>`)
	}
	var acts strings.Builder
	for _, a := range creatures.CustodyActions {
		acts.WriteString(`<option>` + a + `</option>`)
	}
	b.WriteString(`<details><summary title="Show or hide the form for a new custody step">Add a custody step</summary><form class="evform" method="post" action="` + action("custody") +
		`">` + hidden + `<label>Date<input name="on_date" placeholder="1967-10-21"></label><label>Step<select name="action" title="What happened to the item at this step">` +
		acts.String() + `</select></label><label>From<input name="from"></label><label>To<input name="to"></label>` +
		`<label class="check"><input type="checkbox" name="now_held" value="1" checked> the item is held there now</label>` +
		docField(docs) + `<label class="wide">Note<input name="note" placeholder="what the source says about this step"></label>` +
		`<div class="act"><button class="btn" title="Add this step to the chain of custody">Add step</button></div></form></details></div>`)
	// tests
	b.WriteString(`<div class="card"><h2>Examinations</h2>`)
	if len(d.Tested) == 0 {
		b.WriteString(`<p class="k">No examination is recorded.</p>`)
	} else {
		b.WriteString(`<div class="tblwrap"><table class="tbl"><thead><tr><th class="n">Date</th><th>Lab · method</th>` +
			`<th>Result</th></tr></thead><tbody>`)
		for _, x := range d.Tested {
			res := H(x.Result)
			if x.IdentifiedAs != nil {
				res += ` <span class="sub">identified as <b>` + H(*x.IdentifiedAs) + `</b></span>`
			}
			if x.PublishedRef != nil {
				res += `<span class="sub">` + H(*x.PublishedRef) + `</span>`
			}
			res += docLink(t, x.DocumentID, x.DocTitle, x.PageIdx)
			b.WriteString(`<tr><td class="n">` + H(optS(x.TestedOn)) + `</td><td>` + H(x.Lab) + `<span class="sub">` + H(x.Method) +
				`</span></td><td>` + res + removeBtn(t, d.ID, "test", x.ID) + `</td></tr>`)
		}
		b.WriteString(`</tbody></table></div>`)
	}
	b.WriteString(`<details><summary title="Show or hide the form for a new examination">Add an examination</summary><form class="evform" method="post" action="` + action("test") +
		`">` + hidden + `<label>Lab or examiner<input name="lab"></label><label>Method<input name="method" ` +
		`placeholder="mtDNA, hair microscopy, morphology"></label><label>Date<input name="tested_on"></label>` +
		`<label>Identified as<input name="identified_as"></label><label class="wide">Result<textarea name="result"></textarea></label>` +
		`<label class="wide">Published report<input name="published_ref" placeholder="authors (year), title, journal"></label>` +
		docField(docs) + `<div class="act"><button class="btn" title="Add this examination to the item">Add examination</button></div></form></details></div></div>`)
	// documents and reports
	b.WriteString(`<div class="cols2"><div class="card"><h2>Library documents</h2>`)
	if len(d.Docs) == 0 {
		b.WriteString(`<p class="k">No document is attached to the item as a whole (custody steps and examinations carry ` +
			`their own).</p>`)
	} else {
		b.WriteString(`<ul class="co">`)
		for _, x := range d.Docs {
			title := x.DocTitle
			note := ""
			if x.Note != "" {
				note = ` · ` + H(x.Note)
			}
			b.WriteString(`<li>` + docLink(t, &x.DocumentID, &title, x.PageIdx) + note + removeBtn(t, d.ID, "source", x.ID) + `</li>`)
		}
		b.WriteString(`</ul>`)
	}
	b.WriteString(`<details><summary title="Show or hide the form for attaching a library document">Attach a document</summary><form class="evform" method="post" action="` + action("source") +
		`">` + hidden + docField(docs) + `<label class="wide">Note<input name="note"></label><div class="act">` +
		`<button class="btn" title="Attach this library document as a source for the item">Attach</button></div></form></details></div>`)
	b.WriteString(`<div class="card"><h2>Sighting reports</h2>`)
	if len(d.Linked) == 0 {
		b.WriteString(`<p class="k">Not tied to a sighting report.</p>`)
	} else {
		b.WriteString(`<ul class="co">`)
		for _, x := range d.Linked {
			b.WriteString(`<li><a href="` + H(Q(t, "/atlas", "s", strconv.FormatInt(x.SightingID, 10))) + `">` +
				H(anJoinNonEmpty(" · ", optS(x.Date), anCut(x.Summary, 120))) + `</a>` + removeBtn(t, d.ID, "report", x.SightingID) + `</li>`)
		}
		b.WriteString(`</ul>`)
	}
	b.WriteString(`<details><summary title="Show or hide the form for linking a sighting report">Link a report</summary><form class="evform" method="post" action="` + action("report") +
		`">` + hidden + `<label>Sighting id<input type="number" name="sighting_id" min="1"></label><div class="act">` +
		`<button class="btn" title="Link the sighting with this id to the item">Link</button></div></form></details></div></div>`)
	b.WriteString(`<details class="card"><summary title="Show or hide the delete form">Delete this item</summary><form class="evform" method="post" action="` +
		action("delete") + `">` + hidden + `<label class="check"><input type="checkbox" name="confirm" value="yes"> delete ` +
		`it with its custody steps, examinations and attached documents</label><div class="act"><button class="btn ghost" title="Delete the item for good, once the box is ticked">` +
		`Delete</button></div></form></details>`)
	return b.String()
}

func (s *Server) evForm(w http.ResponseWriter, r *http.Request, e *creatures.EvidenceItem) {
	t := r.URL.Query().Get("t")
	reg, err := creatures.List(r.Context(), s.Pool, creatures.Filter{})
	if err != nil {
		anServerErr(w, err)
		return
	}
	title, action := "Add an evidence item", "/evidence"
	if e.ID != 0 {
		title, action = "Edit: "+e.Title, fmt.Sprintf("/evidence/%d", e.ID)
	}
	var b strings.Builder
	b.WriteString(flashHTML(r) + `<div class="phead"><div><h1>` + H(title) + `</h1><p>Record what a source says; ` +
		`attach the library page that says it on the item's page.</p></div></div>`)
	sel := func(name, cur string, vals []string, label func(string) string) string {
		o := `<select name="` + name + `" title="` + H(map[string]string{"kind": "What sort of evidence this is", "status": "What examination has found so far"}[name]) + `">`
		for _, v := range vals {
			o += `<option value="` + H(v) + `"` + selected(cur, v) + `>` + H(label(v)) + `</option>`
		}
		return o + `</select>`
	}
	in := func(label, name, val, ph string, wide bool) string {
		cls := ""
		if wide {
			cls = ` class="wide"`
		}
		return `<label` + cls + `>` + H(label) + `<input name="` + name + `" value="` + H(val) + `" placeholder="` + H(ph) + `"></label>`
	}
	fl := func(p *float64) string {
		if p == nil {
			return ""
		}
		return strconv.FormatFloat(*p, 'f', -1, 64)
	}
	creatureOpts := `<select name="creature_id" title="The creature this item is said to come from"><option value="">none</option>`
	for _, c := range reg {
		cur := ""
		if e.CreatureID != nil && *e.CreatureID == c.ID {
			cur = " selected"
		}
		creatureOpts += `<option value="` + strconv.FormatInt(c.ID, 10) + `"` + cur + `>` + H(c.Name) + `</option>`
	}
	creatureOpts += `</select>`
	b.WriteString(`<form class="card evform" method="post" action="` + H(Q(t, action)) + `"><input type="hidden" name="t" value="` +
		H(t) + `">` + in("Title", "title", e.Title, "e.g. the Skookum cast", true) +
		`<label>Kind` + sel("kind", e.Kind, creatures.EvidenceKinds, func(k string) string { return creatures.EvidenceKindLabel[k] }) + `</label>` +
		`<label>Creature` + creatureOpts + `</label>` +
		`<label>Status` + sel("status", e.Status, creatures.EvidenceStatuses, creatures.Label) + `</label>` +
		`<label class="wide">Description<textarea name="description">` + H(e.Description) + `</textarea></label>` +
		in("Collected on", "collected_on", optS(e.CollectedOn), "1967-10-20, c. 1890", false) +
		`<label class="check"><input type="checkbox" name="collected_uncertain" value="1"` + checked(e.CollectedUncertain) +
		`> date uncertain</label>` +
		in("Place", "place", optS(e.Place), "Bluff Creek, California", false) +
		in("Latitude", "lat", fl(e.Lat), "", false) + in("Longitude", "lon", fl(e.Lon), "", false) +
		in("Collected by", "collected_by", optS(e.CollectedBy), "", false) +
		in("Held by now", "held_by", optS(e.HeldBy), "a person, museum or lab; lost", false) +
		in("Catalogue no.", "catalogue_no", optS(e.CatalogueNo), "", false) +
		in("Length (cm)", "length_cm", fl(e.LengthCM), "footprints and casts", false) +
		in("Width (cm)", "width_cm", fl(e.WidthCM), "", false) +
		in("Other measurements", "measurements", optS(e.Measurements), "stride, depth, digits, hair length", true) +
		in("Dermal ridges", "dermal_ridges", optS(e.DermalRidges), "reported or not, by whom, and the dispute", true) +
		in("Identified as (misidentified)", "identified_as", optS(e.IdentifiedAs), "a known animal, person or object", false) +
		in("Hoax: shown by", "hoax_source", optS(e.HoaxSource), "who showed it, where", false) +
		in("Status notes", "status_notes", optS(e.StatusNotes), "", true) +
		`<div class="act"><button class="btn" title="Save this item in the register">Save</button><a class="btn ghost" href="` + H(Q(t, "/evidence")) + `">Cancel</a></div></form>`)
	s.evShell(w, r, title, b.String())
}

// ---------------------------------------------------------------- rediscoveries

func (s *Server) rediscoveriesPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.notServed(w, r)
		return
	}
	t, kind := r.URL.Query().Get("t"), ""
	for _, k := range creatures.RediscoveryKinds {
		if r.URL.Query().Get("kind") == k {
			kind = k
		}
	}
	all, err := creatures.Rediscoveries(r.Context(), s.Pool, "")
	if err != nil {
		anServerErr(w, err)
		return
	}
	var b strings.Builder
	b.WriteString(`<div class="phead"><div><h1>Extinct and rediscovered</h1><p>Species declared extinct and found ` +
		`again, species local people knew long before Western science described them, and the contrast cases: the real ` +
		`record to set a survival claim against.</p></div><span class="filters"><a class="btn ghost" href="` +
		H(Q(t, "/creatures")) + `">All creatures</a></span></div><nav class="seg" aria-label="Kind">`)
	for _, k := range append([]string{""}, creatures.RediscoveryKinds...) {
		on, lab := "", "All"
		if k != "" {
			lab = creatures.Label(k)
		}
		if k == kind {
			on = " class=on aria-current=page"
		}
		b.WriteString(`<a href="` + H(Q(t, "/creatures/rediscoveries", "kind", k)) + `"` + on + `>` + H(lab) + `</a>`)
	}
	b.WriteString(`</nav>`)
	if len(all) == 0 {
		b.WriteString(`<div class="card"><b>The reference is empty.</b> The starter cases are added when ` +
			`<code>dixie serve</code> opens this research area (not with <code>--read-only</code>).</div>`)
		s.crShell(w, r, "Extinct and rediscovered", b.String())
		return
	}
	var rows strings.Builder
	n := 0
	for _, x := range all {
		if kind != "" && x.Kind != kind {
			continue
		}
		n++
		unc := ""
		if x.DatesUncertain {
			unc = ` <span class="pill muted" title="the sources give these dates vaguely or differently">dates uncertain</span>`
		}
		lost := H(optS(x.LostText))
		if x.LostBy != nil && *x.LostBy != "—" {
			lost += `<span class="sub">` + H(*x.LostBy) + `</span>`
		}
		found := H(optS(x.FoundText))
		if x.FoundBy != nil {
			found += `<span class="sub">` + H(*x.FoundBy) + `</span>`
		}
		if found == "" {
			found = `<span class="k">not found</span>`
		}
		fmt.Fprintf(&rows, `<tr id="%s"><td><b>%s</b><span class="sub"><i>%s</i> · %s</span><span class="sub summary">%s</span>`+
			`<span class="sub">Source: %s</span></td><td><span class="pill %s" title="%s">%s</span>%s</td>`+
			`<td class="sm-hide">%s</td><td class="sm-hide">%s</td><td class="sm-hide k">%s</td></tr>`,
			H(x.Slug), H(x.CommonName), H(x.Taxon), H(x.AnimalGroup), H(x.Summary), H(x.Source), rdKindPill[x.Kind],
			H(creatures.RediscoveryKindHelp[x.Kind]), H(x.Kind), unc, lost, found, H(strings.Join(x.Regions, ", ")))
	}
	b.WriteString(`<div class="tblwrap"><table class="tbl"><thead><tr><th>Species</th><th>Kind</th><th class="sm-hide">` +
		`Declared extinct or unknown</th><th class="sm-hide">Rediscovered or described</th><th class="sm-hide">Regions</th>` +
		`</tr></thead><tbody>` + rows.String() + `</tbody></table></div>`)
	fmt.Fprintf(&b, `<p class="k" style="margin:-8px 0 0">%d of %d cases.</p>`, n, len(all))
	b.WriteString(`<details class="how card"><summary title="Show or hide how to use these sections">How to use this</summary><p>Set a survival or discovery claim ` +
		`against the real cases: how long the gap since the last record was, how big the animal is, how remote and ` +
		`how searched its habitat is, and what settled it (nearly always a specimen). Each creature page shows the ` +
		`cases that share its category or region.</p><p>The entries are a small hand-checked reference: the source ` +
		`names the published paper where one was checked, and "Wikipedia (read 2026-11-29)" says the primary record ` +
		`was not read. Dates the sources give vaguely or differently are marked.</p></details>`)
	s.crShell(w, r, "Extinct and rediscovered", b.String())
}

// ---------------------------------------------------------------- the creature page's phase-3 sections

// crTierForm is a linked report's tier with a form to change it.
func crTierForm(t string, creatureID int64, r creatures.Report) string {
	cur := optS(r.Tier)
	var o strings.Builder
	o.WriteString(`<option value="">not graded</option>`)
	for _, x := range creatures.ReportTiers {
		o.WriteString(`<option value="` + H(x) + `"` + selected(cur, x) + `>` + H(x) + `</option>`)
	}
	return `<span class="sub">` + tierHTML(cur) + `<form class="inline" method="post" action="` +
		H(Q(t, fmt.Sprintf("/creatures/%d/tier", creatureID))) + `"><input type="hidden" name="t" value="` + H(t) + `">` +
		`<input type="hidden" name="sighting_id" value="` + strconv.FormatInt(r.SightingID, 10) + `">` +
		`<select name="tier" aria-label="Report tier" title="What kind of report this is: tradition, historical account or modern sighting">` + o.String() + `</select><button class="rm" title="Save the kind you chose for this report">set</button></form></span>`
}

// creaturePost handles POST /creatures/<id>/tier.
func (s *Server) creaturePost(w http.ResponseWriter, r *http.Request, id int64, action string) {
	if !postGuard(s, w, r) {
		return
	}
	back := fmt.Sprintf("/creatures/%d", id)
	if action != "tier" {
		http.NotFound(w, r)
		return
	}
	sid, err := formID(r, "sighting_id")
	if err != nil || sid == nil {
		redirect(w, r, back, "!no report given")
		return
	}
	ok, err := creatures.SetTier(r.Context(), s.Pool, id, *sid, r.PostForm.Get("tier"))
	if err != nil {
		redirect(w, r, back, "!"+err.Error())
		return
	}
	if !ok {
		redirect(w, r, back, "!that report is not linked to this creature")
		return
	}
	redirect(w, r, back, "tier saved")
}

// crPhase3 is the creature page's evidence, traditions, story timeline and comparable cases.
func (s *Server) crPhase3(ctx context.Context, t string, c *creatures.Creature) (string, error) {
	items, err := creatures.ListEvidence(ctx, s.Pool, creatures.EvidenceFilter{CreatureID: c.ID})
	if err != nil {
		return "", err
	}
	trads, err := creatures.ListTraditions(ctx, s.Pool, creatures.TraditionFilter{CreatureID: c.ID})
	if err != nil {
		return "", err
	}
	var story *creatures.Story
	if creatures.StoryBuilder != nil {
		if story, err = creatures.StoryBuilder(ctx, s.Pool, c.ID); err != nil {
			return "", err
		}
	}
	all, err := creatures.Rediscoveries(ctx, s.Pool, "")
	if err != nil {
		return "", err
	}
	return crPhase3HTML(t, c, items, trads, story, creatures.Comparables(all, c, 4)), nil
}

func crPhase3HTML(t string, c *creatures.Creature, items []creatures.EvidenceItem, trads []creatures.Tradition,
	story *creatures.Story, cmp []creatures.Comparable) string {
	var b strings.Builder
	// evidence
	b.WriteString(`<div class="card" id="evidence"><h2>Physical evidence</h2>`)
	if len(items) == 0 {
		b.WriteString(`<p class="k" style="margin:0 0 8px">No item in the evidence register is tied to this creature.</p>`)
	} else {
		b.WriteString(`<div class="tblwrap"><table class="tbl"><thead><tr><th>Item</th><th class="sm-hide n">Collected</th>` +
			`<th class="sm-hide">Held by now</th><th>Status</th></tr></thead><tbody>`)
		for _, e := range items {
			ident := ""
			if e.IdentifiedAs != nil {
				ident = `<span class="sub">as ` + H(*e.IdentifiedAs) + `</span>`
			}
			b.WriteString(`<tr><td><a href="` + H(Q(t, fmt.Sprintf("/evidence/%d", e.ID))) + `"><b>` + H(e.Title) + `</b></a>` +
				`<span class="sub">` + H(creatures.EvidenceKindLabel[e.Kind]) + fmt.Sprintf(` · %d custody step(s), %d test(s)`,
				e.Custody, e.Tests) + `</span></td><td class="sm-hide n">` + H(optS(e.CollectedOn)) + `</td><td class="sm-hide">` +
				H(optS(e.HeldBy)) + `</td><td>` + evStatus(e.Status) + ident + `</td></tr>`)
		}
		b.WriteString(`</tbody></table></div>`)
	}
	b.WriteString(`<p style="margin:8px 0 0"><a class="btn ghost" href="` + H(Q(t, "/evidence/new", "creature",
		strconv.FormatInt(c.ID, 10))) + `">Add evidence</a> <a class="k" href="` + H(Q(t, "/evidence", "creature",
		strconv.FormatInt(c.ID, 10))) + `">in the register</a></p></div>`)
	// traditions
	b.WriteString(`<div class="card" id="traditions"><h2>Traditions</h2><p class="k" style="margin:0 0 6px">Each tradition ` +
		`as the people who hold it tell it, in their own names. A tradition is evidence of a tradition, not a sighting; ` +
		`where tying it to the modern creature is an outsider's reading, that is said.</p>`)
	if len(trads) == 0 {
		b.WriteString(`<p class="k" style="margin:0">No tradition is recorded for this creature yet (the folklorist adds ` +
			`them with <code>tradition_add</code>).</p>`)
	}
	for _, tr := range trads {
		names := ""
		if len(tr.Names) > 0 {
			names = ` · <span class="names">` + H(strings.Join(tr.Names, ", ")) + `</span>`
		}
		where := anJoinNonEmpty(" · ", tr.Region, tr.Language)
		b.WriteString(`<div class="trad"><b>` + H(tr.People) + `</b>` + names + ` ` + tierHTML(tr.Tier) +
			`<span class="sub">` + H(where) + `</span><p style="margin:6px 0 0">` + H(tr.Summary) + `</p>`)
		if tr.IdentificationNote != nil {
			b.WriteString(`<p class="contested"><b>Identification contested.</b> ` + H(*tr.IdentificationNote) + `</p>`)
		}
		rec := ""
		if tr.Recorded != nil {
			rec = "First written down: " + H(*tr.Recorded)
			if tr.RecordedUncertain {
				rec += ` <span class="pill muted">uncertain</span>`
			}
			rec += ". "
		}
		if tr.SourceTexts != "" || rec != "" || tr.DocumentID != nil {
			b.WriteString(`<p class="k" style="margin:6px 0 0">` + rec)
			if tr.SourceTexts != "" {
				b.WriteString("Recorded in: " + H(tr.SourceTexts))
			}
			b.WriteString(docLink(t, tr.DocumentID, tr.DocTitle, tr.PageIdx) + `</p>`)
		}
		b.WriteString(`</div>`)
	}
	b.WriteString(`</div>`)
	// how the story travelled
	b.WriteString(`<div class="card" id="story"><h2>How the story travelled</h2>`)
	if story == nil || len(story.Entries) == 0 {
		b.WriteString(`<p class="k" style="margin:0">No tradition, linked report or evidence document to trace yet.</p></div>`)
	} else {
		fmt.Fprintf(&b, `<p class="k" style="margin:0 0 6px">%d record(s) from %d library document(s); %d citation link(s) `+
			`found; %d document(s) cite none of the others.`, len(story.Entries), story.Documents, story.Edges, story.Independent)
		if story.Earliest != nil {
			b.WriteString(` Earliest attestation: <b>` + H(story.Earliest.When) + `</b>.`)
		}
		b.WriteString(`</p><ol class="story">`)
		for _, e := range story.Entries {
			unc := ""
			if e.Uncertain {
				unc = ` <span class="pill muted">uncertain</span>`
			}
			stage := e.Stage
			if stage == "" {
				stage = "not graded"
			}
			var links []string
			if e.DocumentID != nil {
				if len(e.Cites) > 0 {
					links = append(links, "cites doc "+joinIDs(e.Cites))
				} else {
					links = append(links, "cites none of the others")
				}
				if len(e.CitedBy) > 0 {
					links = append(links, "cited by doc "+joinIDs(e.CitedBy))
				}
			}
			what := H(e.What)
			if e.Link != "" {
				what = `<a href="` + H(storyHref(t, e.Link)) + `">` + what + `</a>`
			}
			b.WriteString(`<li><span class="when">` + H(e.When) + unc + `</span><span>` + `<span class="pill muted tier">` +
				H(stage) + `</span> ` + what)
			if e.Who != "" {
				b.WriteString(` <span class="k">· ` + H(e.Who) + `</span>`)
			}
			if e.DocumentID != nil {
				b.WriteString(`<span class="sub">` + docLink(t, e.DocumentID, &e.DocTitle, e.PageIdx) + ` · ` +
					H(strings.Join(links, "; ")) + `</span>`)
			}
			b.WriteString(`</span></li>`)
		}
		b.WriteString(`</ol><p class="k" style="margin:8px 0 0">` + H(story.Note) + `</p></div>`)
	}
	// comparable cases
	b.WriteString(`<div class="card" id="comparable"><h2>Comparable cases</h2>`)
	if len(cmp) == 0 {
		b.WriteString(`<p class="k" style="margin:0">No case in the rediscoveries reference shares this creature's category or region.</p>`)
	} else {
		b.WriteString(`<div class="cmp">`)
		for _, x := range cmp {
			when := ""
			switch {
			case x.FoundText != nil:
				when = "found " + *x.FoundText
			case x.LostText != nil:
				when = *x.LostText
			}
			b.WriteString(`<div><a href="` + H(Q(t, "/creatures/rediscoveries")) + `#` + H(x.Slug) + `"><b>` + H(x.CommonName) +
				`</b></a><span class="pill ` + rdKindPill[x.Kind] + `">` + H(x.Kind) + `</span><span class="sub">` + H(anCut(when, 110)) +
				`</span><span class="sub k">` + H(strings.Join(x.Why, "; ")) + `</span></div>`)
		}
		b.WriteString(`</div>`)
	}
	b.WriteString(`<p style="margin:8px 0 0"><a class="k" href="` + H(Q(t, "/creatures/rediscoveries")) +
		`">All extinct and rediscovered species</a></p></div>`)
	return b.String()
}

func joinIDs(xs []int64) string {
	var out []string
	for _, x := range xs {
		out = append(out, strconv.FormatInt(x, 10))
	}
	return strings.Join(out, ", ")
}

// storyHref is a story entry's link with the token: "/atlas?s=12", "/creatures/3#traditions".
func storyHref(t, link string) string {
	link, frag, _ := strings.Cut(link, "#")
	path, _, _ := strings.Cut(link, "?")
	out := Q(t, path, storyArgs(link)...)
	if frag != "" {
		out += "#" + frag
	}
	return out
}

// storyArgs are the query arguments of a story entry's link ("/atlas?s=12" gives s, 12) for Q.
func storyArgs(link string) []string {
	_, q, ok := strings.Cut(link, "?")
	if !ok {
		return nil
	}
	var out []string
	for _, kv := range strings.Split(q, "&") {
		k, v, _ := strings.Cut(kv, "=")
		out = append(out, k, v)
	}
	return out
}
