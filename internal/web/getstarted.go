package web

// "Get started" on the dashboard: what a new or upgraded area still lacks (a chat model that works, the starter
// collection, news feeds, a first document), each with the one link or click that fixes it. An item goes away
// once it is done or dismissed; dismissals are kept per area (settings getstarted_dismissed[:conversation]).
//
// Also here: whether a model can run at all (a key for its hosted provider, or a local model that is installed),
// which the chat checks before a turn so that a missing key reads as a clear message with a link to System >
// Models rather than a provider error; and AdoptLocalModel, which makes a newly downloaded local model the
// default and the offline fallback where nothing better works.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"dixie/internal/agent"
	"dixie/internal/analyses"
	"dixie/internal/feedpack"
	"dixie/internal/llm"
	"dixie/internal/localmodels"
	"dixie/internal/modelcheck"
	"dixie/internal/paths"
)

// keyLabel is how the setup wizard names a key variable ("Hugging Face" for HF_TOKEN).
func keyLabel(env string) string { return modelcheck.KeyLabel(env) }

// ModelProblem says why ref cannot run on this install ("" = it can, as far as can be told without calling it).
func ModelProblem(ref llm.ModelRef) string { return modelcheck.Problem(ref) }

// ModelState is a model name as the chat would use it, resolved, and whether it can run.
type ModelState struct {
	Name    string // as set (an alias, a model string, local/<id>)
	Label   string // alias→model
	Problem string // "" = usable
}

func (m ModelState) OK() bool { return m.Problem == "" }

// defaultModelName is the area's default chat model: settings.default_model, else the profile's, else
// DIXIE_DEFAULT_MODEL (what an agent without its own model uses).
func (s *Server) defaultModelName(ctx context.Context) string {
	if v := strings.TrimSpace(s.getSetting(ctx, "default_model", "")); v != "" {
		return v
	}
	if v := s.chat().options().DefaultModel; v != "" {
		return v
	}
	return agent.DefaultModel()
}

func (s *Server) modelState(ctx context.Context, name string) ModelState {
	label, problem := modelcheck.State(ctx, s.Pool, name, agent.DefaultModel())
	return ModelState{Name: name, Label: label, Problem: problem}
}

// DefaultModelState is whether the area's default chat model can run.
func (s *Server) DefaultModelState(ctx context.Context) ModelState {
	return s.modelState(ctx, s.defaultModelName(ctx))
}

// fallbackState is whether the offline fallback (agent.EnvFallback, the "offline" alias) can run.
func (s *Server) fallbackState(ctx context.Context) ModelState {
	f := s.chat().options().Fallback
	alias := agent.EnvFallback().Alias
	if f != nil {
		alias = f.Alias
	}
	if alias == "" {
		return ModelState{Problem: "no offline model is set"}
	}
	var n int
	if s.Pool.QueryRow(ctx, "SELECT count(*) FROM model_aliases WHERE lower(alias)=lower($1)", alias).Scan(&n); n == 0 {
		return ModelState{Name: alias, Problem: "no " + alias + " alias"}
	}
	return s.modelState(ctx, alias)
}

// noModelText is the chat's answer when neither the model nor the offline fallback can run.
func noModelText(token string, m ModelState) string {
	return "**No chat model is ready yet.** The model this chat uses, `" + m.Label + "`, cannot run: " + m.Problem +
		".\n\nAdd a key, or download a model that runs on this computer, in [System → Models](" + Q(token, "/system/models") +
		"). Then send your question again."
}

// AdoptLocalModel is what follows the download of a local chat model (the setup wizard's "Download and use for
// chat", System > Models' Download): in every area, the model becomes the default chat model unless the default
// already works, and the offline fallback ("offline" alias) unless that already works. It returns what it did.
func AdoptLocalModel(ctx context.Context, servers []*Server, m localmodels.ChatModel) (string, error) {
	var setDef, setOff, kept []string
	for _, s := range servers {
		if s == nil {
			continue
		}
		title := s.Title
		if def := s.DefaultModelState(ctx); !def.OK() || def.Name == m.Ref() {
			if err := s.setSetting(ctx, "default_model", m.Ref()); err != nil {
				return "", err
			}
			setDef = append(setDef, title)
		} else {
			kept = append(kept, title+" ("+def.Label+")")
		}
		if off := s.fallbackState(ctx); !off.OK() {
			if _, err := s.Pool.Exec(ctx, `INSERT INTO model_aliases(alias, model, api_base, tool_mode, description) VALUES('offline',$1,NULL,$2,$3)
				ON CONFLICT (alias) DO UPDATE SET model=EXCLUDED.model, api_base=NULL, tool_mode=EXCLUDED.tool_mode,
				description=EXCLUDED.description`, m.Ref(), m.ToolMode(), "Local "+m.Label+" on this computer: "+roleWhat("offline")); err != nil {
				return "", err
			}
			setOff = append(setOff, title)
		}
	}
	var out []string
	if len(setDef) > 0 {
		out = append(out, m.Label+" is now the default chat model")
	}
	if len(kept) > 0 {
		out = append(out, "kept the working default in "+strings.Join(kept, ", "))
	}
	if len(setOff) > 0 {
		out = append(out, "it answers offline when the hosted model is down")
	}
	if len(out) == 0 {
		return m.Label + " is installed", nil
	}
	return strings.Join(out, "; "), nil
}

