package web

// The reader's document actions (the "Document" menu in its header): whether the document has been graphed and
// what the graph took from it, "Build graph" (POST /doc/<id>/graph queues `graph --doc <id>`), and in an area with
// the sightings module the sightings found in it and "Re-extract sightings" (POST /doc/<id>/sightings queues
// `sightings --reprocess doc:<id>`). Both are cli jobs (System → Jobs); a second click while one runs does nothing.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"dixie/internal/analyses"
	"dixie/internal/modelcheck"
	"dixie/internal/profile"
)

const rdGLM = "huggingface/baseten/zai-org/GLM-5.3-Flash" // the sightings extraction model (clijobs.glmFast)

func rdDocArgv(id int64, what string) []string {
	if what == "graph" {
		return []string{"graph", "--doc", strconv.FormatInt(id, 10)}
	}
	return []string{"sightings", "--reprocess", "doc:" + strconv.FormatInt(id, 10)}
}

// rdDocJobState is the latest job of this action on this document (0 = none).
func (s *Server) rdDocJobState(ctx context.Context, id int64, what string) (int64, string) {
	b, _ := json.Marshal(rdDocArgv(id, what))
	var jid int64
	var st string
	s.Pool.QueryRow(ctx, "SELECT id, status FROM jobs WHERE kind='cli' AND args->'argv' = $1::jsonb ORDER BY id DESC LIMIT 1",
		string(b)).Scan(&jid, &st)
	return jid, st
}

func (s *Server) rdDocJob(w http.ResponseWriter, r *http.Request, id int64, what string) {
	back := fmt.Sprintf("/doc/%d", id)
	if !postGuard(s, w, r) {
		return
	}
	ctx := r.Context()
	if what == "sightings" && !s.Profile.Features.Has(profile.Sightings) {
		s.notServed(w, r)
		return
	}
	var one int
	if s.Pool.QueryRow(ctx, "SELECT 1 FROM documents WHERE id=$1", id).Scan(&one) != nil {
		rdPlain(w, http.StatusNotFound, fmt.Sprintf("no document %d", id))
		return
	}
	if jid, st := s.rdDocJobState(ctx, id, what); st == "queued" || st == "running" {
		redirect(w, r, back, fmt.Sprintf("already %s (job %d)", st, jid))
		return
	}
	model := "role:extraction" // what `graph --doc` uses (clijobs.runGraph)
	if what == "sightings" {
		model = rdGLM
	}
	if _, p := modelcheck.State(ctx, s.Pool, model, ""); p != "" {
		redirect(w, r, back, "!no chat model is ready: choose one in System → Models ("+p+")")
		return
	}
	jid, err := analyses.QueueArgv(ctx, s.Pool, rdDocArgv(id, what), "web")
	if err != nil {
		redirect(w, r, back, "!"+err.Error())
		return
	}
	label := map[string]string{"graph": "graph extraction", "sightings": "sighting extraction"}[what]
	redirect(w, r, back, fmt.Sprintf("%s queued (job %d); reload the page when it is done", label, jid))
}

