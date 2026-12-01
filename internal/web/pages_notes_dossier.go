package web

// Reader highlights to dossiers from the Notes page: "Add to dossier" on one highlight, and "Add selected to
// dossier" for several. Both post to the reader's route, /dossier/items/add, with kind "passage" and a list of
// highlights in place of the reader's one:
//
//	POST /dossier/items/add {slug | new_title, kind: "passage", annotation_ids: [...], note?, tags?}
//	     -> {slug, label, created, id, ids, added, skipped, annotation_ids, skipped_ids, url, anchor, warning?}
//
// Each highlight becomes the item the reader's "Dossier" button makes ({kind: "passage", annotation_id}): the quote,
// the document and the page, with the link back to the page, added by you. A highlight already in the chosen
// dossier (as that highlight, or as the same quote on the same page) is skipped; when every one is, the answer is
// a 409 that says so and nothing is written. The Notes page also shows which dossiers each highlight is in.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"dixie/internal/dossierchat"
)

// ntMaxBulk is the most highlights one request adds.
const ntMaxBulk = 500

// ntInDossiersSQL: for each highlight, the dossiers that have it as a passage (the highlight itself, or the same
// quote on the same page added from a selection in the reader), first added first.
const ntInDossiersSQL = `SELECT a.id, i.dossier_slug FROM annotations a JOIN dossier_items i ON i.kind = 'passage'
	AND i.dossier_slug IS NOT NULL AND (i.annotation_id = a.id OR (i.annotation_id IS NULL AND i.document_id = a.document_id
	AND i.page_idx = a.page_idx AND a.quote <> '' AND btrim(i.body) = btrim(a.quote)))
WHERE a.id = ANY($1) GROUP BY a.id, i.dossier_slug ORDER BY a.id, min(i.added_at), i.dossier_slug`

// notesInDossiers answers, for the highlights given, the slugs of the dossiers each is already in.
func (s *Server) notesInDossiers(ctx context.Context, ids []int64) (map[int64][]string, error) {
	out := map[int64][]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx, ntInDossiersSQL, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var slug string
		if err := rows.Scan(&id, &slug); err != nil {
			return nil, err
		}
		out[id] = append(out[id], slug)
	}
	return out, rows.Err()
}

