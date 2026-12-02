package library

// The library tools that reach outside services (were bridged to Python): news_subscribe and news_refresh
// (news_tools.py over rss.subscribe / rss.refresh), book_lookup (collection_tools.py, Open Library),
// sighting_reprocess (analysis_tools.py, sightings.reprocess_sighting) and enrich_entity (graph_tools.py,
// Wikidata).

import (
	"context"
	"dixie/internal/fetcherr"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"dixie/internal/clijobs"
	"dixie/internal/web"
)

func init() {
	add("news_subscribe", params("", "url!", "folder", "every_minutes"), newsSubscribeTool)
	add("news_refresh", params("", "feed"), newsRefreshTool)
	add("book_lookup", params("", "document_id", "isbn", "title", "author", "overwrite"), bookLookupTool)
	add("sighting_reprocess", params("", "sighting_id!", "reread"), sightingReprocessTool)
	add("enrich_entity", params("", "entity!", "wikidata_id", "link"), enrichEntityTool)
}

func newsSubscribeTool(ctx context.Context, t *tc, a *Args) (string, error) {
	u, err := a.Str("url", "")
	if err != nil {
		return "", err
	}
	folder, err := a.Str("folder", "")
	if err != nil {
		return "", err
	}
	every, err := a.Int("every_minutes", 60)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return "", toolErr("only http(s) URLs")
	}
	id, title, feedURL, n, err := clijobs.NewsSubscribe(ctx, t.jobsEnv(), u, folder, int(every))
	if err != nil {
		return "", toolErr("%s", newsErrText(err))
	}
	return fmt.Sprintf("subscribed to [%d] %s (%s): %d item(s) stored", id, title, feedURL, n), nil
}

// newsErrText is f"{type(exc).__name__}: {exc}" for the feed reader's errors (already worded "Name: message").
func newsErrText(err error) string {
	var pe *clijobs.PyError
	if errors.As(err, &pe) {
		return pe.Error()
	}
	if isFetchErr(err) {
		return fetcherr.Plain(err)
	}
	s := err.Error()
	if i := strings.Index(s, ": "); i > 0 && !strings.ContainsAny(s[:i], " '") {
		return s
	}
	return errTypeName(err) + ": " + s
}

func newsRefreshTool(ctx context.Context, t *tc, a *Args) (string, error) {
	feed, err := a.StrP("feed")
	if err != nil {
		return "", err
	}
	env := t.jobsEnv()
	env.NoSightings = t.env.Has != nil && !t.env.Has("sightings")
	var ids []int64
	if feed != nil && *feed != "" {
		id, ok, err := clijobs.FindNewsFeed(ctx, env, *feed)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", toolErr("no feed '%s'", *feed)
		}
		ids = []int64{id}
	}
	return clijobs.NewsRefresh(ctx, env, ids)
}

func bookLookupTool(ctx context.Context, t *tc, a *Args) (string, error) {
	doc, err := a.IntP("document_id")
	if err != nil {
		return "", err
	}
	isbn, err := a.Str("isbn", "")
	if err != nil {
		return "", err
	}
	title, err := a.Str("title", "")
	if err != nil {
		return "", err
	}
	author, err := a.Str("author", "")
	if err != nil {
		return "", err
	}
	var id int64
	if doc != nil {
		id = *doc
	}
	return clijobs.BookLookup(ctx, t.jobsEnv(), id, isbn, title, author, a.Bool("overwrite", false))
}

func sightingReprocessTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("sighting_id", 0)
	if err != nil {
		return "", err
	}
	env := t.jobsEnv()
	env.Graph = web.NewGraphFix(t.db(), nil) // the page re-read (internal/web's page fix)
	return clijobs.SightingReprocess(ctx, env, id, a.Bool("reread", false))
}

// ── enrich_entity: Wikidata ────────────────────────────────────────────────────────────────────────────────

// Wikidata's endpoints (tests point them at a fake).
var (
	WikidataAPI        = "https://www.wikidata.org/w/api.php"
	WikidataEntityData = "https://www.wikidata.org/wiki/Special:EntityData/"
)

type wdProp struct{ id, attr, rel, typ string }

// wikidataProps is graph_tools.WIKIDATA_PROPS, in its order: property -> (attr name, relation, target type).
var wikidataProps = []wdProp{{"P31", "instance_of", "", ""}, {"P569", "born", "", ""}, {"P570", "died", "", ""},
	{"P571", "founded", "", ""}, {"P856", "website", "", ""}, {"P27", "citizenship", "citizen_of", "place"},
	{"P108", "employer", "works_for", "org"}, {"P463", "member_of", "member_of", "org"},
	{"P102", "party", "member_of", "org"}, {"P39", "positions", "held_position", "concept"},
	{"P17", "country", "located_in", "place"}, {"P159", "headquarters", "located_in", "place"},
	{"P69", "educated_at", "educated_at", "org"}, {"P241", "military_branch", "member_of", "org"}}

type wdValue struct{ kind, v string }

type wdData struct {
	qid, label, description string
	labelNone               bool
	aliases                 []string
	wikipedia               string
	props                   []string // in wikidataProps order, those with values
	values                  map[string][]wdValue
}

