package web

// What a researcher adds to a case dossier by hand or from the pages where they meet material (internal/dossierchat,
// table dossier_items; sightings entered by hand in sightings + manual_sightings):
//
//	POST /dossier/items/add       {slug | new_title | loose: true, kind, ...} -> {slug, label, created, id, url, item}
//	                              (loose: kept in Notes only, in no dossier; slug "" in the answer)
//	                              kind note {text, title?}; news {news_item_id}; passage {annotation_id | document_id,
//	                              page?, quote} (or annotation_ids: several highlights, see pages_notes_dossier.go); sighting {sighting_id}; link {url, title?, text?, import?: bool};
//	                              file {document_id | job_id, title?}; manual_sighting {date, date_precision?, time,
//	                              place, country?, lat?, lon?, description, witnesses, shape?, duration?, source,
//	                              confidence?}; every kind takes note? and tags?
//	POST /dossier/items/edit      {id, title?, text?, note?, url?, tags?} or, for a sighting entered by hand,
//	                              {id, sighting: {...the manual fields}}
//	POST /dossier/items/remove    {id}  (a sighting entered by hand goes with it)
//	GET  /dossier/items/history?id=     the item's edits: who, when, the values before and after
//	GET  /dossier/items/geocode?place=&country=   the place found without the network (the manual sighting form)
//
// The writes need the token, JSON and this site's own page (jsonPostAnyType), record "you" as who added or changed
// the item, and rewrite the dossier's files (dossierchat.Refresh). The dossier view lists the items in "Notes and
// additions", before the chat answers, with the Add menu (webassets/dossier_items.html).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"dixie/internal/dossierchat"
	"dixie/internal/jobs"
	"dixie/webassets"
)

func (s *Server) registerDossierItems() {
	s.Handle("/dossier/items/", http.HandlerFunc(s.dossierItemsRoute))
}

func (s *Server) dossierItemsRoute(w http.ResponseWriter, r *http.Request) {
	switch p := strings.TrimPrefix(r.URL.Path, "/dossier/items/"); {
	case p == "add" && r.Method == http.MethodPost:
		s.dossierItemAdd(w, r)
	case p == "edit" && r.Method == http.MethodPost:
		s.dossierItemEdit(w, r)
	case p == "remove" && r.Method == http.MethodPost:
		s.dossierItemRemove(w, r)
	case p == "history" && newsIsGet(r):
		s.dossierItemHistory(w, r)
	case p == "geocode" && newsIsGet(r):
		s.dossierItemGeocode(w, r)
	case p == "add" || p == "edit" || p == "remove" || p == "history" || p == "geocode":
		stNoMethod(w)
	default:
		stNotFound(w)
	}
}

// diStrs is a body list of strings (tags).
func diStrs(v any) []string {
	var out []string
	switch x := v.(type) {
	case []any:
		for _, t := range x {
			if s := strings.TrimSpace(nwStrOf(t)); s != "" {
				out = append(out, s)
			}
		}
	case string:
		out = strings.FieldsFunc(x, func(r rune) bool { return r == ',' || r == ' ' })
	}
	return out
}

func diMap(o *anObj) map[string]any {
	out := map[string]any{}
	if o != nil {
		for k, v := range o.Vals {
			out[k] = v
		}
	}
	return out
}

// diInputErr answers a mistake in the request (400) or a server error.
func diInputErr(w http.ResponseWriter, r *http.Request, err error) {
	var in *dossierchat.ErrInput
	switch {
	case errors.As(err, &in):
		nwBad(w, r, http.StatusBadRequest, in.Msg)
	case errors.Is(err, dossierchat.ErrNoDossier), strings.HasPrefix(err.Error(), "give the new"):
		nwBad(w, r, http.StatusBadRequest, err.Error())
	default:
		anServerErr(w, err)
	}
}

func diOpt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func diTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}

// diManualObj is a manual sighting as the pages read it.
func diManualObj(m *dossierchat.Manual) grObj {
	var lat, lon any
	if m.Lat != nil {
		lat, lon = *m.Lat, *m.Lon
	}
	return grObj{{"sighting_id", m.SightingID}, {"date", m.Date}, {"date_precision", m.DatePrecision}, {"time", m.Time},
		{"place", m.Place}, {"country", m.Country}, {"lat", lat}, {"lon", lon}, {"geo_precision", m.GeoPrecision},
		{"geo_source", m.GeoSource}, {"description", m.Description}, {"witnesses", m.Witnesses}, {"shape", m.Shape},
		{"duration", m.Duration}, {"source", m.Citation}, {"confidence", m.Confidence}, {"dossier", m.Dossier},
		{"added_by", m.AddedBy}, {"added_at", m.AddedAt.UTC().Format(time.RFC3339)}, {"updated_by", m.UpdatedBy},
		{"updated_at", diTime(m.UpdatedAt)}}
}