// ── the dashboard's "Get started" ───────────────────────────────────────────────────────────────────────────

type gsItem struct {
	ID, Title, Text, Action string // Action: HTML (a link or a form)
	Done                    bool
}

func (s *Server) gsDismissed(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	for _, id := range strings.Split(s.getSetting(ctx, s.settingKey("getstarted_dismissed"), ""), ",") {
		if id = strings.TrimSpace(id); id != "" {
			out[id] = true
		}
	}
	return out
}

func (s *Server) gsDismiss(ctx context.Context, ids ...string) error {
	d := s.gsDismissed(ctx)
	for _, id := range ids {
		d[id] = true
	}
	var l []string
	for id := range d {
		l = append(l, id)
	}
	sort.Strings(l)
	return s.setSetting(ctx, s.settingKey("getstarted_dismissed"), strings.Join(l, ","))
}

func gsPost(t, do, label, cls string, kv ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<form method="post" action="%s" class="inline"><input type="hidden" name="t" value="%s"><input type="hidden" name="do" value="%s">`,
		H(Q(t, "/getstarted")), H(t), H(do))
	for i := 0; i+1 < len(kv); i += 2 {
		fmt.Fprintf(&b, `<input type="hidden" name="%s" value="%s">`, H(kv[i]), H(kv[i+1]))
	}
	fmt.Fprintf(&b, `<button class="%s" type="submit">%s</button></form>`, H(cls), label)
	return b.String()
}

// gsItems is the checklist of this area, done or not (dismissed ones left out).
func (s *Server) gsItems(ctx context.Context, t string, docs int64) []gsItem {
	var items []gsItem
	m := s.DefaultModelState(ctx)
	text := "Chat and the agents use " + m.Label + ". It works."
	if !m.OK() {
		text = "Chat uses " + m.Label + ", but " + m.Problem + ". Add a key, or download a model that runs on this computer."
	}
	items = append(items, gsItem{ID: "model", Title: "Choose a chat model", Text: text, Done: m.OK(),
		Action: `<a class="btn" href="` + H(Q(t, "/system/models")) + `">System → Models</a>`})
	// documents imported while no model could run (or whose extraction failed) wait for their graph; shown only
	// while some do, and pointing at the model first when none is usable
	if n := s.pendingGraphDocs(ctx); n > 0 {
		it := gsItem{ID: "graphpending", Title: "Build the graph of waiting documents",
			Text: fmt.Sprintf("%s waiting for graph extraction: their people, places and links are not in the graph yet.", gsDocs(n))}
		if gm := s.modelState(ctx, "small"); gm.OK() {
			it.Action = gsPost(t, "graph", "Run now", "btn")
		} else {
			it.Text += " Choose a chat model first (" + gm.Problem + "); then run it from here."
			it.Action = `<a class="btn" href="` + H(Q(t, "/system/models")) + `">System → Models</a>`
		}
		items = append(items, it)
	}
	if paths.AppLayout() && s.Profile.Name == "invisible-college" {
		items = append(items, gsItem{ID: "starter", Title: "Install the starter collection",
			Text: "Public-domain disclosure records (US government releases) with their text, search index and extracted sightings.",
			Done: docs > 0, Action: `<a class="btn" href="` + H(Q(t, "/setup", "step", "starter")) + `">Install…</a>`})
	}
	if p := feedpack.Builtin(s.Profile.Name); !p.Empty() {
		n, _, err := feedpack.Count(ctx, s.Pool)
		items = append(items, gsItem{ID: "feeds", Title: "Subscribe to news feeds",
			Text: p.Title + ": " + p.Summary() + ". New items show on the News page, scored for relevance.",
			Done: err == nil && n > 0, Action: gsPost(t, "feeds", "Subscribe", "btn")})
	}
	items = append(items, gsItem{ID: "import", Title: "Import your first document",
		Text: "PDFs, scans, web pages, audio and video: they are read, indexed and searchable here.", Done: docs > 0,
		Action: `<a class="btn ghost" href="` + H(Q(t, "/add")) + `">Add…</a>`})
	return items
}

// pendingGraphDocs is the number of documents waiting for graph extraction (meta.graph_pending).
func (s *Server) pendingGraphDocs(ctx context.Context) int64 {
	var n int64
	s.Pool.QueryRow(ctx, "SELECT count(*) FROM documents WHERE meta ? 'graph_pending'").Scan(&n)
	return n
}

func gsDocs(n int64) string {
	if n == 1 {
		return "1 document is"
	}
	return N(n) + " documents are"
}

// getStartedHTML is the dashboard's card ("" when every item is done or dismissed).
func (s *Server) getStartedHTML(ctx context.Context, r *http.Request, t string, docs int64) string {
	dismissed := s.gsDismissed(ctx)
	if dismissed["all"] {
		return ""
	}
	var rows strings.Builder
	open, total := 0, 0
	for _, it := range s.gsItems(ctx, t, docs) {
		if dismissed[it.ID] {
			continue
		}
		total++
		if it.Done {
			fmt.Fprintf(&rows, `<li class="done" data-item="%s"><span class="tick" aria-hidden="true">✓</span><div><b>%s</b></div></li>`, H(it.ID), H(it.Title))
			continue
		}
		open++
		fmt.Fprintf(&rows, `<li data-item="%s"><span class="tick" aria-hidden="true"></span><div><b>%s</b><p>%s</p></div><div class="act">%s%s</div></li>`,
			H(it.ID), H(it.Title), H(it.Text), it.Action, gsPost(t, "dismiss", "Dismiss", "link", "item", it.ID))
	}
	if open == 0 {
		if f := flashHTML(r); f != "" { // what the last click did
			return `<section class="card getstarted">` + f + `</section>`
		}
		return ""
	}
	return `<section class="card getstarted" id="getstarted"><div class="gshead"><h2>Get started</h2><span class="note">` +
		fmt.Sprintf("%d of %d done", total-open, total) + `</span>` + gsPost(t, "hide", "Hide this", "link") + `</div>` + flashHTML(r) +
		`<ul class="gs">` + rows.String() + `</ul></section>`
}

// getStarted handles the card's buttons: POST /getstarted do=feeds|graph|dismiss|hide.
func (s *Server) getStarted(w http.ResponseWriter, r *http.Request) {
	if !postGuard(s, w, r) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", http.StatusMethodNotAllowed)
		}
		return
	}
	ctx := r.Context()
	switch r.PostForm.Get("do") {
	case "feeds":
		p := feedpack.Builtin(s.Profile.Name)
		if p.Empty() {
			redirect(w, r, "/", "!no default feeds for this research area")
			return
		}
		res, err := feedpack.Apply(ctx, s.Pool, p)
		if err != nil {
			redirect(w, r, "/", "!"+err.Error())
			return
		}
		homeCache.Delete(s)
		redirect(w, r, "/", res.String()+": the first items arrive within the hour")
	case "graph":
		a := analyses.Get("graph-pending")
		id, fresh, err := a.Queue(ctx, s.Pool, s.Profile.Workspace, "web")
		switch {
		case errors.Is(err, analyses.ErrBlocked):
			redirect(w, r, "/", "!no chat model is ready: choose one in System → Models first")
		case err != nil:
			redirect(w, r, "/", "!"+err.Error())
		case !fresh:
			redirect(w, r, "/", fmt.Sprintf("the graph extraction is already queued or running (job %d)", id))
		default:
			homeCache.Delete(s)
			redirect(w, r, "/", fmt.Sprintf("graph extraction queued (job %d); it runs in the background", id))
		}
	case "dismiss":
		id := r.PostForm.Get("item")
		if id == "" || strings.Contains(id, ",") {
			redirect(w, r, "/", "!nothing to dismiss")
			return
		}
		s.gsDismiss(ctx, id)
		redirect(w, r, "/", "")
	case "hide":
		s.gsDismiss(ctx, "all")
		redirect(w, r, "/", "")
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
	}
}
