// Package agent is Dixie's agent loop (dixie/agent_loop.py run_agent, runner.build_messages and the tool
// dispatch of tools.execute) on top of internal/llm and internal/rag.
//
// Every tool is Go: the catalog is built by GoCatalog (native.go) from the tools registered with AddNative.
// The Python tool bridge (LoadRegistry, Bridge: the worker's GET /tools and POST /tools/call) is kept for tests
// and a rollback; grants, approvals, labels and the loop are the same either way.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"

	"dixie/internal/llm"
)

// Agent is an agents row (models.Agent) as the loop needs it.
type Agent struct {
	ID           int64
	Name         string
	Model        string // "" = the default model
	SystemPrompt string
	Temperature  float64
	UseRAG       bool
	Tools        []string // grants: tool names and "mcp:<server>"
}

// Querier is what the package reads the database with (*pgxpool.Pool, *pgx.Conn, pgx.Tx).
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

const agentCols = "id, name, coalesce(model, ''), system_prompt, temperature, use_rag, coalesce(tools, '{}')"

func scanAgent(row pgx.Row) (Agent, error) {
	var a Agent
	var temp float32
	err := row.Scan(&a.ID, &a.Name, &a.Model, &a.SystemPrompt, &temp, &a.UseRAG, &a.Tools)
	// repo._agent rounds the REAL column to 3 places
	a.Temperature = float64(int64(float64(temp)*1000+0.5)) / 1000
	return a, err
}

// GetAgent loads one agent by id.
func GetAgent(ctx context.Context, q Querier, id int64) (Agent, error) {
	return scanAgent(q.QueryRow(ctx, "SELECT "+agentCols+" FROM agents WHERE id=$1", id))
}

// GetAgentByName loads one agent by its exact name.
func GetAgentByName(ctx context.Context, q Querier, name string) (Agent, error) {
	return scanAgent(q.QueryRow(ctx, "SELECT "+agentCols+" FROM agents WHERE name=$1", name))
}

// Spec describes a tool, as the catalog lists it.
type Spec struct {
	Name            string          `json:"name"`
	Group           string          `json:"group"`
	Description     string          `json:"description"`
	ApprovalDefault bool            `json:"approval_default"` // Tool.approval: asks before running unless overridden
	Source          string          `json:"source"`           // built-in | plugin:<name> | mcp:<server>
	Parameters      json.RawMessage `json:"parameters"`
	SummaryKeys     []string        `json:"summary_keys"`
	SelfApproves    bool            `json:"self_approves"` // the tool decides itself whether to ask (call_api)
	// The overrides as the catalog reported them when it was loaded.
	Enabled  bool    `json:"enabled"`
	Approval *string `json:"approval"`
}

// Schema is the tool's OpenAI-style function schema.
func (s Spec) Schema() llm.Tool {
	params := s.Parameters
	if len(params) == 0 || string(params) == "null" {
		params = json.RawMessage(`{"type":"object","properties":{},"required":[]}`)
	}
	return llm.Tool{Type: "function", Function: llm.ToolFunction{Name: s.Name, Description: s.Description, Parameters: params}}
}

// DescribeCall is Tool.describe_call: "name(key=value, ...)" over the summary keys (or every argument), each
// value cut to 80 characters.
func (s Spec) DescribeCall(args OrderedArgs) string {
	keys := s.SummaryKeys
	if len(keys) == 0 {
		keys = args.Keys()
	}
	var parts []string
	for _, k := range keys {
		v, ok := args.Get(k)
		if !ok {
			continue
		}
		str := strings.ReplaceAll(pyStr(v), "\n", " ")
		if r := []rune(str); len(r) > 80 {
			str = string(r[:80]) + "…"
		}
		parts = append(parts, k+"="+str)
	}
	return s.Name + "(" + strings.Join(parts, ", ") + ")"
}

