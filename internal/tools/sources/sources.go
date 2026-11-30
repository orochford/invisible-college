// Package sources is the Source builder's tools (the stock agent "source-builder" in profile.toml): helping a
// researcher add a source the app does not support yet. source_probe looks at an address (robots.txt first, the
// honest User-Agent, nothing saved); source_subscribe, source_watch and integration_add set a source up and ask
// the researcher first (approval_default); source_record writes what was added into the library note "Sources
// added". None of them gets round a block: a site whose robots.txt asks programs to stay out is refused, and an
// HTTP 401/403/429 is reported, not retried. Go-only tools of the core module (blank-imported from
// cmd/dixie/tools_native.go).
package sources

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
	"dixie/internal/feedpack"
	"dixie/internal/linkimport"
)

//go:embed specs.json
var specsJSON []byte

var specs = agent.SpecsFromJSON(specsJSON)

// Names are the tools, in the order the agent uses them.
var Names = []string{"source_probe", "source_subscribe", "source_watch", "integration_add", "source_record"}

type toolFn func(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error)

func add(name string, needDB bool, fn toolFn) {
	spec, ok := specs[name]
	if !ok {
		panic("sources: no catalog entry for " + name)
	}
	agent.AddNative(agent.NativeTool{Spec: spec, New: func(env *agent.NativeEnv) agent.Executor {
		if needDB && env.DB == nil {
			return nil
		}
		return agent.NativeExact(func(ctx context.Context, call agent.Call) (string, error) {
			a, err := agent.PyArgs(spec, call)
			if err != nil {
				return "", err
			}
			return fn(ctx, env, call, a)
		})
	}})
}

func init() {
	add("source_probe", false, probeTool)
	add("source_subscribe", true, subscribeTool)
	add("source_watch", true, watchTool)
	add("integration_add", true, integrationAddTool)
	add("source_record", true, recordTool)
}

func cliEnv(env *agent.NativeEnv) *clijobs.Env {
	return &clijobs.Env{Pool: env.DB, Workspace: env.Workspace, Repo: env.Repo, WorkerURL: env.Worker, Embed: env.Models,
		Creatures: env.Has != nil && env.Has("creatures")}
}

func httpURL(u string) (string, error) {
	u = strings.TrimSpace(u)
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return "", agent.Errorf("give an http:// or https:// address")
	}
	return u, nil
}

// refuseBlocked is the error for an address robots.txt keeps programs out of (nil when allowed).
func refuseBlocked(ctx context.Context, u string) error {
	if ok, why := clijobs.RobotsAllowed(ctx, u); !ok {
		return agent.Errorf("not set up: %s (%s). The app does not get round a site's wishes: suggest reading it in a "+
			"browser, importing files the researcher downloads by hand, or asking the site for a feed, an API or a data export", why, u)
	}
	return nil
}

// ── source_probe ──────────────────────────────────────────────────────────────────────────────────────────

func probeTool(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	u, err := httpURL(a.Str("url", ""))
	if err != nil {
		return "", err
	}
	types := a.StrList("types")
	for _, t := range types {
		if !contains(linkimport.Types, t) {
			return "", agent.Errorf("unknown file type %q (known: %s)", t, strings.Join(linkimport.Types, ", "))
		}
	}
	p, err := clijobs.ProbeSource(ctx, u)
	if err != nil {
		return "", agent.Errorf("%s", err.Error())
	}
	return agent.Truncate(describe(p, types), agent.MaxOutput), nil
}

