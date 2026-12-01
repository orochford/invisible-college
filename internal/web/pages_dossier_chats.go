package web

// Chat answers filed into case dossiers (internal/dossierchat, table dossier_attachments):
//
//	GET  /dossier/chats/find?q=   the chat's picker: dossiers by title or slug, newest first
//	POST /dossier/chats/add       {message_id | conversation_id, slug | new_title, note?} -> {slug, label, ids, url, ...}
//	POST /dossier/chats/note      {id, note}
//	POST /dossier/chats/remove    {id}
//
// The writes need the token, JSON and this site's own page (jsonPostAnyType, as the dossier page's other
// writes). Each one rewrites the dossier's .md/.html/.json and its library document (dossierchat.Refresh) without
// a build. The dossier view shows the attachments after the generated part ("From research chats").

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"dixie/internal/dossierchat"
)

func (s *Server) registerDossierChats() {
	s.Handle("/dossier/chats/", http.HandlerFunc(s.dossierChatsRoute))
}

func (s *Server) dossierChatsRoute(w http.ResponseWriter, r *http.Request) {
	switch p := strings.TrimPrefix(r.URL.Path, "/dossier/chats/"); {
	case p == "find" && newsIsGet(r):
		s.dossierChatsFind(w, r)
	case p == "add" && r.Method == http.MethodPost:
		s.dossierChatsAdd(w, r)
	case p == "note" && r.Method == http.MethodPost:
		s.dossierChatsNote(w, r)
	case p == "remove" && r.Method == http.MethodPost:
		s.dossierChatsRemove(w, r)
	case p == "find" || p == "add" || p == "note" || p == "remove":
		stNoMethod(w)
	default:
		stNotFound(w)
	}
}

func (s *Server) dcEnv() dossierchat.Env {
	return dossierchat.Env{Pool: s.Pool, Workspace: s.Profile.Workspace, Models: s.chat().models(s), Worker: s.Worker, By: "web"}
}

// dcErrText is an error on one short line (a model server's HTML error page is not shown whole).
func dcErrText(err error) string {
	s := strings.Join(strings.Fields(err.Error()), " ")
	if i := strings.Index(s, "<"); i > 0 {
		s = strings.TrimRight(s[:i], " :")
	}
	return anCut(s, 240)
}

func (s *Server) dcSite() string { return s.Pool.Config().ConnConfig.Database }

// dcCheckOpts are the source-check settings of the add route (tests replace the host).
var dcCheckOpts = func(s *Server) dossierchat.CheckOpts { return dossierchat.CheckOpts{Site: s.dcSite()} }

func (s *Server) dossierChatsFind(w http.ResponseWriter, r *http.Request) {
	counts, err := dossierchat.Counts(r.Context(), s.Pool)
	if err != nil {
		anServerErr(w, err)
		return
	}
	list := []any{}
	for _, d := range dossierchat.Find(s.Profile.Workspace, r.URL.Query().Get("q"), 30) {
		list = append(list, grObj{{"slug", d.Slug}, {"label", d.Label}, {"chat_only", d.ChatOnly}, {"made", d.Made},
			{"reports", d.Reports}, {"chats", int64(counts[d.Slug])}})
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"dossiers", list}})
}

func dcInt(o *anObj, k string) (int64, bool) {
	if o == nil || !o.Has(k) {
		return 0, false
	}
	n, err := strconv.ParseInt(nwStrOf(o.Get(k)), 10, 64)
	return n, err == nil && n > 0 && n <= 1<<31-1
}

func dcStr(o *anObj, k string) string {
	if o == nil || !o.Has(k) || o.Get(k) == nil {
		return ""
	}
	return strings.TrimSpace(nwStrOf(o.Get(k)))
}

