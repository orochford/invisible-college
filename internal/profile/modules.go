package profile

// Feature modules: which parts of the workbench a research area (profile) has. A profile lists them in
// profile.toml (`features = ["core", "sightings", "sky"]`); core is always on. This file is the one place that
// says which module each page route, job kind, schedule, shell command, tool and tool preset belongs to. The
// Python side reads the same map from dixie/modules.json, which TestModulesJSONIsCurrent keeps equal to this
// (regenerate it with `dixie debug modules > dixie/modules.json`).

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	Core      = "core"
	Sightings = "sightings"
	Sky       = "sky"
	Texts     = "texts"
	Creatures = "creatures"
	// UAPStats is the statistics tuned on UAP reports (report families, resemblance, flaps): they mean little on
	// other reports, so an area other than UAP leaves the module out.
	UAPStats = "uap-stats"
	// OSINT is the reconnaissance tools (subdomains, IP and DNS lookups, leak checks, username search) and the
	// stock "osint" agent: off in every area unless switched on (System → Research areas).
	OSINT = "osint"
)

// Module is one feature module, with the label and description the app shows.
type Module struct {
	Name, Label, About string
}

var Modules = []Module{
	{Core, "Core", "library and reader, add documents, search and dashboard, what's new, chat and agents, graph, timelines, dossiers, news feeds, System"},
	{Sightings, "Sightings", "the sightings table and its pages: review queue, atlas, trends, retellings; claims and disputes; events and geocoding"},
	{UAPStats, "UAP statistics", "statistics trained or tuned on UAP reports: report families, resemblance to explained families, flaps (needs sightings)"},
	{Sky, "Sky", "sky checks, Project Blue Book verdicts, the GEIPAN and NUFORC catalogues, the National Archives UAP records, official reference counts (AARO)"},
	{Texts, "Texts", "tools for esoteric texts: gematria and isopsephy"},
	{Creatures, "Creatures", "cryptozoology: the creature register and its pages, creature reports in the sighting extraction and news, the known-animal check and habitat context, the creature tools"},
	{OSINT, "OSINT", "reconnaissance tools for agents: subdomains, IP and reverse-IP lookups, web fingerprint, JavaScript secrets, leak check, email headers, username search, DNS and RDAP lookups, and the osint agent (web search, archives, Reddit and source checks stay in core)"},
}

// ModuleLabel is the module's display name ("" for an unknown module).
func ModuleLabel(name string) string {
	for _, m := range Modules {
		if m.Name == name {
			return m.Label
		}
	}
	return ""
}

// Routes maps every page and JSON route the Go server registers (the exact pattern passed to Server.Handle) to
// its module. TestEveryRouteHasAModule fails on a route missing here.
var Routes = map[string]string{
	"/": Core, "/search": Core, "/getstarted": Core, "/whatsnew": Core,
	"/library": Core, "/doc/": Core,
	"/add": Core, "/add/upload": Core, "/add/status": Core, "/add/check": Core, "/add/source": Core, "/add/url/list": Core, "/add/url/import": Core,
	"/chat": Core, "/chat/": Core,
	"/graph": Core, "/graph/communities": Core, "/graph/entity/": Core, "/graph/explore": Core, "/graph/explore/": Core,
	"/map": Core, "/map/": Core,
	"/timelines": Core,
	"/chronicle": Core, "/chronicle/": Core,
	"/claims": Sightings, "/claims/": Sightings,
	"/disputes": Sightings, "/disputes/": Sightings,
	"/dossier": Core, "/dossier/view/": Core, "/dossier/resolve": Core, "/dossier/build": Core, "/dossier/status": Core, "/dossier/chats/": Core,
	"/dossier/items/": Core, "/notes": Core, "/notes/": Core,
	"/news": Core, "/news/feeds": Core, "/news/items": Core, "/news/item/": Core, "/news/read-all": Core,
	"/news/add": Core, "/news/feed/": Core, "/news/refresh": Core, "/news/opml": Core, "/news/job/": Core,
	"/news/img/": Core, "/news/images": Core, "/news/tile/": Core, "/news/icon/": Core, "/news/feedicon/": Core,
	"/news/sources": Core, "/news/source": Core, "/news/source/": Core, "/news/pack": Core,
	"/system/agents": Core, "/system/agents/": Core, "/system/models": Core, "/system/tools": Core,
	"/system/rag": Core, "/system/jobs": Core, "/system/usage": Core,
	"/system/analyses": Core, "/system/analyses/download": Core, "/system/datasets": Core,
	"/system/mcp": Core, "/system/mcp/": Core,
	"/_go/health": Core, "/_go/nav": Core, "/geo/base/": Core,
	// the review queue is the sightings whose quote wasn't found on its page (or that have no place)
	"/review": Sightings, "/review/queue": Sightings, "/review/s/": Sightings,
	"/atlas": Sightings, "/atlas/api/": Sightings,
	"/trends": Sightings, "/trends/data": Sightings,
	"/flaps": UAPStats, "/flaps/": UAPStats,
	"/families": UAPStats, "/families/": UAPStats,
	"/resemblance": UAPStats, "/resemblance/list/": UAPStats,
	"/retellings": Sightings, "/retellings/": Sightings, "/incident": Sightings, "/incident/": Sightings, "/sighting/": Sightings,
	"/atlas/sky/": Sky, // a sighting's sky chart
	"/creatures":  Creatures, "/creatures/": Creatures,
	"/evidence": Creatures, "/evidence/": Creatures, // the physical evidence register
}