// describe words a probe for the model, ending with the way in it suggests.
func describe(p *clijobs.Probe, types []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Address: %s\n", p.URL)
	if p.Final != p.URL {
		fmt.Fprintf(&b, "After redirects: %s\n", p.Final)
	}
	fmt.Fprintf(&b, "User-Agent sent: %s\n", clijobs.UserAgent)
	if p.Robots != "" {
		fmt.Fprintf(&b, "robots.txt: %s\n", p.Robots)
	}
	switch p.Kind {
	case "blocked":
		fmt.Fprintf(&b, "BLOCKED: %s.\nDo not set up a feed, page watch or import for this address, and do not try another "+
			"route to the same pages (other user agents, proxies, unblocking services, archives used to get round it). "+
			"Tell the researcher, and suggest asking the site for a feed, an API or a data export, or downloading files "+
			"by hand and adding them on the Add page.\n", p.Title)
		return b.String()
	case "error":
		fmt.Fprintf(&b, "Could not read it: %s.\n", p.Title)
		return b.String()
	}
	if p.CType != "" {
		fmt.Fprintf(&b, "Content-Type: %s\n", p.CType)
	}
	way := ""
	switch p.Kind {
	case "feed":
		fmt.Fprintf(&b, "Kind: %s feed%s, %d item(s)\n", strings.ToUpper(p.Feed), titled(p.Title), p.ItemCount)
		for _, it := range p.Items {
			fmt.Fprintf(&b, "- %s\n", it)
		}
		way = "subscribe to this feed (source_subscribe)"
	case "page":
		fmt.Fprintf(&b, "Kind: web page%s\n", titled(p.Title))
		if len(p.Feeds) > 0 {
			b.WriteString("Feeds it advertises:\n")
			for _, f := range p.Feeds {
				fmt.Fprintf(&b, "- %s\n", f)
			}
		} else {
			b.WriteString("Feeds it advertises: none\n")
		}
		by := map[string]int{}
		for _, l := range p.Links {
			by[l.Type]++
		}
		if len(p.Links) > 0 {
			var parts []string
			for _, t := range append(append([]string{}, linkimport.Types...), "other") {
				if by[t] > 0 {
					parts = append(parts, fmt.Sprintf("%s %d", t, by[t]))
				}
			}
			fmt.Fprintf(&b, "Document links: %d (%s)\n", len(p.Links), strings.Join(parts, ", "))
		} else {
			b.WriteString("Document links: none\n")
		}
		if len(p.Hints) > 0 {
			b.WriteString("Links that may matter:\n")
			for _, h := range p.Hints {
				fmt.Fprintf(&b, "- [%s] %s %s\n", h.Kind, h.URL, quoteText(h.Text))
			}
		}
		if len(types) > 0 {
			match := regexp.MustCompile("(?i)" + linkimport.TypesMatch(types))
			var picked []string
			for _, l := range p.Links {
				if match.MatchString(l.URL) {
					picked = append(picked, l.URL)
				}
			}
			fmt.Fprintf(&b, "Dry run, types %s: a page watch would pick %d link(s) now", strings.Join(types, ", "), len(picked))
			b.WriteString(" (recorded as the baseline unless import_existing; only files added later are imported)\n")
			for i, l := range picked {
				if i == 20 {
					fmt.Fprintf(&b, "- … and %d more\n", len(picked)-20)
					break
				}
				fmt.Fprintf(&b, "- %s\n", l)
			}
		}
		switch {
		case len(p.Feeds) > 0:
			way = "subscribe to the advertised feed (source_subscribe with its address)"
			if len(p.Links) > 0 {
				way += "; the page's document links could also be watched (source_watch)"
			}
		case len(p.Links) > 0:
			way = "watch this page for new documents (source_watch, with the types it links to)"
		default:
			way = "no feed and no document links here: look at the 'links that may matter' (an API's docs → integration_add; a data download → fetch_files), or search for the site's feed or API"
		}
	case "file":
		fmt.Fprintf(&b, "Kind: downloadable file%s", titled(p.Title))
		if p.Size > 0 {
			fmt.Fprintf(&b, ", %s", size(p.Size))
		}
		b.WriteString("\n")
		if p.Head != "" {
			fmt.Fprintf(&b, "First lines:\n%s\n", p.Head)
		}
		way = "import it (fetch_files with a collection; dry_run first lists what would come down)"
	case "api":
		fmt.Fprintf(&b, "Kind: an API's answer (%s)\n", p.CType)
		if p.Head != "" {
			fmt.Fprintf(&b, "Start of the answer:\n%s\n", p.Head)
		}
		way = "find the API's documentation (terms, limits, keys), then describe it with integration_add so call_api can use it"
	}
	fmt.Fprintf(&b, "Suggested way in: %s.\n", way)
	b.WriteString("Check the site's terms before setting up automated access, and never send a key in a URL.\n")
	return b.String()
}

