package agent

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/llm"
	"dixie/internal/rag"
)

// TaskPrompt is runner.TASK_PROMPT; fill it with TaskMessage.
const TaskPrompt = `You have been assigned task #%d from the board.

Title: %s

Description:
%s

Complete the task fully. Return your deliverable as well-structured Markdown. If the task is
ambiguous, state the assumptions you made at the top and proceed anyway.`

// TaskMessage is the user message of a board task run ("(none)" for an empty description).
func TaskMessage(id int, title, description string) string {
	if description == "" {
		description = "(none)"
	}
	return fmt.Sprintf(TaskPrompt, id, title, description)
}

// ActiveTools touch systems: granting any of them adds the engagement-scope block (runner.ACTIVE_TOOLS).
var ActiveTools = []string{"run_shell", "run_python", "http_get", "dns_lookup", "web_search", "rdap_lookup", "subdomains",
	"ip_info", "reverse_ip", "web_fingerprint", "js_secrets", "username_search", "leak_check"}

// OSINTTools: granting any of them adds the evidence rules (runner.OSINT_TOOLS).
var OSINTTools = []string{"username_search", "subdomains", "ip_info", "reverse_ip", "web_fingerprint", "js_secrets",
	"leak_check", "email_headers", "reddit_user", "social_lookup"}

// EvidenceRules is osint_tools.EVIDENCE_RULES.
const EvidenceRules = `Evidence grading (OSINT): mark each claim in findings and reports with one marker:
- [FACT] present in a tool result or source with no interpretation.
- [INFERRED] a necessary consequence of facts. Any assumption makes it a hypothesis.
- [HYPOTHESIS] needs verification; always add (basis: <specific evidence>). No basis: leave it out.
Rules: a username existing on several sites is not the same person without cross-evidence (shared email, avatar,
links between profiles, mutual contacts). IP geolocation of CDN, cloud or hosting IPs says nothing about a person's
location. Absence in a leak or archive source means "not found there at query time". Prefer archived copies
(archive_lookup) when citing pages that may change.`

// CitationRules is added for agents with check_text or check_sources.
const CitationRules = "Cite web sources as markdown links [title](url) in the sentence they support, and quote " +
	"the page verbatim where it matters (quotes are what earn 'verified'). For substantial answers " +
	"that cite sources, run check_text on your draft and fix or flag anything not verified or " +
	"partial before you answer."

// ScopeBlock is runner.scope_block: the authorised engagement scope, or the rule that there is none.
func ScopeBlock(scope string) string {
	if s := strings.TrimSpace(scope); s != "" {
		return "Authorised engagement scope (set by the operator):\n" + s + "\n" +
			"Active testing, scanning and enumeration are permitted only against targets inside this scope. " +
			"Passive research on public information is fine for anything. If a target's scope status is " +
			"unclear, ask before touching it."
	}
	return "No engagement scope is set. Passive research on public information is fine. Do not run active " +
		"scans, probes or tests against systems; ask the operator to set a scope with /scope first."
}

// BuildOptions are build_messages' arguments besides the agent and the user text.
type BuildOptions struct {
	History []llm.Message
	// UseRAG asks for library context (it is added only if the agent's use_rag is on too, and a database and
	// models are given).
	UseRAG bool
	// Workspace named in the tool note ("" = DIXIE_WORKSPACE, default ~/dixie-workspace, resolved).
	Workspace string
	Scope     string      // engagement scope
	Search    rag.Options // the library scope (Collections, Documents); TopK 0 = configured
}

// Built is what BuildMessages returns.
type Built struct {
	Messages []llm.Message
	NContext int         // passages added
	Search   *rag.Result // the search, when one ran and succeeded (KeywordOnly, RerankError for the caller to show)
	// SearchError is why the library could not be searched (also noted in the system prompt).
	SearchError error
}

// BuildMessages is runner.build_messages: the system prompt with the tool notes (tool list and workspace,
// citation rules, evidence rules, scope block) and the retrieved library context, then the history and the user
// message. pool and models may be nil (no library context).
func BuildMessages(ctx context.Context, pool *pgxpool.Pool, models rag.Models, agent Agent, userText string, opts BuildOptions) Built {
	system := agent.SystemPrompt
	if len(agent.Tools) > 0 {
		ws := opts.Workspace
		if ws == "" {
			ws = DefaultWorkspace()
		}
		system += fmt.Sprintf("\n\nYou can call tools: %s. Use them instead of guessing. "+
			"File and shell tools operate inside the workspace %s. "+
			"Some tools need operator approval; if one is denied, carry on without it.", strings.Join(agent.Tools, ", "), ws)
		if has(agent.Tools, "check_text") || has(agent.Tools, "check_sources") {
			system += "\n\n" + CitationRules
		}
		if hasAny(agent.Tools, OSINTTools) {
			system += "\n\n" + EvidenceRules
		}
		if hasAny(agent.Tools, ActiveTools) {
			system += "\n\n" + ScopeBlock(opts.Scope)
		}
	}
	b := Built{}
	if pool != nil && models != nil && opts.UseRAG && agent.UseRAG {
		res, err := rag.Search(ctx, pool, models, userText, opts.Search)
		if err != nil {
			b.SearchError = err
			system += fmt.Sprintf("\n\n(Knowledge base unavailable: %s: %v)", errTypeName(err), err)
		} else {
			b.Search = &res
			if len(res.Chunks) > 0 {
				b.NContext = len(res.Chunks)
				system += "\n\n" + rag.FormatContext(res.Chunks)
			}
		}
	}
	msgs := make([]llm.Message, 0, len(opts.History)+2)
	msgs = append(msgs, llm.System(system))
	msgs = append(msgs, opts.History...)
	msgs = append(msgs, llm.User(userText))
	b.Messages = msgs
	return b
}

// DefaultWorkspace is settings.workspace_path: DIXIE_WORKSPACE (default ~/dixie-workspace), absolute and resolved.
func DefaultWorkspace() string {
	ws := os.Getenv("DIXIE_WORKSPACE")
	if ws == "" {
		ws = "~/dixie-workspace"
	}
	return resolvePath(ws)
}

func has(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func hasAny(xs, set []string) bool {
	for _, s := range set {
		if has(xs, s) {
			return true
		}
	}
	return false
}

// DefaultModel is DIXIE_DEFAULT_MODEL (settings.dixie_default_model).
func DefaultModel() string {
	if m := os.Getenv("DIXIE_DEFAULT_MODEL"); m != "" {
		return m
	}
	return "huggingface/zai-org/GLM-5.3"
}

// ModelName is runner.model_name: the agent's model, else the default model, else DIXIE_DEFAULT_MODEL.
func ModelName(agent Agent, defaultModel string) string {
	if agent.Model != "" {
		return agent.Model
	}
	if defaultModel != "" {
		return defaultModel
	}
	return DefaultModel()
}

// ResolveModel is runner.resolve_model.
func ResolveModel(ctx context.Context, q llm.Querier, agent Agent, defaultModel string) (llm.ModelRef, error) {
	return llm.Resolve(ctx, q, ModelName(agent, defaultModel), DefaultModel())
}
