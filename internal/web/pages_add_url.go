package web

// Import from a link on the Add page: POST /add/url/list says what an address is (one file, or a page linking to
// documents, listed with their types: clijobs.ListURL); POST /add/url/import queues the cli job
// `urlimport URL [--pick LINK ...] -c COLLECTION [-t TAG ...]` (download, unzip, import: clijobs/urlimport.go) and
// `process -c COLLECTION` behind it, as an upload with "process after import" does, so /add/status follows it in
// the same list. "Also watch this page" adds a Source (pages_sources.go) whose first check only records the
// page's links. Both POSTs use the JSON guard (token, origin, application/json); the address must be public.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"dixie/internal/jobs"
	"dixie/internal/linkimport"
)

func (s *Server) registerAddURL() {
	s.Handle("/add/url/list", http.HandlerFunc(s.addURLList))
	s.Handle("/add/url/import", http.HandlerFunc(s.addURLImport))
}

// addListURL is linkimport.List (internal/clijobs.ListURL).
func addListURL(ctx context.Context, u string) (*linkimport.Listing, error) {
	if linkimport.List == nil {
		return nil, linkimport.ErrNoLister
	}
	return linkimport.List(ctx, u)
}

func (s *Server) addURLList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	ctx := r.Context()
	u := anCut(nwStrip(data.Get("url")), 2000)
	why := "paste a link to a file or a page"
	if u != "" {
		why = newsPublicURL(ctx, u)
	}
	if why != "" {
		nwBad(w, r, http.StatusBadRequest, why)
		return
	}
	l, err := addListURL(ctx, u)
	if err != nil {
		nwBad(w, r, http.StatusUnprocessableEntity, anCut(err.Error(), 400))
		return
	}
	links := []any{}
	for _, k := range l.Links {
		links = append(links, grObj{{"url", k.URL}, {"name", k.Name}, {"ext", k.Ext}, {"type", k.Type},
			{"checked", contains(linkimport.DefaultTypes, k.Type)}})
	}
	nwWriteJSON(w, r, http.StatusOK, grObj{{"kind", l.Kind}, {"url", l.URL}, {"asked", u}, {"name", l.Name},
		{"title", l.Title}, {"size", l.Size}, {"content_type", l.CType}, {"links", links},
		{"default_collection", defaultURLCollection(l.URL)}, {"watch_name", sourceNameFor(l.URL)}})
}

// defaultURLCollection is the collection a link's files go into when none is given: "From aaro.mil".
func defaultURLCollection(u string) string {
	h := strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	h, _, _ = strings.Cut(h, "/")
	return "From " + strings.TrimPrefix(h, "www.")
}

// addURLStrings is a body list of strings: http(s) addresses only, at most n.
func addURLStrings(v any, n int) []string {
	l, _ := v.([]any)
	var out []string
	for _, x := range l {
		s := strings.TrimSpace(nwStrOf(x))
		if (strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")) && len(s) <= 2000 && !contains(out, s) {
			out = append(out, s)
		}
		if len(out) == n {
			break
		}
	}
	return out
}