// rdDocActions is the header's Document menu.
func (s *Server) rdDocActions(ctx context.Context, t string, id int64, flash string) string {
	var graphAt, pendingReason string
	var pending bool
	var nEnt, nRel, nSig int64
	s.Pool.QueryRow(ctx, `SELECT coalesce(meta->'graph'->>'at',''), meta ? 'graph_pending', coalesce(meta->'graph_pending'->>'reason','')
		FROM documents WHERE id=$1`, id).Scan(&graphAt, &pending, &pendingReason)
	s.Pool.QueryRow(ctx, `SELECT count(DISTINCT entity_id), count(DISTINCT relation_id) FROM evidence WHERE document_id=$1`, id).
		Scan(&nEnt, &nRel)
	form := func(what, label, tip, confirm string) string {
		c := ""
		if confirm != "" {
			c = ` onsubmit="return confirm(` + H(strconv.Quote(confirm)) + `)"`
		}
		return `<form method="post" action="` + H(Q(t, fmt.Sprintf("/doc/%d/%s", id, what))) + `"` + c + `><input type="hidden" name="t" value="` +
			H(t) + `"><button type="submit" title="` + H(tip) + `">` + H(label) + `</button></form>`
	}
	job := func(what string) string {
		jid, st := s.rdDocJobState(ctx, id, what)
		if jid == 0 {
			return ""
		}
		return ` <span class="k">last ` + H(what) + ` job: <a href="` + H(Q(t, "/system/jobs", "id", strconv.FormatInt(jid, 10))) + `">` +
			strconv.FormatInt(jid, 10) + `</a> ` + H(st) + `</span>`
	}
	modelOK := func(model string) bool { _, p := modelcheck.State(ctx, s.Pool, model, ""); return p == "" }
	var g string
	switch {
	case graphAt != "":
		g = fmt.Sprintf("Graphed %s: %s entities and %s relations come from this document.", graphAt[:min(10, len(graphAt))], N(nEnt), N(nRel))
	case pending:
		g = "Waiting for graph extraction"
		if pendingReason != "" {
			g += " (" + clipText(pendingReason, 120) + ")"
		}
		g += "."
		if nEnt > 0 {
			g += fmt.Sprintf(" %s entities come from it so far.", N(nEnt))
		}
	default:
		g = "Not graphed yet."
		if nEnt > 0 {
			g = fmt.Sprintf("%s entities and %s relations come from this document.", N(nEnt), N(nRel))
		}
	}
	var b string
	b += `<p><b>Graph.</b> ` + H(g) + job("graph") + `</p><p>`
	if _, st := s.rdDocJobState(ctx, id, "graph"); st == "queued" || st == "running" {
		b += `<button disabled title="A graph job for this document is queued or running">Graph extraction running…</button>`
	} else if !modelOK("role:extraction") {
		b += `<a href="` + H(Q(t, "/system/models")) + `">Choose a chat model</a> to build the graph.`
	} else if graphAt != "" {
		b += form("graph", "Rebuild graph", "Read this document again for the graph, in the background, and merge in what it finds", "Extract this document's graph again? What it adds is merged into the graph.")
	} else {
		b += form("graph", "Build graph", "Read this document for people, places and links, in the background, and add them to the graph", "")
	}
	b += `</p>`
	if nEnt+nRel > 0 {
		b += `<p><a href="` + H(Q(t, "/graph/explore", "doc", strconv.FormatInt(id, 10))) + `">Explore this document's graph</a></p>`
	}
	b += `<p><b>Map.</b> <a href="` + H(Q(t, "/map", "doc", strconv.FormatInt(id, 10))) + `">Show its passages on the embedding map</a>, among similar text.</p>`
	if s.Profile.Features.Has(profile.Sightings) {
		s.Pool.QueryRow(ctx, "SELECT count(*) FROM sightings WHERE document_id=$1", id).Scan(&nSig)
		b += `<p><b>Sightings.</b> ` + N(nSig) + ` reported sighting(s) from this document.` + job("sightings") + `</p><p>`
		if _, st := s.rdDocJobState(ctx, id, "sightings"); st == "queued" || st == "running" {
			b += `<button disabled title="A sightings job for this document is queued or running">Extraction running…</button>`
		} else if !modelOK(rdGLM) {
			b += `<a href="` + H(Q(t, "/system/models")) + `">Set up the extraction model</a> (a Hugging Face key) to re-extract sightings.`
		} else {
			b += form("sightings", "Re-extract sightings", "Find this document's sightings again in the background, replacing the current ones", "Extract this document's sightings again? They replace the ones it has now (links made by hand are kept).")
		}
		b += `</p>`
	}
	fl := ""
	if flash != "" {
		cls := "docflash"
		if flash[0] == '!' {
			flash, cls = flash[1:], "docflash err"
		}
		fl = `<span class="` + cls + `" role="status">` + H(flash) + `</span>`
	}
	open := ""
	if flash != "" {
		open = " open"
	}
	return fl + `<details class="docact"` + open + `><summary title="Build the graph or extract sightings for this document">Document ▾</summary><div class="box">` + b + `</div></details>`
}