// NavSlugs maps the left menu's entries (data-slug in webassets/nav.html) to modules; entries not listed are core.
var NavSlugs = map[string]string{
	"review": Sightings, "atlas": Sightings, "trends": Sightings, "families": UAPStats, "flaps": UAPStats,
	"retellings": Sightings, "resemblance": UAPStats, "claims": Sightings, "disputes": Sightings,
	"creatures": Creatures, "evidence": Creatures,
}

// Commands maps the shell commands (dixie/cli.py build_parser; the Go ports in internal/clijobs) to modules.
var Commands = map[string]string{
	"import": Core, "fetch": Core, "urlimport": Core, "research": Core, "books": Core, "watch": Core, "news": Core, "export": Core,
	"backup": Core, "graph": Core, "graph-clean": Core, "graph-communities": Core, "graph-audit": Core, "embed-map": Core, "embed-map-describe": Core,
	"timeline": Core, "chronicle": Core, "claims": Sightings, "disputes": Sightings, "dossier": Core,
	"sightings": Sightings, "geocode": Sightings, "events": Sightings, "flaps": UAPStats, "families": UAPStats,
	"resemblance": UAPStats, "retellings": Sightings,
	// graph, sightings, places, sky checks and events on a collection: the sightings pipeline after an import
	"process":  Sightings,
	"skycheck": Sky, "catalog": Sky, "geipan": Sky, "refcounts": Sky, "skydata": Sky,
	// the creature register's own commands (Go only): the known-animal check, habitat context, graph merge
	"knownanimals": Creatures, "habitat": Creatures, "creature-graph": Creatures,
}

// JobKinds maps job kinds (Go executor and dixie/jobs_runner.py) to modules. news.sightings saves the items of
// feeds with an auto-collection as well as extracting sightings, so it is core; its sighting part is skipped
// where sightings is off (as with the news_sightings switch).
var JobKinds = map[string]string{
	"news.fetch": Core, "news.process": Core, "news.sightings": Core, "news.save": Core, "news.refresh": Core,
	"news.images": Core,
	"feeds.check": Core, "agent.run": Core, "backup.graph": Core, "dossier.build": Core, "cli": Core,
	"analyses.nightly": Core, "chronicle.cycle": Core,
}

// Schedules maps the scheduled kinds (jobs.Default) and the trigger loop to modules.
var Schedules = map[string]string{"feeds.check": Core, "news.fetch": Core, "backup.graph": Core, "triggers": Core,
	"analyses.nightly": Core, "chronicle.cycle": Core}

// Presets maps the agent tool presets (dixie/tools.py PRESETS) to modules.
var Presets = map[string]string{
	"read_only": Core, "kb_write": Core, "recon": Core, "models": Core, "integrations": Core, "verify": Core,
	"graph": Core, "graph_admin": Core, "osint": OSINT, "archives": Core, "jobs": Core, "board": Core,
	"analysis":  Sightings,
	"creatures": Creatures, "evidence": Creatures, "folklore": Creatures,
	"sources": Core,
}