// diItemObj is an item as the pages read it.
func diItemObj(it *dossierchat.Item) grObj {
	tags := []any{}
	for _, t := range it.Tags {
		tags = append(tags, t)
	}
	var manual any
	if it.Manual != nil {
		manual = diManualObj(it.Manual)
	}
	var job any
	if j, ok := it.Meta["job"]; ok {
		job = fmt.Sprint(j)
	}
	return grObj{{"id", it.ID}, {"slug", it.Slug}, {"kind", it.Kind}, {"kind_label", dossierchat.KindLabel[it.Kind]},
		{"title", it.Title}, {"body", it.Body}, {"url", it.URL}, {"source", it.Source}, {"date", it.Date},
		{"document_id", diOpt(it.DocumentID)}, {"page_idx", diOpt(it.PageIdx)}, {"page_label", it.PageLabel},
		{"annotation_id", diOpt(it.AnnotationID)}, {"news_item_id", diOpt(it.NewsItemID)}, {"sighting_id", diOpt(it.SightingID)},
		{"tags", tags}, {"note", it.Note}, {"added_by", it.AddedBy}, {"by_you", dossierchat.ByYou(it.AddedBy)},
		{"added_at", it.AddedAt.UTC().Format(time.RFC3339)}, {"updated_by", it.UpdatedBy}, {"updated_at", diTime(it.UpdatedAt)},
		{"href", dossierchat.ItemHref(it)}, {"manual", manual}, {"doc_title", it.DocTitle}, {"job", job},
		{"quote_found", it.Meta["quote_found"] != false}}
}

// diInput reads an add request's item fields.
func diInput(data *anObj) (dossierchat.ItemInput, error) {
	in := dossierchat.ItemInput{Kind: dcStr(data, "kind"), Title: dcStr(data, "title"), Text: dcStr(data, "text"),
		URL: dcStr(data, "url"), Note: dcStr(data, "note"), Tags: diStrs(data.Get("tags"))}
	if in.Text == "" {
		in.Text = dcStr(data, "quote")
	}
	for k, p := range map[string]*int64{"news_item_id": &in.NewsItemID, "annotation_id": &in.AnnotationID,
		"document_id": &in.DocumentID, "sighting_id": &in.SightingID, "job_id": &in.JobID} {
		if data.Has(k) && data.Get(k) != nil && dcStr(data, k) != "" {
			n, ok := dcInt(data, k)
			if !ok {
				return in, &dossierchat.ErrInput{Msg: k + " must be a number"}
			}
			*p = n
		}
	}
	if data.Has("page") && data.Get("page") != nil && dcStr(data, "page") != "" {
		n, err := fmt.Sscan(dcStr(data, "page"), new(int64))
		if err != nil || n != 1 {
			return in, &dossierchat.ErrInput{Msg: "page must be a page index"}
		}
		var p int64
		fmt.Sscan(dcStr(data, "page"), &p)
		if p < 0 {
			return in, &dossierchat.ErrInput{Msg: "page must be a page index"}
		}
		in.Page = &p
	}
	return in, nil
}