// dossierPassagesAdd adds reader highlights to one dossier (the Notes page), skipping those already in it.
func (s *Server) dossierPassagesAdd(w http.ResponseWriter, r *http.Request, data *anObj, to dossierchat.Target) {
	ctx := r.Context()
	var ids []int64
	seen := map[int64]bool{}
	for _, v := range anJlist(data.Get("annotation_ids")) {
		n, err := strconv.ParseInt(nwStrOf(v), 10, 64)
		if err != nil || n <= 0 {
			nwBad(w, r, http.StatusBadRequest, "annotation_ids must be highlight numbers")
			return
		}
		if !seen[n] {
			seen[n] = true
			ids = append(ids, n)
		}
	}
	if len(ids) == 0 {
		nwBad(w, r, http.StatusBadRequest, "no highlights to add")
		return
	}
	if len(ids) > ntMaxBulk {
		nwBad(w, r, http.StatusBadRequest, fmt.Sprintf("at most %d highlights at a time: select fewer", ntMaxBulk))
		return
	}
	// those already in the dossier (a new dossier has none)
	skip := map[int64]bool{}
	if to.NewTitle == "" {
		in, err := s.notesInDossiers(ctx, ids)
		if err != nil {
			anServerErr(w, err)
			return
		}
		for id, slugs := range in {
			for _, sl := range slugs {
				if sl == to.Slug {
					skip[id] = true
				}
			}
		}
	}
	var items []*dossierchat.Item
	var added, skipped []any
	for _, id := range ids {
		if skip[id] {
			skipped = append(skipped, id)
			continue
		}
		it, err := dossierchat.Prepare(ctx, s.Pool, dossierchat.ItemInput{Kind: "passage", AnnotationID: id,
			Note: dcStr(data, "note"), Tags: diStrs(data.Get("tags"))})
		if err != nil {
			diInputErr(w, r, err)
			return
		}
		items = append(items, it)
		added = append(added, id)
	}
	if len(items) == 0 {
		label := to.Slug
		if d, ok := dossierchat.ReadDossier(s.Profile.Workspace, to.Slug); ok && d.Label != "" {
			label = d.Label
		}
		msg := "that highlight is already in “" + label + "”"
		if len(skipped) > 1 {
			msg = fmt.Sprintf("all %d highlights are already in “%s”", len(skipped), label)
		}
		nwBad(w, r, http.StatusConflict, msg)
		return
	}
	res, err := dossierchat.AddItems(ctx, s.dcEnv(), to, items, "you")
	if err != nil {
		diInputErr(w, r, err)
		return
	}
	itemIDs := make([]any, len(res.IDs))
	for i, id := range res.IDs {
		itemIDs[i] = id
	}
	first := res.IDs[0]
	if skipped == nil {
		skipped = []any{}
	}
	out := grObj{{"slug", res.Slug}, {"label", res.Label}, {"created", res.Created}, {"id", first}, {"ids", itemIDs},
		{"added", len(items)}, {"skipped", len(skipped)}, {"annotation_ids", added}, {"skipped_ids", skipped},
		{"url", fmt.Sprintf("/dossier/view/%s#item-%d", res.Slug, first)}, {"anchor", fmt.Sprintf("#item-%d", first)}}
	var warn string
	switch n := len(skipped); {
	case n == 1:
		warn = "1 highlight was already in this dossier, so it was skipped."
	case n > 1:
		warn = fmt.Sprintf("%d highlights were already in this dossier, so they were skipped.", n)
	}
	if res.Refresh != nil {
		if warn != "" {
			warn += " "
		}
		warn += "Added, but the dossier's files or library copy were not updated: " + dcErrText(res.Refresh)
	}
	if warn != "" {
		out = append(out, grKV{"warning", warn})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// ntInHTML is a highlight's "In dossier “A”" / "In dossiers “A” and “B”" line (hidden when it is in none); the
// Notes page's script redraws it the same way after an add.
func ntInHTML(slugs []string, labels map[string]string, tq string) string {
	var links []string
	for _, sl := range slugs {
		l, ok := labels[sl]
		if !ok { // the dossier is gone
			continue
		}
		if l == "" {
			l = sl
		}
		links = append(links, fmt.Sprintf(`<a href="/dossier/view/%s?%s" data-slug="%s">“%s”</a>`, H(url.PathEscape(sl)), H(tq), H(sl), H(l)))
	}
	if len(links) == 0 {
		return `<span class="k indos" hidden></span>`
	}
	lead := "In dossier "
	if len(links) > 1 {
		lead = "In dossiers "
	}
	list := links[0]
	if n := len(links); n > 1 {
		list = strings.Join(links[:n-1], ", ") + " and " + links[n-1]
	}
	return `<span class="k indos">` + lead + list + `</span>`
}

// notesDossierJS: the Notes page's "Add to dossier" (one highlight) and "Add selected to dossier" (the ticked ones),
// with the shared picker (webassets/dossierpick.html).
const notesDossierJS = `<script>(() => {
  const pick = window.dossierPick, list = document.querySelector("ol.nl"); if (!pick || !list) return;
  const $ = s => document.getElementById(s), rows = () => [...list.querySelectorAll("li[data-ann]")];
  const tq = "t=" + encodeURIComponent(new URLSearchParams(location.search).get("t") || "");
  const esc = s => String(s ?? "").replace(/[&<>"]/g, c => ({"&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;"}[c]));
  const many = n => n === 1 ? "1 highlight" : n + " highlights";
  const cut = s => s.length > 300 ? s.slice(0, 300) + "…" : s;
  // "In dossier “A”" / "In dossiers “A” and “B”", as the server draws it
  function addIn(li, slug, label) {
    const sp = li.querySelector(".indos"); if (!sp) return;
    const have = [...sp.querySelectorAll("a[data-slug]")].map(a => [a.dataset.slug, a.textContent.replace(/^“|”$/g, "")]);
    if (!have.some(h => h[0] === slug)) have.push([slug, label]);
    const links = have.map(([s, l]) => '<a href="/dossier/view/' + encodeURIComponent(s) + "?" + esc(tq) + '" data-slug="' + esc(s) + '">“' + esc(l) + "”</a>");
    const all = links.length > 1 ? links.slice(0, -1).join(", ") + " and " + links[links.length - 1] : links[0];
    sp.innerHTML = (links.length > 1 ? "In dossiers " : "In dossier ") + all; sp.hidden = false;
  }
  function after(r) {
    for (const id of r.annotation_ids || []) { const li = list.querySelector('li[data-ann="' + id + '"]'); if (li) addIn(li, r.slug, r.label); }
    rows().forEach(li => { li.querySelector(".npick").checked = false; }); sync();
  }
  function send(lis) {
    const n = lis.length, a = lis[0];
    pick({heading: n === 1 ? "Add this highlight to a dossier" : "Add " + many(n) + " to a dossier",
      sub: n === 1 ? "The quote is copied in with the document and the page, and a link back to the page."
        : "Each quote is copied in with its document and page, and a link back to the page. Any already in the dossier you pick are skipped.",
      what: {title: "“" + cut(a.dataset.quote) + "”", meta: (a.dataset.meta || "") + (n === 2 ? ", and 1 more highlight" : n > 2 ? ", and " + (n - 1) + " more highlights" : "")},
      body: {kind: "passage", annotation_ids: lis.map(li => +li.dataset.ann)},
      done: r => (r.added === 1 ? "Highlight" : many(r.added)) + " added", after});
  }
  list.addEventListener("click", e => {
    const b = e.target.closest("[data-act=dos]"); if (!b) return;
    send([b.closest("li[data-ann]")]);
  });
  const all = $("nt-all"), go = $("nt-bulkadd"), selc = $("nt-selc");
  function sync() {
    const r = rows(), n = r.filter(li => li.querySelector(".npick").checked).length;
    selc.textContent = n ? many(n) + " selected" : "None selected";
    go.disabled = !n; all.checked = n > 0 && n === r.length; all.indeterminate = n > 0 && n < r.length;
  }
  list.addEventListener("change", e => { if (e.target.classList.contains("npick")) sync(); });
  all.onchange = () => { rows().forEach(li => { li.querySelector(".npick").checked = all.checked; }); sync(); };
  go.onclick = () => { const s = rows().filter(li => li.querySelector(".npick").checked); if (s.length) send(s); };
  sync();
})();</script>`