// Call is one tool invocation handed to an Executor.
type Call struct {
	Agent    Agent           // the agent, with the loop's effective grants in Tools
	Name     string          // tool name
	Args     json.RawMessage // a JSON object
	Approved bool            // the operator approved it (self-approving tools act on this)
	Turn     TurnContext
	// Approve is the turn's approval callback (delegate hands it to the sub-agent; nil denies).
	Approve ApproveFunc
}

// TurnContext is what a tool may need about the turn it runs in (ToolContext fields).
type TurnContext struct {
	Kind         string  // chat | task | delegate (usage accounting)
	TaskID       int     // 0 = none
	Scope        string  // the engagement scope
	Collections  []int64 // the library scope (nil = everything)
	Documents    []int64 // only these documents (the reader's Ask panel; nil = no limit)
	DefaultModel string
	MaxSteps     int
	Depth        int
	Conversation int64 // the chat conversation (0 = none: a task, a delegate, a test)
}

// Output is a tool's result: ok, the text for the model, and the arguments as parsed.
type Output struct {
	OK     bool            `json:"ok"`
	Output string          `json:"output"`
	Args   json.RawMessage `json:"args"`
}

// Executor runs tool calls. A returned error is a failure to run the tool at all (the bridge is unreachable);
// the loop shows it to the model as an error result.
type Executor interface {
	Exec(ctx context.Context, call Call) (Output, error)
}

// ExecFunc adapts a function to Executor.
type ExecFunc func(ctx context.Context, call Call) (Output, error)

func (f ExecFunc) Exec(ctx context.Context, call Call) (Output, error) { return f(ctx, call) }

// Tool is a registered tool: its spec and how it runs.
type Tool struct {
	Spec
	Exec    Executor
	Bridged bool // runs in Python through the bridge
}

// Registry holds the tools (tools.REGISTRY) and the grant presets. Safe for concurrent use.
type Registry struct {
	mu      sync.RWMutex
	tools   map[string]*Tool
	Presets map[string][]string
}

func NewRegistry() *Registry {
	return &Registry{tools: map[string]*Tool{}, Presets: map[string][]string{}}
}

// Register adds a tool or replaces one of the same name (a native Go tool replacing its bridged version).
func (r *Registry) Register(spec Spec, exec Executor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, bridged := exec.(bridgeExec)
	r.tools[spec.Name] = &Tool{Spec: spec, Exec: exec, Bridged: bridged}
}

// Replace swaps the executor of a registered tool, keeping the catalog's spec (description, schema, approval
// default, summary keys). It reports whether the tool was registered.
func (r *Registry) Replace(name string, exec Executor) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tools[name]
	if !ok {
		return false
	}
	_, bridged := exec.(bridgeExec)
	r.tools[name] = &Tool{Spec: t.Spec, Exec: exec, Bridged: bridged}
	return true
}

