package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/llm"
	"dixie/internal/rag"
)

// NativeTool is a tool implemented in Go: its catalog entry (the Python tool's, word for word: description,
// parameters, approval default, summary keys, source) and a constructor for its executor. Packages add theirs
// from init() with AddNative; Registry.UseNatives installs them over the bridged versions.
type NativeTool struct {
	Spec Spec
	// New builds the executor for one research area (env). Returning nil leaves the tool out (or bridged, if
	// the catalog has it) for that area.
	New func(env *NativeEnv) Executor
}

// NativeEnv is what a Go tool may use: one research area's database and services.
type NativeEnv struct {
	DB        *pgxpool.Pool
	Workspace string // the agents' workspace (resolved)
	Profile   string // research area name
	// PluginDirs are the profile's plugin folders (profile.toml plugins), absolute.
	PluginDirs []string
	Repo       string      // the checkout (config.FindRepo), "" when not found
	LLM        *llm.Client // model calls (with usage recorded)
	Models     rag.Models  // embeddings and reranking (the worker)
	Worker     string      // the worker's base URL ("" = none)
	// Registry is the registry being built (delegate runs sub-agents on it).
	Registry *Registry
	// Has reports whether a feature module is on for this area (nil = every module).
	Has func(module string) bool
	// Extra carries services a tool package installs for itself (e.g. the MCP manager), by key.
	Extra map[string]any
}

var (
	nativeMu sync.Mutex
	natives  = map[string]NativeTool{}
	// dynamic sources add tools whose names are known only at run time (MCP servers' tools).
	dynamic []func(ctx context.Context, env *NativeEnv) []NativeTool
)

// AddNative registers a Go tool (call from init()). A later AddNative of the same name wins.
func AddNative(t NativeTool) {
	nativeMu.Lock()
	defer nativeMu.Unlock()
	natives[t.Spec.Name] = t
}

// AddDynamic registers a source of tools listed at run time (e.g. the configured MCP servers' tools).
func AddDynamic(f func(ctx context.Context, env *NativeEnv) []NativeTool) {
	nativeMu.Lock()
	defer nativeMu.Unlock()
	dynamic = append(dynamic, f)
}

// Natives lists the registered Go tools, by name.
func Natives() []NativeTool {
	nativeMu.Lock()
	defer nativeMu.Unlock()
	out := make([]NativeTool, 0, len(natives))
	for _, t := range natives {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Spec.Name < out[j].Spec.Name })
	return out
}

// NativeSpec is the Go catalog entry of a native tool.
func NativeSpec(name string) (Spec, bool) {
	nativeMu.Lock()
	defer nativeMu.Unlock()
	t, ok := natives[name]
	return t.Spec, ok
}

// UseNatives installs the Go tools for one research area: each replaces the bridged tool of its name (keeping
// the catalog's enabled/approval overrides as loaded) or is added when the catalog lacks it. Call it before
// Keep, so feature modules filter Go tools too. It returns the names installed.
func (r *Registry) UseNatives(ctx context.Context, env *NativeEnv) []string {
	if env == nil {
		env = &NativeEnv{}
	}
	if env.Registry == nil {
		env.Registry = r
	}
	nativeMu.Lock()
	all := make([]NativeTool, 0, len(natives))
	for _, t := range natives {
		all = append(all, t)
	}
	dyn := append([]func(context.Context, *NativeEnv) []NativeTool(nil), dynamic...)
	nativeMu.Unlock()
	for _, f := range dyn {
		all = append(all, f(ctx, env)...)
	}
	var names []string
	for _, t := range all {
		if t.New == nil {
			continue
		}
		exec := t.New(env)
		if exec == nil {
			continue
		}
		spec := t.Spec
		if old, ok := r.Get(spec.Name); ok {
			spec.Enabled, spec.Approval = old.Enabled, old.Approval
			if spec.Group == "" {
				spec.Group = old.Group
			}
		} else {
			spec.Enabled = true
		}
		r.Register(spec, exec)
		names = append(names, spec.Name)
	}
	sort.Strings(names)
	return names
}

// IsNative reports whether a registered tool runs in Go.
func (r *Registry) IsNative(name string) bool {
	t, ok := r.Get(name)
	return ok && !t.Bridged
}

// ArgsInto decodes a call's arguments into v (a struct with json tags), with Python's wording for a bad
// argument: "bad arguments for <tool>: ...".
func ArgsInto(call Call, v any) error {
	raw := call.Args
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return Errorf("bad arguments for %s: %s", call.Name, err.Error())
	}
	return nil
}

// SpecsFromJSON reads catalog entries as scripts/gen_tool_specs.py writes them (a JSON list of Spec), by name.
// It panics on bad JSON: the file is embedded at build time.
func SpecsFromJSON(raw []byte) map[string]Spec {
	var list []Spec
	if err := json.Unmarshal(raw, &list); err != nil {
		panic("agent: bad tool specs: " + err.Error())
	}
	out := make(map[string]Spec, len(list))
	for _, s := range list {
		s.Enabled = true
		out[s.Name] = s
	}
	return out
}