// wikimediaUA is graph_tools.wikimedia_headers: Wikimedia's API policy wants contact details.
func wikimediaUA() (string, error) {
	c := strings.TrimSpace(os.Getenv("DIXIE_CONTACT"))
	if c == "" {
		return "", toolErr("Wikidata needs contact details in the User-Agent (Wikimedia API policy). " +
			"Set DIXIE_CONTACT=<your email or a URL> in .env and restart.")
	}
	return "DixieResearch/0.1 (personal research harness; " + c + ") python-httpx", nil
}

func wdGet(ctx context.Context, ua, u string) (int, map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("User-Agent", ua)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, &clijobs.PyError{Type: "ReadTimeout", Msg: err.Error()}
		}
		return 0, nil, &clijobs.PyError{Type: "ConnectError", Msg: err.Error()}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return 0, nil, &clijobs.PyError{Type: "ReadError", Msg: err.Error()}
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		if resp.StatusCode != 200 {
			return resp.StatusCode, nil, nil
		}
		return resp.StatusCode, nil, &clijobs.PyError{Type: "JSONDecodeError", Msg: "Expecting value: line 1 column 1 (char 0)"}
	}
	return resp.StatusCode, m, nil
}

func mget(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func mstr(v any) string { s, _ := v.(string); return s }

// wikidataLookup is graph_tools.wikidata_lookup: the entity (searched by name unless a Q-id is given), its
// claims for the WIKIDATA_PROPS and the labels of the items they name. nil: no match.
func wikidataLookup(ctx context.Context, name, qid string) (*wdData, error) {
	ua, err := wikimediaUA()
	if err != nil {
		return nil, err
	}
	if qid == "" {
		q := url.Values{"action": {"wbsearchentities"}, "search": {name}, "language": {"en"}, "limit": {"5"}, "format": {"json"}}
		_, m, err := wdGet(ctx, ua, WikidataAPI+"?"+q.Encode())
		if err != nil {
			return nil, err
		}
		hits, _ := m["search"].([]any)
		if len(hits) == 0 {
			return nil, nil
		}
		qid = mstr(mget(hits[0], "id"))
	}
	code, m, err := wdGet(ctx, ua, WikidataEntityData+qid+".json")
	if code != 200 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ent, ok := mget(m, "entities", qid).(map[string]any)
	if !ok {
		return nil, &clijobs.PyError{Type: "KeyError", Msg: "'" + qid + "'"}
	}
	claims, _ := ent["claims"].(map[string]any)
	d := &wdData{qid: qid, values: map[string][]wdValue{}}
	items := map[string]bool{}
	for _, p := range wikidataProps {
		cs, _ := claims[p.id].([]any)
		for _, c := range cs[:min(6, len(cs))] {
			v := mget(c, "mainsnak", "datavalue", "value")
			var val *wdValue
			switch x := v.(type) {
			case map[string]any:
				if id, ok := x["id"]; ok {
					val = &wdValue{"item", mstr(id)}
					items[mstr(id)] = true
				} else if tm, ok := x["time"]; ok {
					s := strings.TrimLeft(mstr(tm), "+")
					s, _, _ = strings.Cut(s, "T")
					val = &wdValue{"time", strings.ReplaceAll(s, "-00", "")}
				}
			case string:
				val = &wdValue{"str", x}
			}
			if val != nil {
				if _, ok := d.values[p.id]; !ok {
					d.props = append(d.props, p.id)
				}
				d.values[p.id] = append(d.values[p.id], *val)
			}
		}
	}
	labels := map[string]string{}
	ids := make([]string, 0, len(items))
	for id := range items {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for i := 0; i < len(ids); i += 50 {
		q := url.Values{"action": {"wbgetentities"}, "ids": {strings.Join(ids[i:min(len(ids), i+50)], "|")}, "props": {"labels"},
			"languages": {"en"}, "format": {"json"}}
		_, lm, err := wdGet(ctx, ua, WikidataAPI+"?"+q.Encode())
		if err != nil {
			return nil, err
		}
		es, _ := lm["entities"].(map[string]any)
		for k, v := range es {
			if l, ok := mget(v, "labels", "en", "value").(string); ok {
				labels[k] = l
			} else {
				labels[k] = k
			}
		}
	}
	for _, p := range d.props {
		for i, v := range d.values[p] {
			if v.kind == "item" {
				if l, ok := labels[v.v]; ok {
					d.values[p][i].v = l
				}
			}
		}
	}
	if l, ok := mget(ent, "labels", "en", "value").(string); ok {
		d.label = l
	} else {
		d.labelNone = true
	}
	d.description = mstr(mget(ent, "descriptions", "en", "value"))
	if as, ok := mget(ent, "aliases", "en").([]any); ok {
		for _, a := range as {
			if len(d.aliases) == 10 {
				break
			}
			d.aliases = append(d.aliases, mstr(mget(a, "value")))
		}
	}
	if u := mstr(mget(ent, "sitelinks", "enwiki", "url")); u != "" {
		d.wikipedia = u
	} else if w, ok := mget(ent, "sitelinks", "enwiki").(map[string]any); ok && len(w) > 0 {
		d.wikipedia = "https://en.wikipedia.org/wiki/" + strings.ReplaceAll(mstr(w["title"]), " ", "_")
	}
	return d, nil
}

func enrichEntityTool(ctx context.Context, t *tc, a *Args) (string, error) {
	ref, err := a.Str("entity", "")
	if err != nil {
		return "", err
	}
	qid, err := a.StrP("wikidata_id")
	if err != nil {
		return "", err
	}
	link := a.Bool("link", true)
	e, err := t.entityRef(ctx, ref, nil)
	if err != nil {
		return "", err
	}
	want := ""
	if qid != nil && *qid != "" {
		want = *qid
	} else if e.WikidataID != nil {
		want = *e.WikidataID
	}
	d, err := wikidataLookup(ctx, e.Name, want)
	if err != nil {
		return "", err
	}
	if d == nil {
		return "No Wikidata match for " + e.Name + ".", nil
	}
	attrKeys := []string{}
	attrs := map[string]any{}
	setAttr := func(k string, v any) {
		if _, ok := attrs[k]; !ok {
			attrKeys = append(attrKeys, k)
		}
		attrs[k] = v
	}
	if d.wikipedia != "" {
		setAttr("wikipedia", d.wikipedia)
	}
	byID := map[string]wdProp{}
	for _, p := range wikidataProps {
		byID[p.id] = p
	}
	for _, p := range d.props {
		vals := d.values[p]
		texts := make([]any, len(vals))
		for i, v := range vals {
			texts[i] = v.v
		}
		if len(texts) == 1 && p != "P31" && p != "P39" {
			setAttr(byID[p].attr, texts[0])
		} else {
			setAttr(byID[p].attr, texts)
		}
	}
	// GraphStore.update: description kept if set, aliases added, attrs merged, the Q-id stored
	desc := e.Description
	if desc == "" {
		desc = d.description
	}
	var add []string
	for _, al := range d.aliases {
		if n := gnorm(al); n != "" {
			add = append(add, n)
		}
	}
	aliases := gdedupe(append(append([]string{}, e.Aliases...), add...), gnorm(e.Name))
	attrJSON := pyDumpsOrdered(attrKeys, attrs)
	if _, err := t.db().Exec(ctx, "UPDATE entities SET name=coalesce($2,name), type=coalesce($3,type), description=coalesce($4,description), "+
		"aliases=$5, attrs = attrs || $6::jsonb, wikidata_id=coalesce($7,wikidata_id), updated_at=now() WHERE id=$1",
		e.ID, nil, nil, desc, aliases, attrJSON, d.qid); err != nil {
		return "", err
	}
	g := t.g()
	ne, err := g.get(ctx, e.ID)
	if err != nil {
		return "", err
	}
	if ne != nil {
		e = ne
	}
	var added []string
	if link {
		page := "https://www.wikidata.org/wiki/" + d.qid
		for _, p := range d.props {
			pr := byID[p]
			if pr.rel == "" {
				continue
			}
			vals := d.values[p]
			for _, v := range vals[:min(5, len(vals))] {
				if v.kind != "item" {
					continue
				}
				typ := pr.typ
				target, err := g.resolve(ctx, v.v, &typ)
				if err != nil {
					return "", err
				}
				if target == nil {
					if target, _, err = g.upsert(ctx, v.v, typ, nil, "", "wikidata"); err != nil {
						return "", err
					}
				}
				if target.ID == e.ID {
					continue
				}
				rid, created, err := g.link(ctx, e.ID, pr.rel, target.ID, "", nil, nil, nil, "wikidata")
				if err != nil {
					return "", err
				}
				if _, err := g.addEvidence(ctx, evidenceIn{RelationID: &rid, URL: &page, Quote: "Wikidata " + p, By: "wikidata"}); err != nil {
					return "", err
				}
				if created {
					added = append(added, pr.rel+"→"+v.v)
				}
			}
		}
	}
	label := d.label
	if d.labelNone {
		label = "None"
	}
	out := fmt.Sprintf("%s ↔ Wikidata %s (%s): %s", e.label(), d.qid, label, d.description)
	if len(attrKeys) > 0 {
		var parts []string
		for _, k := range attrKeys {
			if k != "wikipedia" {
				parts = append(parts, k+"="+pyStrValue(attrs[k]))
			}
		}
		out += "\nattrs: " + truncRunes(strings.Join(parts, ", "), 400)
	}
	if len(added) > 0 {
		out += "\nnew links: " + strings.Join(added, ", ")
	}
	return out, nil
}

// pyStrValue is str(v) for a string or a list of strings (repr of the items).
func pyStrValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = pyRepr(fmt.Sprint(e))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return fmt.Sprint(v)
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// pyDumpsOrdered is json.dumps of a dict built in this key order (strings and lists of strings).
func pyDumpsOrdered(keys []string, m map[string]any) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		kj, _ := json.Marshal(k)
		vj, _ := json.Marshal(m[k])
		b.Write(kj)
		b.WriteString(": ")
		b.Write(vj)
	}
	b.WriteByte('}')
	return b.String()
}