// Get returns a registered tool.
func (r *Registry) Get(name string) (*Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Names lists the registered tools in name order (the catalog's order).
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.tools))
	for n := range r.tools {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// CatalogOverrides are the overrides the catalog reported when loaded (used when no database is at hand).
func (r *Registry) CatalogOverrides() Overrides {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ov := Overrides{}
	for n, t := range r.tools {
		if !t.Enabled || t.Approval != nil {
			o := Override{Enabled: t.Enabled}
			if t.Approval != nil {
				o.Approval = *t.Approval
			}
			ov[n] = o
		}
	}
	return ov
}

// ExpandGrants is tools.expand_grants: "mcp:<server>" becomes that server's tools; duplicates are dropped.
func (r *Registry) ExpandGrants(names []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, n := range names {
		if strings.HasPrefix(n, "mcp:") {
			for _, t := range r.Names() {
				if tt, _ := r.Get(t); tt.Source == n {
					add(t)
				}
			}
		} else {
			add(n)
		}
	}
	return out
}

// Schemas is tools.schemas_for: the schemas of the granted tools that are registered and enabled.
func (r *Registry) Schemas(grants []string, ov Overrides) []llm.Tool {
	var out []llm.Tool
	for _, n := range r.ExpandGrants(grants) {
		if t, ok := r.Get(n); ok && ov.IsEnabled(n) {
			out = append(out, t.Schema())
		}
	}
	return out
}

// WebAgent is web_chat.web_agent: the agent without the MCP tools, which live on the terminal's connections.
// It returns the agent with expanded grants and the dropped tool names, sorted.
func (r *Registry) WebAgent(a Agent) (Agent, []string) {
	var keep, dropped []string
	for _, n := range r.ExpandGrants(a.Tools) {
		if t, ok := r.Get(n); ok && strings.HasPrefix(t.Source, "mcp:") && t.Bridged { // Go's MCP tools (internal/mcp) work here
			dropped = append(dropped, n)
		} else {
			keep = append(keep, n)
		}
	}
	sort.Strings(dropped)
	a.Tools = keep
	return a, dropped
}

// ReaderAgent is web_chat.reader_agent: the agent with only the read-only tools that need no approval.
func (r *Registry) ReaderAgent(a Agent, ov Overrides) Agent {
	var keep []string
	for _, n := range r.Presets["read_only"] {
		if t, ok := r.Get(n); ok && !ov.NeedsApproval(n, t.ApprovalDefault) {
			keep = append(keep, n)
		}
	}
	a.Tools = keep
	return a
}

// Override is one tool_settings row: the operator's switch and approval mode ("" = the tool's default,
// "always", "never").
type Override struct {
	Enabled  bool
	Approval string
}

// Overrides by tool name (tools.OVERRIDES). A tool without a row is enabled with its default approval.
type Overrides map[string]Override

// IsEnabled is tools.is_enabled.
func (o Overrides) IsEnabled(name string) bool {
	v, ok := o[name]
	return !ok || v.Enabled
}

// NeedsApproval is tools.needs_approval.
func (o Overrides) NeedsApproval(name string, def bool) bool {
	switch o[name].Approval {
	case "always":
		return true
	case "never":
		return false
	}
	return def
}

// LoadOverrides reads tool_settings (repo.get_tool_settings).
func LoadOverrides(ctx context.Context, q Querier) (Overrides, error) {
	rows, err := q.Query(ctx, "SELECT name, enabled, approval FROM tool_settings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ov := Overrides{}
	for rows.Next() {
		var n string
		var o Override
		var appr *string
		if err := rows.Scan(&n, &o.Enabled, &appr); err != nil {
			return nil, err
		}
		if appr != nil {
			o.Approval = *appr
		}
		ov[n] = o
	}
	return ov, rows.Err()
}

// Keep drops the tools and presets a research area doesn't have (its feature modules), and the dropped tools from
// the remaining presets.
func (r *Registry) Keep(tool func(name string) bool, preset func(name string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for n := range r.tools {
		if !tool(n) {
			delete(r.tools, n)
		}
	}
	for p, names := range r.Presets {
		if !preset(p) {
			delete(r.Presets, p)
			continue
		}
		kept := names[:0:0]
		for _, n := range names {
			if tool(n) {
				kept = append(kept, n)
			}
		}
		r.Presets[p] = kept
	}
}

// LoadRegistry loads the catalog from the bridge and registers every tool as bridged.
func LoadRegistry(ctx context.Context, b *Bridge) (*Registry, error) {
	if b == nil {
		return nil, errors.New("agent: no tool bridge")
	}
	cat, err := b.Catalog(ctx)
	if err != nil {
		return nil, err
	}
	if b.Profile != "" && cat.Profile != b.Profile { // a worker that can't open this area would run its tools elsewhere
		return nil, &BridgeError{Path: "/tools", Status: 200, Msg: fmt.Sprintf("the worker answered for research area %q, not %q: "+
			"it needs updating to serve several (docker compose build worker)", cat.Profile, b.Profile)}
	}
	r := NewRegistry()
	exec := b.Executor()
	for _, s := range cat.Tools {
		r.Register(s, exec)
	}
	for k, v := range cat.Presets {
		r.Presets[k] = v
	}
	return r, nil
}