// Args are a call's arguments as Python's handler gets them (json.loads), with the keyword checks Python's call
// makes: an argument the tool doesn't take, or a missing required one, is "bad arguments for <tool>: ...".
type Args map[string]any

// PyArgs decodes and checks a call's arguments against the tool's parameters (the Python handler's signature:
// every tool's parameters are its keyword arguments, in order, and the required ones have no default).
func PyArgs(spec Spec, call Call) (Args, error) {
	ordered, _ := PreviewArgs(string(call.Args))
	var params struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	json.Unmarshal(spec.Parameters, &params)
	for _, k := range ordered.Keys() {
		if _, ok := params.Properties[k]; !ok {
			return nil, Errorf("bad arguments for %s: %s() got an unexpected keyword argument '%s'", spec.Name, spec.Name, k)
		}
	}
	var missing []string
	for _, k := range params.Required {
		if _, ok := ordered.Get(k); !ok {
			missing = append(missing, "'"+k+"'")
		}
	}
	if len(missing) > 0 {
		list := missing[0]
		switch n := len(missing); {
		case n == 2:
			list = missing[0] + " and " + missing[1]
		case n > 2:
			list = strings.Join(missing[:n-1], ", ") + ", and " + missing[n-1]
		}
		plural := "argument"
		if len(missing) > 1 {
			plural = "arguments"
		}
		return nil, Errorf("bad arguments for %s: %s() missing %d required positional %s: %s", spec.Name, spec.Name,
			len(missing), plural, list)
	}
	out := Args{}
	dec := json.NewDecoder(strings.NewReader(string(call.Args)))
	dec.UseNumber()
	if len(call.Args) > 0 {
		dec.Decode((*map[string]any)(&out))
	}
	return out, nil
}

// Has reports whether the argument was given and not null (Python: `if x is not None`).
func (a Args) Has(k string) bool { v, ok := a[k]; return ok && v != nil }

// Str is a string argument (def when missing or null; other types as Python's str()).
func (a Args) Str(k, def string) string {
	v, ok := a[k]
	if !ok || v == nil {
		return def
	}
	if s, ok := v.(string); ok {
		return s
	}
	if n, ok := v.(json.Number); ok {
		return n.String()
	}
	return pyStr(v)
}

// Int is an integer argument (def when missing or null). A float is truncated (Python's int()); a string
// that isn't a number is an error, like int('x').
func (a Args) Int(k string, def int) (int, error) {
	v, ok := a[k]
	if !ok || v == nil {
		return def, nil
	}
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return int(i), nil
		}
		f, err := x.Float64()
		if err != nil {
			return def, err
		}
		return int(f), nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case string:
		var n json.Number = json.Number(strings.TrimSpace(x))
		if i, err := n.Int64(); err == nil {
			return int(i), nil
		}
		return def, Errorf("invalid literal for int() with base 10: %s", pyQuote(x))
	}
	return def, Errorf("int() argument must be a string, a bytes-like object or a real number, not '%s'", pyTypeName(v))
}

// Bool is a boolean argument by Python truthiness.
func (a Args) Bool(k string, def bool) bool {
	v, ok := a[k]
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// StrList is a list-of-strings argument (nil when missing, null or empty); a lone string is one item.
func (a Args) StrList(k string) []string {
	v, ok := a[k]
	if !ok || v == nil {
		return nil
	}
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			} else if e != nil {
				out = append(out, pyStr(e))
			}
		}
		return out
	case string:
		return []string{x}
	}
	return nil
}

func pyTypeName(v any) string {
	switch v.(type) {
	case []any:
		return "list"
	case map[string]any:
		return "dict"
	case string:
		return "str"
	case bool:
		return "bool"
	case nil:
		return "NoneType"
	}
	return "object"
}

// NativeExact is Native without the length cut: Python's tools.execute does not truncate, each tool cuts its
// own output (tools.truncate) where it does. Use it with Truncate inside the tool where the Python tool truncates.
func NativeExact(fn func(ctx context.Context, call Call) (string, error)) Executor {
	return ExecFunc(func(ctx context.Context, call Call) (Output, error) {
		out, err := fn(ctx, call)
		if err != nil {
			var te *ToolError
			if errors.As(err, &te) {
				return Output{OK: false, Output: "Error: " + te.Msg, Args: call.Args}, nil
			}
			return Output{OK: false, Output: "Error: " + PyErrName(err) + ": " + err.Error(), Args: call.Args}, nil
		}
		return Output{OK: true, Output: out, Args: call.Args}, nil
	})
}

// PyRepr is Python's repr() of a decoded JSON value.
func PyRepr(v any) string { return pyRepr(v) }

// PyTyped is an error that says which Python exception it stands for (its PyType, e.g. "KeyError").
type PyTyped interface{ PyType() string }