// POST /add/url/import {url, kind, links?, collection?, tags?, title?, watch?: {name, every_hours, types}}
func (s *Server) addURLImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		stNoMethod(w)
		return
	}
	data := s.jsonPost(r)
	if data == nil {
		nwBad(w, r, http.StatusForbidden, newsGuardMsg)
		return
	}
	ctx := r.Context()
	u := anCut(nwStrip(data.Get("url")), 2000)
	why := "paste a link to a file or a page"
	if u != "" {
		why = newsPublicURL(ctx, u)
	}
	if why != "" {
		nwBad(w, r, http.StatusBadRequest, why)
		return
	}
	page := nwStrOf(data.Get("kind")) == "page"
	links := addURLStrings(data.Get("links"), 500)
	if page && len(links) == 0 {
		nwBad(w, r, http.StatusBadRequest, "tick at least one file to import")
		return
	}
	coll := anCut(strings.Join(pyFields(nwStrip(data.Get("collection"))), " "), 120)
	if coll == "" {
		coll = defaultURLCollection(u)
	}
	tags := []string{}
	for _, t := range pyFields(strings.ReplaceAll(nwStrip(data.Get("tags")), ",", " ")) {
		if strings.Trim(t, "#") != "" && len(tags) < 20 {
			tags = append(tags, strings.ToLower(strings.TrimLeft(t, "#")))
		}
	}
	name := anCut(nwStrip(data.Get("title")), 200)
	if name == "" {
		name = u
	}
	if page {
		name += fmt.Sprintf(" (%d file%s)", len(links), map[bool]string{true: "", false: "s"}[len(links) == 1])
	}
	// the watch first: a name that is taken is said before anything is queued
	var watch grObj
	if wd := anJobj(data.Get("watch")); page && wd != nil && anJtruthy(wd.Get("on")) {
		in, why := s.sourceInput(ctx, wd, true)
		if why == "" && in.url == nil {
			why = "the watch needs the page's address"
		}
		if why != "" {
			nwBad(w, r, http.StatusBadRequest, "watch: "+why)
			return
		}
		if c := nwStrip(wd.Get("collection")); c == "" {
			in.coll = &coll
		}
		id, ok, err := s.AddSource(ctx, *in.name, *in.url, *in.coll, *in.every, in.types, false)
		if err != nil {
			anServerErr(w, err)
			return
		}
		if !ok {
			nwBad(w, r, http.StatusConflict, "there is a source named "+*in.name+" already: give the watch another name")
			return
		}
		watch = grObj{{"id", id}, {"name", *in.name}, {"every_hours", *in.every}}
	}
	pid, err := s.addProcessJob(ctx, coll)
	if err != nil {
		anServerErr(w, err)
		return
	}
	argv := []string{"urlimport", u, "--collection", coll}
	for _, t := range tags {
		argv = append(argv, "--tag", t)
	}
	if page {
		for _, l := range links {
			argv = append(argv, "--pick", l)
		}
	}
	meta := addUploadMeta(name, &coll, tags, true, -1)
	meta["process_job"], meta["url"], meta["files"] = pid, u, len(links)
	id, err := s.queue().EnqueueOpts(ctx, "cli", map[string]any{"argv": argv, "upload": meta}, "web url import",
		jobs.Opts{MaxAttempts: 1})
	if err != nil {
		anServerErr(w, err)
		return
	}
	var at time.Time
	s.Pool.QueryRow(ctx, "SELECT created_at FROM jobs WHERE id=$1", id).Scan(&at)
	out := grObj{{"id", id}, {"at", epochOf(at)}, {"status", "queued"}, {"doc_id", nil}, {"message", ""}, {"name", name},
		{"collection", coll}, {"tags", tags}, {"process", true}, {"url", u}}
	if watch != nil {
		out = append(out, grKV{"watch", watch})
	}
	nwWriteJSON(w, r, http.StatusOK, out)
}

// addURLResult is a finished urlimport job in the upload list's terms: status, the first new document, a message.
func addURLResult(res *anObj) (string, any, string) {
	r := anJobj(res.Get("result"))
	files := anJlist(r.Get("imported"))
	c := map[string]int{}
	var doc any
	for _, f := range files {
		fo := anJobj(f)
		st := nwStrOf(fo.Get("status"))
		c[st]++
		if doc == nil && (st == "imported" || st == "duplicate") {
			doc = fo.Get("doc_id")
		}
	}
	failed := len(anJlist(r.Get("failed")))
	msg := fmt.Sprintf("%d imported, %d already in the library", c["imported"], c["duplicate"])
	if n := c["failed"] + c["unsupported"] + failed; n > 0 {
		msg += fmt.Sprintf(", %d failed", n)
	}
	switch {
	case c["imported"] > 0:
		return "done", doc, msg
	case c["duplicate"] > 0:
		return "duplicate", doc, msg
	}
	return "failed", nil, "nothing was imported: " + msg
}