func titled(t string) string {
	if t == "" {
		return ""
	}
	return " “" + t + "”"
}

func quoteText(t string) string {
	if t == "" {
		return ""
	}
	return "(" + t + ")"
}

func size(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// ── source_subscribe ──────────────────────────────────────────────────────────────────────────────────────

func subscribeTool(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	u, err := httpURL(a.Str("url", ""))
	if err != nil {
		return "", err
	}
	if err := refuseBlocked(ctx, u); err != nil {
		return "", err
	}
	every, err := a.Int("every_minutes", 60)
	if err != nil {
		return "", err
	}
	id, title, feedURL, n, err := clijobs.NewsSubscribe(ctx, cliEnv(env), u, a.Str("folder", ""), max(5, every))
	if err != nil {
		return "", agent.Errorf("could not subscribe: %s", err.Error())
	}
	out := fmt.Sprintf("Subscribed to [%d] %s (%s): %d item(s) stored. It shows on the News page.", id, title, feedURL, n)
	rows, err := env.DB.Query(ctx, "SELECT coalesce(title, ''), coalesce(link, '') FROM rss_items WHERE feed_id=$1 ORDER BY id LIMIT 5", id)
	if err == nil {
		var first []string
		for rows.Next() {
			var t, l string
			if rows.Scan(&t, &l) == nil {
				first = append(first, "- "+t+" "+l)
			}
		}
		rows.Close()
		if len(first) > 0 {
			out += "\nFirst items:\n" + strings.Join(first, "\n")
		}
	}
	return out, nil
}

// ── source_watch ──────────────────────────────────────────────────────────────────────────────────────────

var (
	watchNameRx = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	nonAlnum    = regexp.MustCompile(`[^a-z0-9]+`)
)

// watchName makes a watch name from a page address ("aaro-mil-uap-cases"), as the Sources tab does.
func watchName(u string) string {
	u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	u = strings.TrimPrefix(u, "www.")
	n := strings.Trim(nonAlnum.ReplaceAllString(strings.ToLower(u), "-"), "-")
	if len(n) > 48 {
		n = strings.TrimRight(n[:48], "-")
	}
	if n == "" {
		n = "source"
	}
	return n
}

func watchTool(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	u, err := httpURL(a.Str("url", ""))
	if err != nil {
		return "", err
	}
	if len(u) > 2000 {
		return "", agent.Errorf("the address is too long")
	}
	name := strings.ToLower(strings.TrimSpace(a.Str("name", "")))
	if name == "" {
		name = watchName(u)
	}
	if !watchNameRx.MatchString(name) {
		return "", agent.Errorf("the name is a short lower-case word: letters, digits, dots, dashes (e.g. pursue)")
	}
	coll := strings.TrimSpace(a.Str("collection", ""))
	if coll == "" {
		coll = "Watched: " + name
	}
	if len([]rune(coll)) > 120 {
		return "", agent.Errorf("the collection name is too long")
	}
	types := a.StrList("types")
	if len(types) == 0 {
		types = linkimport.DefaultTypes
	}
	for _, t := range types {
		if !contains(linkimport.Types, t) {
			return "", agent.Errorf("unknown file type %q (known: %s)", t, strings.Join(linkimport.Types, ", "))
		}
	}
	every := 24.0
	if a.Has("every_hours") {
		f, err := strconv.ParseFloat(strings.TrimSpace(a.Str("every_hours", "")), 64)
		if err != nil || math.IsNaN(f) {
			return "", agent.Errorf("every_hours must be a number")
		}
		every = f
	}
	every = math.Max(1, math.Min(720, every))
	if err := refuseBlocked(ctx, u); err != nil {
		return "", err
	}
	p, err := clijobs.ProbeSource(ctx, u)
	if err != nil {
		return "", agent.Errorf("%s", err.Error())
	}
	switch p.Kind {
	case "blocked":
		return "", agent.Errorf("not set up: %s", p.Title)
	case "error":
		return "", agent.Errorf("not set up: could not read the page: %s", p.Title)
	case "feed":
		return "", agent.Errorf("this is a feed, not a page of documents: use source_subscribe")
	case "file", "api":
		return "", agent.Errorf("this is a single file, not a page of documents: import it with fetch_files")
	}
	match := linkimport.TypesMatch(types)
	rx := regexp.MustCompile("(?i)" + match)
	picked := 0
	for _, l := range p.Links {
		if match == "" || rx.MatchString(l.URL) {
			picked++
		}
	}
	importExisting := a.Bool("import_existing", false)
	var m any
	if match != "" {
		m = match
	}
	var id int64
	err = env.DB.QueryRow(ctx, `INSERT INTO feeds(name, url, collection, match, every_hours) VALUES($1,$2,$3,$4,$5)
		ON CONFLICT (name) DO NOTHING RETURNING id`, name, u, coll, m, every).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", agent.Errorf("there is a source named %s already: give this one another name", name)
	}
	if err != nil {
		return "", err
	}
	if !importExisting {
		if err := feedpack.MarkBaseline(ctx, env.DB, name); err != nil {
			return "", err
		}
	}
	out := fmt.Sprintf("Watching %s as %q (source %d), every %g hour(s), files of type %s into the collection %q. ", u, name, id,
		every, strings.Join(types, ", "), coll)
	if importExisting {
		out += fmt.Sprintf("Its first check imports the %d matching file(s) the page has now.", picked)
	} else {
		out += fmt.Sprintf("Its first check records the %d matching file(s) the page has now as the baseline; files added after "+
			"that are downloaded, imported and processed.", picked)
	}
	return out + " It shows on News → Sources, where “Check now” runs a check.", nil
}