// PyErrName is type(exc).__name__ for an error: its PyType, else the Go type's name.
func PyErrName(err error) string {
	var pt PyTyped
	if errors.As(err, &pt) {
		return pt.PyType()
	}
	return errTypeName(err)
}

// Presets are the grant presets (tools.PRESETS), for a registry built without the Python catalog.
var Presets = map[string][]string{
	"read_only": {"search_knowledge", "list_documents", "list_tags", "list_collections", "collection_info",
		"read_document", "read_pages", "list_annotations", "search_annotations", "list_tasks", "get_task", "list_agents",
		"list_dir", "read_file", "sighting_search", "sighting_stats", "event_search", "event_get", "sky_check", "news_search",
		"news_feeds", "claim_lineage", "entity_timeline", "disputes"},
	"kb_write": {"save_note", "update_document", "ingest_url", "ingest_file", "annotate", "update_annotation",
		"move_to_collection", "book_lookup", "news_subscribe", "news_refresh", "news_save", "news_watch"},
	"recon":        {"web_search", "http_get", "dns_lookup", "rdap_lookup"},
	"models":       {"list_models", "ask_model", "decide"},
	"integrations": {"list_integrations", "read_integration_docs", "call_api"},
	"verify":       {"check_sources", "check_text", "check_page"},
	"graph": {"graph_add", "graph_link", "graph_entity", "graph_search", "graph_neighbors", "graph_path", "graph_timeline",
		"graph_crossref", "graph_extract", "enrich_entity", "graph_audit"},
	"graph_admin": {"graph_merge", "graph_delete", "graph_unlink", "graph_cleanup", "sighting_reprocess", "graph_split"},
	"osint": {"username_search", "archive_lookup", "archive_snapshots", "archive_save", "subdomains", "ip_info",
		"reverse_ip", "web_fingerprint", "js_secrets", "leak_check", "email_headers", "reddit_user", "reddit_search",
		"social_lookup"},
	"archives": {"archive_lookup", "archive_snapshots", "archive_save"},
	"jobs":     {"import_folder", "fetch_files", "deep_research"},
	"analysis": {"sighting_search", "sighting_stats", "event_search", "event_get", "sky_check", "case_dossier"},
	"board":    {"list_tasks", "get_task", "create_task", "update_task"},
}

// GoPresets are the presets of Go-only feature-module tools, which Python's tools.PRESETS doesn't have (so
// Presets stays equal to it); the registry and the profile agents' tool lists take them like the others, and
// profile.Presets gates them by module.
var GoPresets = map[string][]string{
	"creatures": {"creature_search", "creature_get", "creature_link", "creature_candidates"},
	"evidence":  {"evidence_search", "evidence_get", "evidence_add"},
	"folklore":  {"tradition_search", "tradition_add"},
	// the Source builder's tools (internal/tools/sources): look at an address, set a source up, record it
	"sources": {"source_probe", "source_subscribe", "source_watch", "integration_add", "source_record"},
}

func allPresets() map[string][]string {
	out := make(map[string][]string, len(Presets)+len(GoPresets))
	for k, v := range Presets {
		out[k] = v
	}
	for k, v := range GoPresets {
		out[k] = v
	}
	return out
}

// NativeRegistry is the registry without the Python worker: every Go tool and the presets (minus tools that have
// no Go version). Used when the tool bridge can't be reached.
func NativeRegistry(ctx context.Context, env *NativeEnv) *Registry {
	r := NewRegistry()
	r.UseNatives(ctx, env)
	for p, names := range allPresets() {
		var kept []string
		for _, n := range names {
			if _, ok := r.Get(n); ok {
				kept = append(kept, n)
			}
		}
		r.Presets[p] = kept
	}
	return r
}

// ApplyOverrides records the operator's switches (tool_settings) on the catalog entries, as the Python catalog
// reported them: enabled unless switched off, the approval mode or none.
func (r *Registry) ApplyOverrides(ov Overrides) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for n, t := range r.tools {
		o, ok := ov[n]
		spec := t.Spec
		spec.Enabled, spec.Approval = true, nil
		if ok {
			spec.Enabled = o.Enabled
			if o.Approval != "" {
				a := o.Approval
				spec.Approval = &a
			}
		}
		r.tools[n] = &Tool{Spec: spec, Exec: t.Exec, Bridged: t.Bridged}
	}
}

// GoCatalog is the tool catalog of one research area, built in Go (tool_bridge.tool_catalog): every Go tool
// (natives, MCP servers' tools, the area's plugin tools), the presets, the operator's overrides from
// tool_settings, and only the tools and presets of the area's feature modules (tool, preset report whether a
// tool or preset's module is on; nil keeps all). The names come in the Python catalog's order (sorted).
func GoCatalog(ctx context.Context, env *NativeEnv, ov Overrides, tool, preset func(name string) bool) *Registry {
	r := NativeRegistry(ctx, env)
	r.ApplyOverrides(ov)
	if tool != nil && preset != nil {
		r.Keep(tool, preset)
	}
	return r
}