func (s *Server) dossierChatsAdd(w http.ResponseWriter, r *http.Request) {
	data := s.jsonPostAnyType(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, dsGuardMsg)
		return
	}
	ctx := r.Context()
	var atts []*dossierchat.Attachment
	var err error
	if mid, ok := dcInt(data, "message_id"); ok {
		var a *dossierchat.Attachment
		a, err = dossierchat.FromMessage(ctx, s.Pool, mid)
		if a != nil {
			atts = []*dossierchat.Attachment{a}
		}
	} else if cid, ok := dcInt(data, "conversation_id"); ok {
		atts, err = dossierchat.FromConversation(ctx, s.Pool, cid)
	} else {
		nwBad(w, r, http.StatusBadRequest, "say which answer (message_id) or conversation (conversation_id)")
		return
	}
	if err != nil {
		code := http.StatusBadRequest
		if !errors.Is(err, dossierchat.ErrNotAnswer) && !strings.HasPrefix(err.Error(), "no ") {
			anServerErr(w, err)
			return
		}
		nwBad(w, r, code, err.Error())
		return
	}
	to := dossierchat.Target{Slug: dcStr(data, "slug"), NewTitle: dcStr(data, "new_title")}
	if to.Slug == "" && to.NewTitle == "" {
		nwBad(w, r, http.StatusBadRequest, "pick a dossier or give a new one a title")
		return
	}
	res, err := dossierchat.Add(ctx, s.dcEnv(), to, atts, dcStr(data, "note"), "you", dcCheckOpts(s))
	if err != nil {
		if errors.Is(err, dossierchat.ErrNoDossier) || strings.HasPrefix(err.Error(), "nothing to add") ||
			strings.HasPrefix(err.Error(), "give the new") {
			nwBad(w, r, http.StatusBadRequest, err.Error())
			return
		}
		anServerErr(w, err)
		return
	}
	ids := []any{}
	for _, id := range res.IDs {
		ids = append(ids, id)
	}
	out := grObj{{"slug", res.Slug}, {"label", res.Label}, {"created", res.Created}, {"ids", ids},
		{"url", "/dossier/view/" + res.Slug + "#chats"}}
	if res.Refresh != nil {
		out = append(out, grKV{"warning", "added, but the dossier's files or library copy were not updated: " + dcErrText(res.Refresh)})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// dcChange runs a note change or a removal and rewrites the dossier.
func (s *Server) dcChange(w http.ResponseWriter, r *http.Request, do func(ctx context.Context, id int64, data *anObj) (string, error)) {
	data := s.jsonPostAnyType(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, dsGuardMsg)
		return
	}
	id, ok := dcInt(data, "id")
	if !ok {
		nwBad(w, r, http.StatusBadRequest, "say which attachment (id)")
		return
	}
	slug, err := do(r.Context(), id, data)
	if err != nil {
		anServerErr(w, err)
		return
	}
	if slug == "" {
		nwBad(w, r, http.StatusNotFound, "no such attachment")
		return
	}
	out := grObj{{"ok", true}, {"slug", slug}}
	if err := dossierchat.DoRefresh(r.Context(), s.dcEnv(), slug); err != nil {
		out = append(out, grKV{"warning", "saved, but the dossier's files or library copy were not updated: " + dcErrText(err)})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

func (s *Server) dossierChatsNote(w http.ResponseWriter, r *http.Request) {
	s.dcChange(w, r, func(ctx context.Context, id int64, data *anObj) (string, error) {
		note := dcStr(data, "note")
		if rs := []rune(note); len(rs) > 4000 {
			note = string(rs[:4000])
		}
		return dossierchat.SetNote(ctx, s.Pool, id, note)
	})
}

func (s *Server) dossierChatsRemove(w http.ResponseWriter, r *http.Request) {
	s.dcChange(w, r, func(ctx context.Context, id int64, _ *anObj) (string, error) {
		return dossierchat.Remove(ctx, s.Pool, id)
	})
}

// ---------------------------------------------------------------- the view's section

var dcBadge = map[string]string{"verified": "ok", "mismatch": "bad", "unchecked": "muted"}

// dossierChatsHTML is the "From research chats" section of the dossier view: one card per attachment.
func (s *Server) dossierChatsHTML(ctx context.Context, slug, t string) (string, int, error) {
	atts, err := dossierchat.List(ctx, s.Pool, slug)
	if err != nil || len(atts) == 0 {
		return "", 0, err
	}
	tq := "t=" + clH(t)
	var b strings.Builder
	fmt.Fprintf(&b, `<section class="chats" id="chats" aria-labelledby="chats-h"><div class="chats-head"><h2 id="chats-h">From research chats</h2>`+
		`<span class="k">%d answer(s) filed from the chat · copies made when added · citations checked by text matching</span></div>`, len(atts))
	for _, a := range atts {
		when := dossierchat.When(a)
		fmt.Fprintf(&b, `<article class="card chat" id="chat-%d" data-id="%d"><div class="chead"><time datetime="%s" title="added %s">%s</time>`,
			a.ID, a.ID, when.Format("2006-01-02T15:04:05Z"), H(a.AddedAt.UTC().Format("2006-01-02 15:04")), when.Format("2 Jan 2006"))
		if a.Agent != "" {
			fmt.Fprintf(&b, `<span class="pill info">%s</span>`, H(a.Agent))
		}
		if a.AddedBy != "" && a.AddedBy != "you" {
			fmt.Fprintf(&b, `<span class="pill muted" title="filed by the agent with add_to_dossier">filed by %s</span>`, H(a.AddedBy))
		}
		b.WriteString(`</div>`)
		fmt.Fprintf(&b, `<h3 class="q">%s</h3>`, H(dossierchat.Title(a)))
		if q := strings.TrimSpace(a.Question); q != "" && strings.Contains(q, "\n") || len([]rune(q)) > 140 {
			fmt.Fprintf(&b, `<details class="fullq"><summary title="Show the whole question that was asked">Full question</summary><p>%s</p></details>`,
				strings.ReplaceAll(H(q), "\n", "<br>"))
		}
		fmt.Fprintf(&b, `<div class="ans">%s</div>`, withToken(markdownToHTML(dossierchat.AnswerMarkdown(a)), t))
		if len(a.Citations) > 0 {
			b.WriteString(`<div class="cites"><h4>Citations</h4><ul>`)
			for _, c := range a.Citations {
				label := c.Title
				if c.Kind == "doc" {
					label = fmt.Sprintf("doc %d", c.Doc)
					if c.Page != "" {
						label += " p. " + c.Page
					}
				}
				if label == "" {
					label = c.URL
				}
				href := c.Href
				attrs := ` rel="noreferrer" target="_blank"`
				if strings.HasPrefix(href, "/") {
					href += map[bool]string{true: "&", false: "?"}[strings.Contains(href, "?")] + "t=" + t
					attrs = ""
				}
				fmt.Fprintf(&b, `<li><span class="pill dot %s" title="%s">%s</span> <a href="%s"%s>%s</a>`, dcBadge[c.Verdict], H(c.Why),
					H(c.Verdict), H(href), attrs, H(label))
				if c.Claim != "" {
					fmt.Fprintf(&b, `<span class="claim">%s</span>`, H(anCut(c.Claim, 240)))
				}
				b.WriteString(`</li>`)
			}
			b.WriteString(`</ul></div>`)
		}
		fmt.Fprintf(&b, `<div class="note"%s><h4>Note</h4><p class="ntext">%s</p></div>`, map[bool]string{true: " hidden", false: ""}[a.Note == ""],
			strings.ReplaceAll(H(a.Note), "\n", "<br>"))
		fmt.Fprintf(&b, `<form class="nedit" hidden><label class="k" for="n-%d">Note</label><textarea id="n-%d" rows="3" maxlength="4000">%s</textarea>`+
			`<div class="cacts"><button type="submit" class="btn" title="Save your note on this answer">Save note</button><button type="button" class="btn ghost" data-act="cancel" title="Close the note without saving">Cancel</button></div></form>`,
			a.ID, a.ID, H(a.Note))
		b.WriteString(`<div class="cacts">`)
		if h := dossierchat.ChatHref(a); h != "" {
			fmt.Fprintf(&b, `<a class="btn ghost" href="%s&amp;%s" title="Open the conversation this answer came from">Open in chat</a>`, H(h), tq)
		}
		fmt.Fprintf(&b, `<button type="button" class="btn ghost" data-act="note" title="Write or change your note on this answer">%s</button>`+
			`<button type="button" class="btn ghost danger" data-act="remove" title="Take this answer out of the dossier; the conversation stays in Chat">Remove</button><span class="k st" aria-live="polite"></span></div></article>`,
			map[bool]string{true: "Add note", false: "Edit note"}[a.Note == ""])
	}
	b.WriteString(`</section>`)
	return b.String(), len(atts), nil
}

const dcViewScript = `<dialog class="card dcconfirm" id="dcconfirm"><h3>Remove this answer from the dossier?</h3>
<p class="k">The copy, its citation checks and the note are deleted. The conversation itself stays in the chat.</p>
<div class="cacts"><button type="button" class="btn ghost" value="no" title="Keep the answer in the dossier">Cancel</button><button type="button" class="btn danger" value="yes" title="Remove the answer, its citation checks and the note">Remove</button></div></dialog>
<script>
(() => {
const T = new URLSearchParams(location.search).get("t") || "";
async function post(path, data) {
  const r = await fetch(path + "?t=" + encodeURIComponent(T), {method: "POST", headers: {"Content-Type": "application/json"}, body: JSON.stringify(data)});
  const j = await r.json().catch(() => ({error: "HTTP " + r.status}));
  if (!r.ok) throw new Error(j.error || "HTTP " + r.status);
  return j;
}
const dlg = document.getElementById("dcconfirm");
function ask() {
  return new Promise(res => {
    dlg.querySelectorAll("button").forEach(b => b.onclick = () => { dlg.close(); res(b.value === "yes"); });
    dlg.onclose = () => res(false); dlg.showModal(); dlg.querySelector("button").focus();
  });
}
document.querySelectorAll("article.chat").forEach(card => {
  const id = +card.dataset.id, st = card.querySelector(".st"), form = card.querySelector("form.nedit");
  const note = card.querySelector(".note"), nbtn = card.querySelector('[data-act="note"]');
  nbtn.onclick = () => { form.hidden = false; nbtn.hidden = true; form.querySelector("textarea").focus(); };
  form.querySelector('[data-act="cancel"]').onclick = () => { form.hidden = true; nbtn.hidden = false; };
  form.onsubmit = async e => {
    e.preventDefault(); const v = form.querySelector("textarea").value.trim(); st.textContent = "saving…";
    try {
      const r = await post("/dossier/chats/note", {id, note: v});
      note.querySelector(".ntext").textContent = v; note.hidden = !v; form.hidden = true; nbtn.hidden = false;
      nbtn.textContent = v ? "Edit note" : "Add note"; st.textContent = r.warning || "saved";
    } catch (err) { st.textContent = err.message; }
  };
  card.querySelector('[data-act="remove"]').onclick = async () => {
    if (!(await ask())) return;
    st.textContent = "removing…";
    try { await post("/dossier/chats/remove", {id}); card.remove();
      if (!document.querySelector("article.chat")) document.getElementById("chats")?.remove(); }
    catch (err) { st.textContent = err.message; }
  };
});
const h = location.hash.match(/^#chat-(\d+)$/);
if (h) document.getElementById("chat-" + h[1])?.classList.add("hl");
})();
</script>`