func (s *Server) dossierItemAdd(w http.ResponseWriter, r *http.Request) {
	data := s.jsonPostAnyType(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, dsGuardMsg)
		return
	}
	ctx := r.Context()
	to := dossierchat.Target{Slug: dcStr(data, "slug"), NewTitle: dcStr(data, "new_title")}
	loose := anJtruthy(data.Get("loose")) && to.Slug == "" && to.NewTitle == "" // Notes only, no dossier (migration 0018)
	if to.Slug == "" && to.NewTitle == "" && !loose {
		nwBad(w, r, http.StatusBadRequest, "pick a dossier or give a new one a title")
		return
	}
	if to.NewTitle == "" && !loose {
		if _, ok := dossierchat.ReadDossier(s.Profile.Workspace, to.Slug); !ok {
			nwBad(w, r, http.StatusBadRequest, "no such dossier")
			return
		}
	}
	if dcStr(data, "kind") == "passage" && data.Has("annotation_ids") && !loose { // several highlights (Notes)
		s.dossierPassagesAdd(w, r, data, to)
		return
	}
	var it *dossierchat.Item
	if dcStr(data, "kind") == "manual_sighting" {
		m, err := dossierchat.ManualFromJSON(diMap(data))
		if err == nil && strings.TrimSpace(m.Citation) == "" {
			err = &dossierchat.ErrInput{Msg: "say where this comes from (source: a citation or a link)"}
		}
		if err != nil {
			diInputErr(w, r, err)
			return
		}
		tx, err := s.Pool.Begin(ctx)
		if err != nil {
			anServerErr(w, err)
			return
		}
		defer tx.Rollback(ctx)
		if err := dossierchat.CreateManual(ctx, tx, m, to.Slug, "you"); err != nil {
			diInputErr(w, r, err)
			return
		}
		if it, err = dossierchat.Prepare(ctx, tx, dossierchat.ItemInput{Kind: "sighting", SightingID: m.SightingID,
			Note: dcStr(data, "note"), Tags: diStrs(data.Get("tags"))}); err != nil {
			diInputErr(w, r, err)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			anServerErr(w, err)
			return
		}
	} else {
		in, err := diInput(data)
		if err != nil {
			diInputErr(w, r, err)
			return
		}
		if in.Kind == "link" && anJtruthy(data.Get("import")) && in.JobID == 0 {
			// the address is imported into the library as the Add page imports a link; the document is attached
			// to the item when the import has finished
			job, err := s.dossierImportURL(ctx, in.URL, in.Title)
			if err != nil {
				diInputErr(w, r, err)
				return
			}
			in.JobID = job
		}
		if it, err = dossierchat.Prepare(ctx, s.Pool, in); err != nil {
			diInputErr(w, r, err)
			return
		}
	}
	if loose {
		if err := dossierchat.AddLoose(ctx, s.Pool, it, "you"); err != nil {
			diInputErr(w, r, err)
			return
		}
		out := grObj{{"slug", ""}, {"label", "Notes"}, {"created", false}, {"loose", true}, {"id", it.ID}, {"ids", []any{it.ID}},
			{"url", "/notes"}, {"anchor", fmt.Sprintf("#note-%d", it.ID)}}
		if fresh, err := dossierchat.GetItem(ctx, s.Pool, it.ID); err == nil && fresh != nil {
			out = append(out, grKV{"item", diItemObj(fresh)})
		}
		nwWriteJSON(w, r, http.StatusOK, out)
		return
	}
	res, err := dossierchat.AddItem(ctx, s.dcEnv(), to, it, "you")
	if err != nil {
		diInputErr(w, r, err)
		return
	}
	out := grObj{{"slug", res.Slug}, {"label", res.Label}, {"created", res.Created}, {"id", it.ID}, {"ids", []any{it.ID}},
		{"url", fmt.Sprintf("/dossier/view/%s#item-%d", res.Slug, it.ID)}, {"anchor", fmt.Sprintf("#item-%d", it.ID)}}
	if fresh, err := dossierchat.GetItem(ctx, s.Pool, it.ID); err == nil && fresh != nil {
		out = append(out, grKV{"item", diItemObj(fresh)})
	}
	if res.Refresh != nil {
		out = append(out, grKV{"warning", "added, but the dossier's files or library copy were not updated: " + dcErrText(res.Refresh)})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// dossierImportURL queues the import of an address into the library (the Add page's link import, one file) and
// answers the job's id.
func (s *Server) dossierImportURL(ctx context.Context, u, title string) (int64, error) {
	if !dossierchat.ValidURL(u) {
		return 0, &dossierchat.ErrInput{Msg: "give an http(s) address"}
	}
	if why := newsPublicURL(ctx, u); why != "" {
		return 0, &dossierchat.ErrInput{Msg: why}
	}
	coll := defaultURLCollection(u)
	pid, err := s.addProcessJob(ctx, coll)
	if err != nil {
		return 0, err
	}
	name := title
	if name == "" {
		name = u
	}
	meta := addUploadMeta(anCut(name, 200), &coll, []string{}, true, -1)
	meta["process_job"], meta["url"], meta["files"] = pid, u, 0
	return s.queue().EnqueueOpts(ctx, "cli", map[string]any{"argv": []string{"urlimport", u, "--collection", coll},
		"upload": meta}, "web url import", jobs.Opts{MaxAttempts: 1})
}

func (s *Server) dossierItemEdit(w http.ResponseWriter, r *http.Request) {
	data := s.jsonPostAnyType(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, dsGuardMsg)
		return
	}
	id, ok := dcInt(data, "id")
	if !ok {
		nwBad(w, r, http.StatusBadRequest, "say which item (id)")
		return
	}
	ctx := r.Context()
	it, err := dossierchat.GetItem(ctx, s.Pool, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if it == nil {
		nwBad(w, r, http.StatusNotFound, "no such item")
		return
	}
	if sv := anJobj(data.Get("sighting")); sv != nil {
		if it.Manual == nil {
			nwBad(w, r, http.StatusBadRequest, "only a sighting entered by hand can be edited; this one was extracted from a document")
			return
		}
		m, err := dossierchat.ManualFromJSON(diMap(sv))
		if err != nil {
			diInputErr(w, r, err)
			return
		}
		m.SightingID = it.Manual.SightingID
		tx, err := s.Pool.Begin(ctx)
		if err != nil {
			anServerErr(w, err)
			return
		}
		defer tx.Rollback(ctx)
		if _, err := dossierchat.UpdateManual(ctx, tx, m, "you"); err != nil {
			diInputErr(w, r, err)
			return
		}
		if data.Has("note") {
			n := dcStr(data, "note")
			if _, err := dossierchat.EditItem(ctx, tx, id, dossierchat.ItemEdit{Note: &n}, "you"); err != nil {
				diInputErr(w, r, err)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			anServerErr(w, err)
			return
		}
	} else {
		var e dossierchat.ItemEdit
		str := func(k string) *string {
			if !data.Has(k) {
				return nil
			}
			v := dcStr(data, k)
			return &v
		}
		e.Title, e.Body, e.Note, e.URL = str("title"), str("text"), str("note"), str("url")
		if data.Has("tags") {
			e.Tags = diStrs(data.Get("tags"))
			if e.Tags == nil {
				e.Tags = []string{}
			}
		}
		if _, err := dossierchat.EditItem(ctx, s.Pool, id, e, "you"); err != nil {
			diInputErr(w, r, err)
			return
		}
	}
	fresh, err := dossierchat.GetItem(ctx, s.Pool, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	out := grObj{{"ok", true}, {"slug", it.Slug}, {"item", diItemObj(fresh)}}
	if it.Slug == "" { // a note in no dossier: no files to rewrite
	} else if err := dossierchat.DoRefresh(ctx, s.dcEnv(), it.Slug); err != nil {
		out = append(out, grKV{"warning", "saved, but the dossier's files or library copy were not updated: " + dcErrText(err)})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

func (s *Server) dossierItemRemove(w http.ResponseWriter, r *http.Request) {
	data := s.jsonPostAnyType(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, dsGuardMsg)
		return
	}
	id, ok := dcInt(data, "id")
	if !ok {
		nwBad(w, r, http.StatusBadRequest, "say which item (id)")
		return
	}
	ctx := r.Context()
	old, err := dossierchat.GetItem(ctx, s.Pool, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if old == nil {
		nwBad(w, r, http.StatusNotFound, "no such item")
		return
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		anServerErr(w, err)
		return
	}
	defer tx.Rollback(ctx)
	slug, err := dossierchat.RemoveItem(ctx, tx, id, "you")
	if err != nil {
		anServerErr(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		anServerErr(w, err)
		return
	}
	s.notesDropAudio(ctx, old)
	out := grObj{{"ok", true}, {"slug", slug}}
	if slug == "" {
	} else if err := dossierchat.DoRefresh(ctx, s.dcEnv(), slug); err != nil {
		out = append(out, grKV{"warning", "removed, but the dossier's files or library copy were not updated: " + dcErrText(err)})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// diAny is a decoded history value as the dumper takes it.
func diAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		o := grObj{}
		for _, k := range sortedKeys(x) {
			o = append(o, grKV{k, diAny(x[k])})
		}
		return o
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = diAny(e)
		}
		return out
	case float64:
		if x == float64(int64(x)) {
			return int64(x)
		}
	}
	return v
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

func (s *Server) dossierItemHistory(w http.ResponseWriter, r *http.Request) {
	var id int64
	if _, err := fmt.Sscan(pyLastQ(r, "id", ""), &id); err != nil || id <= 0 {
		nwBad(w, r, http.StatusBadRequest, "say which item (id)")
		return
	}
	target := "item"
	if pyLastQ(r, "target", "") == "sighting" {
		target = "sighting"
	}
	hist, err := dossierchat.History(r.Context(), s.Pool, target, id)
	if err != nil {
		anServerErr(w, err)
		return
	}
	list := []any{}
	for _, e := range hist {
		var before, after any
		if e.Before != nil {
			before = diAny(e.Before)
		}
		if e.After != nil {
			after = diAny(e.After)
		}
		list = append(list, grObj{{"action", e.Action}, {"by", e.By}, {"by_you", dossierchat.ByYou(e.By)},
			{"at", e.At.UTC().Format(time.RFC3339)}, {"before", before}, {"after", after}})
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"history", list}})
}

func (s *Server) dossierItemGeocode(w http.ResponseWriter, r *http.Request) {
	place, country := cutRunes(pyLastQ(r, "place", ""), 300), cutRunes(pyLastQ(r, "country", ""), 80)
	if dossierchat.Geocode == nil || strings.TrimSpace(place+country) == "" {
		nwWriteJSON(w, r, http.StatusOK, grObj{{"found", false}})
		return
	}
	p, err := dossierchat.Geocode(r.Context(), s.Pool, place, country)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if p == nil {
		nwWriteJSON(w, r, http.StatusOK, grObj{{"found", false}, {"why", "not among the places already looked up; " +
			"type the coordinates, or leave them empty and `dixie geocode` looks the place up later"}})
		return
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"found", true}, {"lat", p.Lat}, {"lon", p.Lon}, {"label", p.Label},
		{"precision", p.Precision}, {"source", p.Source}})
}

// ---------------------------------------------------------------- import jobs attached when done

// dossierAttachJobs gives the items whose import (a link imported, a file uploaded) has finished their document.
// It answers whether any changed (the dossier's files are then rewritten).
func (s *Server) dossierAttachJobs(ctx context.Context, items []*dossierchat.Item) bool {
	changed := false
	for _, it := range items {
		if it.DocumentID != nil || it.Meta["job"] == nil {
			continue
		}
		var job int64
		if _, err := fmt.Sscan(fmt.Sprint(it.Meta["job"]), &job); err != nil || job <= 0 {
			continue
		}
		var j addJobRow
		err := s.Pool.QueryRow(ctx, `SELECT j.id, j.kind, j.status, j.args, j.result, j.progress, j.error, j.created_at, p.status,
			p.result, p.progress, p.error FROM jobs j LEFT JOIN jobs p ON p.id = (j.args->'upload'->>'process_job')::bigint
			WHERE j.id=$1`, job).Scan(&j.id, &j.kind, &j.status, &j.args, &j.result, &j.progress, &j.jerr, &j.createdAt,
			&j.pStatus, &j.pResult, &j.pProgres, &j.pErr)
		if err != nil {
			continue
		}
		o := addJob(j)
		var doc any
		var status string
		for _, kv := range o {
			switch kv.K {
			case "doc_id":
				doc = kv.V
			case "status":
				status, _ = kv.V.(string)
			}
		}
		it.Meta["job_status"] = status
		if doc == nil {
			continue
		}
		var d int64
		if _, err := fmt.Sscan(nwStrOf(doc), &d); err != nil || d <= 0 {
			continue
		}
		if _, err := s.Pool.Exec(ctx, `UPDATE dossier_items SET document_id=$2, meta = meta || '{"attached": true}'::jsonb
			WHERE id=$1 AND document_id IS NULL`, it.ID, d); err == nil {
			it.DocumentID = &d
			s.Pool.QueryRow(ctx, "SELECT title FROM documents WHERE id=$1", d).Scan(&it.DocTitle)
			changed = true
		}
	}
	return changed
}

// ---------------------------------------------------------------- the view's section

func diWhen(t time.Time) string { return t.UTC().Format("2 Jan 2006 15:04") }

// dossierItemsHTML is the "Notes and additions" section of the dossier view (with the Add menu's dialogs).
func (s *Server) dossierItemsHTML(ctx context.Context, slug, t string) (string, error) {
	items, err := dossierchat.Items(ctx, s.Pool, slug)
	if err != nil {
		return "", err
	}
	if s.dossierAttachJobs(ctx, items) {
		dossierchat.DoRefresh(ctx, s.dcEnv(), slug)
	}
	tq := "t=" + clH(t)
	var b strings.Builder
	fmt.Fprintf(&b, `<section class="items" id="items" aria-labelledby="items-h"><div class="chats-head"><h2 id="items-h">Notes and additions</h2>`+
		`<span class="k" id="items-n">%d item(s) · added by hand or by an agent · each records who added it and when</span></div>`, len(items))
	if len(items) == 0 {
		b.WriteString(`<p class="k items-empty">Nothing added yet. Use <b>Add</b> above for a note, a sighting entered by hand, a link or a file, ` +
			`or “Add to dossier” on a news item, a reader passage, a sighting or a chat answer.</p>`)
	}
	data := []any{}
	for _, it := range items {
		b.WriteString(s.dossierItemCard(it, tq))
		data = append(data, diItemObj(it))
	}
	b.WriteString(`</section>`)
	cfg := grObj{{"slug", slug}, {"items", data}, {"precisions", dossierchat.Precisions}, {"confidences", dossierchat.Confidences}}
	b.WriteString(`<script id="dxi-data" type="application/json">` + strings.ReplaceAll(pyDumpsC(cfg, false), "</", `<\/`) + `</script>`)
	b.WriteString(webassets.Get("dossier_items.html"))
	return b.String(), nil
}

// dossierItemCard is one item's card.
func (s *Server) dossierItemCard(it *dossierchat.Item, tq string) string {
	var b strings.Builder
	cls := "card chat item k-" + it.Kind
	if it.IsManual() {
		cls += " manual"
	}
	fmt.Fprintf(&b, `<article class="%s" id="item-%d" data-id="%d"><div class="chead">`, cls, it.ID, it.ID)
	label := dossierchat.KindLabel[it.Kind]
	if it.IsManual() {
		label = "Sighting entered by hand"
	}
	fmt.Fprintf(&b, `<span class="pill kind">%s</span>`, H(label))
	if dossierchat.ByYou(it.AddedBy) {
		b.WriteString(`<span class="pill ok by" title="you added this by hand">added by you</span>`)
	} else {
		fmt.Fprintf(&b, `<span class="pill info by" title="an agent added this (with your approval)">added by %s · agent</span>`, H(it.AddedBy))
	}
	if it.Kind == "sighting" && !it.IsManual() {
		b.WriteString(`<span class="pill muted" title="a sighting extracted from a library document">extracted</span>`)
	}
	fmt.Fprintf(&b, `<time datetime="%s" title="added %s UTC">%s</time>`, it.AddedAt.UTC().Format(time.RFC3339), H(diWhen(it.AddedAt)),
		it.AddedAt.UTC().Format("2 Jan 2006"))
	if it.UpdatedAt != nil {
		by := "you"
		if !dossierchat.ByYou(it.UpdatedBy) {
			by = it.UpdatedBy
		}
		fmt.Fprintf(&b, `<span class="k edited" title="edited %s UTC by %s">edited %s</span>`, H(diWhen(*it.UpdatedAt)), H(by),
			it.UpdatedAt.UTC().Format("2 Jan 2006"))
	}
	b.WriteString(`</div>`)
	if it.Title != "" {
		fmt.Fprintf(&b, `<h3 class="q">%s</h3>`, H(it.Title))
	}
	var src []string
	if it.Source != "" {
		src = append(src, H(it.Source))
	}
	if it.Date != "" {
		src = append(src, H(it.Date))
	}
	if it.Kind == "passage" || it.Kind == "file" || (it.Kind == "link" && it.DocumentID != nil) {
		if it.DocumentID != nil {
			d := it.DocTitle
			if d == "" {
				d = fmt.Sprintf("doc %d", *it.DocumentID)
			}
			if d == it.Title { // the title says it already
				d = ""
			}
			if it.PageLabel != "" {
				d = strings.TrimPrefix(d+", p. "+it.PageLabel, ", ")
			}
			if d != "" {
				src = append(src, H(d))
			}
		} else if st, _ := it.Meta["job_status"].(string); st != "" {
			src = append(src, "import "+H(st))
		} else if it.Meta["job"] != nil {
			src = append(src, "importing into the library…")
		}
	}
	if len(src) > 0 {
		b.WriteString(`<p class="k src">` + strings.Join(src, " · ") + `</p>`)
	}
	switch {
	case it.Manual != nil:
		m := it.Manual
		fmt.Fprintf(&b, `<div class="ans"><p>%s</p></div><dl class="kv">`, strings.ReplaceAll(H(m.Description), "\n", "<br>"))
		when := m.Date
		if when == "" {
			when = "undated"
		}
		if m.DatePrecision != "" && m.DatePrecision != "day" && m.Date != "" {
			when += " (" + m.DatePrecision + ")"
		}
		if m.Time != "" {
			when += ", " + m.Time
		}
		place := dossierchat.PlaceText(m.Place, m.Country)
		rows := [][2]string{{"when", H(when)}, {"where", H(place)}}
		if m.Lat != nil {
			rows = append(rows, [2]string{"placed", fmt.Sprintf(`<span class="mono">%.4f, %.4f</span> · %s`, *m.Lat, *m.Lon, H(m.GeoPrecision))})
		} else {
			rows = append(rows, [2]string{"placed", `<span class="k">not yet (dixie geocode looks the place up)</span>`})
		}
		cit := H(m.Citation)
		if dossierchat.ValidURL(m.Citation) {
			cit = `<a href="` + H(m.Citation) + `" rel="noreferrer" target="_blank">` + H(m.Citation) + `</a>`
		}
		rows = append(rows, [][2]string{{"witnesses", H(m.Witnesses)}, {"shape", H(m.Shape)}, {"duration", H(m.Duration)},
			{"source", cit}, {"confidence", H(m.Confidence)}}...)
		for _, kv := range rows {
			if kv[1] != "" {
				fmt.Fprintf(&b, `<dt>%s</dt><dd>%s</dd>`, kv[0], kv[1])
			}
		}
		b.WriteString(`</dl>`)
	case it.Kind == "passage":
		fmt.Fprintf(&b, `<blockquote class="quote">%s</blockquote>`, strings.ReplaceAll(H(it.Body), "\n", "<br>"))
		if it.Meta["quote_found"] == false {
			b.WriteString(`<p class="k">The quote was not found on the page as given.</p>`)
		}
	case it.Body != "":
		fmt.Fprintf(&b, `<div class="ans body"><p>%s</p></div>`, strings.ReplaceAll(strings.ReplaceAll(H(it.Body), "\n\n", "</p><p>"), "\n", "<br>"))
	}
	if len(it.Tags) > 0 {
		b.WriteString(`<p class="tags">`)
		for _, tg := range it.Tags {
			fmt.Fprintf(&b, `<a class="tag" href="/notes?tag=%s&amp;%s">#%s</a> `, H(tg), tq, H(tg))
		}
		b.WriteString(`</p>`)
	}
	fmt.Fprintf(&b, `<div class="note"%s><h4>Note</h4><p class="ntext">%s</p></div>`, map[bool]string{true: " hidden", false: ""}[it.Note == ""],
		strings.ReplaceAll(H(it.Note), "\n", "<br>"))
	b.WriteString(`<div class="cacts">`)
	if h := dossierchat.ItemHref(it); h != "" {
		sep := "?"
		if strings.Contains(h, "?") {
			sep = "&amp;"
		}
		what := map[string]string{"sighting": "Open in the Atlas", "passage": "Open the page", "file": "Open in the library",
			"link": "Open in the library", "news": "Open News"}[it.Kind]
		if what == "" {
			what = "Open"
		}
		fmt.Fprintf(&b, `<a class="btn ghost" href="%s%s%s">%s</a>`, H(h), sep, tq, what)
	}
	if it.URL != "" && dossierchat.ValidURL(it.URL) {
		fmt.Fprintf(&b, `<a class="btn ghost" href="%s" rel="noreferrer" target="_blank">%s</a>`, H(it.URL),
			map[bool]string{true: "Read the article", false: "Open the link"}[it.Kind == "news"])
	}
	b.WriteString(`<button type="button" class="btn ghost" data-act="edit" title="Change this item or your note on it">Edit</button>` +
		`<button type="button" class="btn ghost" data-act="history" aria-expanded="false" title="Show who changed this item and when">History</button>` +
		`<button type="button" class="btn ghost danger" data-act="remove" title="Take this item out of the dossier; its history is kept">Remove</button><span class="k st" aria-live="polite"></span></div>` +
		`<div class="hist" hidden></div></article>`)
	return b.String()
}