// Tools maps the tools that are not core; every other tool (and every MCP tool) is core. A profile's plugin tools
// only show in that profile (dixie/tool_bridge.py).
var Tools = map[string]string{
	"sighting_search": Sightings, "sighting_stats": Sightings, "sighting_reprocess": Sightings, "sighting_add_manual": Sightings,
	"event_search": Sightings, "event_get": Sightings,
	"claim_lineage": Sightings, "disputes": Sightings,
	"sky_check":       Sky,
	"gematria":        Texts,
	"creature_search": Creatures, "creature_get": Creatures, "creature_link": Creatures,
	"creature_candidates": Creatures,
	"evidence_search":     Creatures, "evidence_get": Creatures, "evidence_add": Creatures,
	"tradition_search": Creatures, "tradition_add": Creatures,
	// reconnaissance: web_search, http_get, the archives, Reddit, social_lookup and the source checks stay core
	"subdomains": OSINT, "ip_info": OSINT, "reverse_ip": OSINT, "web_fingerprint": OSINT, "js_secrets": OSINT,
	"leak_check": OSINT, "email_headers": OSINT, "username_search": OSINT, "dns_lookup": OSINT, "rdap_lookup": OSINT,
}

// Agents maps the stock agents that belong to a module: where the module is off they are hidden like archived
// agents (not listed, not offered in Chat, not reachable with delegate), and come back when it is switched on.
var Agents = map[string]string{
	"osint": OSINT,
}

// Features is the set of modules a profile has; core is always in it.
type Features map[string]bool

// ParseFeatures checks the names and adds core. nil (no `features` key) is core alone.
func ParseFeatures(names []string) (Features, error) {
	f := Features{Core: true}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if ModuleLabel(n) == "" {
			known := make([]string, len(Modules))
			for i, m := range Modules {
				known[i] = m.Name
			}
			return nil, fmt.Errorf("unknown feature module %q (known: %s)", n, strings.Join(known, ", "))
		}
		f[n] = true
	}
	return f, nil
}

// Has reports whether module m is on ("" counts as core). A nil Features has every module: code that never set
// a profile's features keeps working as before.
func (f Features) Has(m string) bool {
	if f == nil || m == "" || m == Core {
		return true
	}
	return f[m]
}

// List is the modules in Modules order.
func (f Features) List() []string {
	var out []string
	for _, m := range Modules {
		if f.Has(m.Name) {
			out = append(out, m.Name)
		}
	}
	return out
}

// RouteModule is the module of a registered route pattern (core when unlisted).
func RouteModule(pattern string) string {
	if m, ok := Routes[pattern]; ok {
		return m
	}
	return Core
}

func lookup(m map[string]string, k string) string {
	if v, ok := m[k]; ok {
		return v
	}
	return Core
}

func CommandModule(cmd string) string  { return lookup(Commands, cmd) }
func JobKindModule(kind string) string { return lookup(JobKinds, kind) }
func ToolModule(name string) string    { return lookup(Tools, name) }
func PresetModule(name string) string  { return lookup(Presets, name) }
func AgentModule(name string) string   { return lookup(Agents, name) }

// RefuseCommand is the message for a command whose module is off in this profile, or nil.
func (p Profile) RefuseCommand(cmd string) error {
	if m := CommandModule(cmd); !p.Features.Has(m) {
		return fmt.Errorf("%s is part of the %s module, which is not enabled for the research area %q (features: %s)",
			cmd, ModuleLabel(m), p.Name, strings.Join(p.Features.List(), ", "))
	}
	return nil
}

// ModulesJSON is the map as dixie/modules.json holds it, for the Python side.
func ModulesJSON() []byte {
	mods := make([]map[string]string, len(Modules))
	for i, m := range Modules {
		mods[i] = map[string]string{"name": m.Name, "label": m.Label, "about": m.About}
	}
	out := map[string]any{
		"_comment":  "Generated from internal/profile/modules.go by `dixie debug modules`; do not edit by hand.",
		"modules":   mods,
		"routes":    Routes,
		"nav":       NavSlugs,
		"commands":  Commands,
		"job_kinds": JobKinds,
		"schedules": Schedules,
		"presets":   Presets,
		"tools":     Tools,
		"agents":    Agents,
		"requires":  Requires,
	}
	b, _ := json.MarshalIndent(out, "", "  ") // map keys come out sorted
	return append(b, '\n')
}