// ── source_record ─────────────────────────────────────────────────────────────────────────────────────────

// RecordTitle is the library note the Source builder keeps its log in.
const RecordTitle = "Sources added"

var methods = []string{"feed", "page_watch", "dataset", "integration", "other"}

var now = time.Now

func recordTool(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	u := strings.TrimSpace(a.Str("url", ""))
	method := strings.ToLower(strings.TrimSpace(a.Str("method", "")))
	result := strings.TrimSpace(a.Str("result", ""))
	if u == "" || result == "" {
		return "", agent.Errorf("give the address and the first result")
	}
	if !contains(methods, method) {
		return "", agent.Errorf("method is one of %s", strings.Join(methods, ", "))
	}
	if env.Models == nil {
		return "", agent.Errorf("knowledge base unavailable")
	}
	key := "note://" + RecordTitle
	var text string
	err := env.DB.QueryRow(ctx, `SELECT coalesce(string_agg(p.text, E'\n' ORDER BY p.idx), '') FROM doc_pages p
		WHERE p.document_id = (SELECT id FROM documents WHERE source=$1 ORDER BY id DESC LIMIT 1)`, key).Scan(&text)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		text = "Sources added to the library by the Source builder, oldest first: the date, the address, how it was " +
			"added and the first result."
	}
	entry := fmt.Sprintf("## %s · %s · %s\n\n", now().Format("2006-01-02"), strings.ReplaceAll(method, "_", " "), u)
	if n := strings.TrimSpace(a.Str("name", "")); n != "" {
		entry += "Name: " + n + "\n\n"
	}
	entry += "First result: " + result + "\n"
	if n := strings.TrimSpace(a.Str("note", "")); n != "" {
		entry += "\nNote: " + n + "\n"
	}
	text = strings.TrimRight(text, "\n") + "\n\n" + entry
	by := call.Agent.Name
	if by == "" {
		by = "source-builder"
	}
	id, _, err := clijobs.IngestText(ctx, cliEnv(env), RecordTitle, key, text, []string{"sources-added"}, by, "note")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Recorded in the note %q (doc %d): %s, %s.", RecordTitle, id, strings.ReplaceAll(method, "_", " "), u), nil
}
