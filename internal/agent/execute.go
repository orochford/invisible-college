package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ApproveFunc asks the operator whether the agent may run a tool with these arguments (tools.ApproveFn).
// tool is the tool name, or "call_api:<integration>" for an API call.
type ApproveFunc func(ctx context.Context, agent Agent, tool string, args map[string]any) bool

// SelfApproval decides, for a tool that checks approval itself (Spec.SelfApproves), whether this call needs the
// operator, and what to show them. With ask false the tool is bridged with approved=false (it won't ask).
type SelfApproval func(ctx context.Context, q Querier, ov Overrides, args map[string]any) (ask bool, label string, shown map[string]any)

// Denial texts, as tools.execute returns them.
const (
	DeniedText = "The user denied this action. Do not retry it; continue without it or ask the user."
)

// Executing is everything Execute needs besides the call.
type Executing struct {
	Registry  *Registry
	Overrides Overrides
	Approve   ApproveFunc // nil denies everything that needs approval
	DB        Querier     // for self-approval checks (call_api's integration); may be nil
	Turn      TurnContext
	// SelfApprovals by tool name; call_api's is built in (DefaultSelfApprovals).
	SelfApprovals map[string]SelfApproval
}

// DefaultSelfApprovals are the self-approval checks ported from Python.
var DefaultSelfApprovals = map[string]SelfApproval{"call_api": callAPIApproval}

// Execute is tools.execute: grant and enable checks, argument parsing, approval, then the tool's executor. It
// never fails: problems come back as a not-ok output for the model. The returned args are the parsed arguments.
func Execute(ctx context.Context, ex Executing, agent Agent, name, raw string) (ok bool, output string, args json.RawMessage) {
	reg := ex.Registry
	t, registered := reg.Get(name)
	granted := false
	for _, g := range reg.ExpandGrants(agent.Tools) {
		if g == name {
			granted = true
			break
		}
	}
	if !registered || !granted {
		return false, fmt.Sprintf("Error: tool '%s' is not available to this agent.", name), json.RawMessage("{}")
	}
	if !ex.Overrides.IsEnabled(name) {
		return false, fmt.Sprintf("Error: tool '%s' has been disabled by the operator.", name), json.RawMessage("{}")
	}
	args = json.RawMessage("{}")
	var parsed map[string]any
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return false, fmt.Sprintf("Error: arguments were not valid JSON (%s).", jsonErrText(err)), json.RawMessage("{}")
		}
		if parsed == nil { // JSON null: no arguments
			parsed = map[string]any{}
		} else {
			args = json.RawMessage(raw)
		}
	} else {
		parsed = map[string]any{}
	}
	// approved is true only when the operator said yes: a tool Go thinks needs no approval but Python (with
	// fresher overrides) does is then refused there, never let through.
	approved := false
	if t.SelfApproves {
		check := ex.SelfApprovals[name]
		if check == nil {
			check = DefaultSelfApprovals[name]
		}
		ask, label, shown := true, name, parsed
		if check != nil {
			ask, label, shown = check(ctx, ex.DB, ex.Overrides, parsed)
		}
		approved = ask && ex.Approve != nil && ex.Approve(ctx, agent, label, shown)
	} else if ex.Overrides.NeedsApproval(name, t.ApprovalDefault) {
		if ex.Approve == nil || !ex.Approve(ctx, agent, name, parsed) {
			return false, DeniedText, args
		}
		approved = true
	}
	out, err := t.Exec.Exec(ctx, Call{Agent: agent, Name: name, Args: args, Approved: approved, Turn: ex.Turn, Approve: ex.Approve})
	if err != nil {
		return false, "Error: " + err.Error(), args
	}
	if len(out.Args) > 0 && string(out.Args) != "null" {
		args = out.Args
	}
	return out.OK, out.Output, args
}

// jsonErrText words a JSON error for the model (Go's wording, not Python's json.JSONDecodeError).
func jsonErrText(err error) string {
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return fmt.Sprintf("%s (char %d)", se.Error(), se.Offset)
	}
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		return "arguments must be a JSON object"
	}
	return err.Error()
}

// callAPIApproval is call_api's own check: the operator's override, else the integration's approval mode
// (always, or writes for any method but GET).
func callAPIApproval(ctx context.Context, q Querier, ov Overrides, args map[string]any) (bool, string, map[string]any) {
	str := func(k string) string { s, _ := args[k].(string); return s }
	name, method, p := str("integration"), strings.ToUpper(str("method")), str("path")
	shown := map[string]any{"method": method, "url": p, "query": args["query"], "json_body": args["json_body"]}
	mode := ov["call_api"].Approval
	if mode == "never" {
		return false, "call_api:" + name, shown
	}
	if q == nil || isNilQuerier(q) {
		return true, "call_api:" + name, shown // can't tell: ask
	}
	var iname, base, appr string
	err := q.QueryRow(ctx, "SELECT name, base_url, approval FROM integrations WHERE lower(name)=lower($1)", name).
		Scan(&iname, &base, &appr)
	if err != nil {
		// Unknown integration: the tool refuses before asking; anything else: ask.
		return !errors.Is(err, pgx.ErrNoRows), "call_api:" + name, shown
	}
	if b, err := url.Parse(strings.TrimRight(base, "/") + "/"); err == nil {
		if r, err := url.Parse(strings.TrimLeft(p, "/")); err == nil {
			shown["url"] = b.ResolveReference(r).String()
		}
	}
	ask := mode == "always" || appr == "always" || (appr == "writes" && method != "GET")
	return ask, "call_api:" + iname, shown
}

func isNilQuerier(q Querier) bool {
	v := reflect.ValueOf(q)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// MaxOutput is the longest tool output the model sees (tools.MAX_OUTPUT).
const MaxOutput = 12_000

// Truncate is tools.truncate: text cut to limit characters with a note of how much was dropped.
func Truncate(text string, limit int) string {
	r := []rune(text)
	if len(r) <= limit {
		return text
	}
	return string(r[:limit]) + fmt.Sprintf("\n\n[truncated %d chars]", len(r)-limit)
}

// ToolError is an expected tool failure; its message is shown to the model as "Error: <msg>".
type ToolError struct{ Msg string }

func (e *ToolError) Error() string { return e.Msg }

// Errorf makes a ToolError.
func Errorf(format string, a ...any) error { return &ToolError{Msg: fmt.Sprintf(format, a...)} }

// Native wraps a Go implementation of a tool as an Executor, with Python's error and length conventions: a
// ToolError is "Error: <msg>", any other error "Error: <Type>: <msg>", and the output is cut to MaxOutput.
func Native(fn func(ctx context.Context, call Call) (string, error)) Executor {
	return ExecFunc(func(ctx context.Context, call Call) (Output, error) {
		out, err := fn(ctx, call)
		if err != nil {
			var te *ToolError
			if errors.As(err, &te) {
				return Output{OK: false, Output: "Error: " + te.Msg, Args: call.Args}, nil
			}
			return Output{OK: false, Output: "Error: " + errTypeName(err) + ": " + err.Error(), Args: call.Args}, nil
		}
		return Output{OK: true, Output: Truncate(out, MaxOutput), Args: call.Args}, nil
	})
}

// errTypeName is a Python-ish type(exc).__name__ for an error: its Go type without package or pointer.
func errTypeName(err error) string {
	t := reflect.TypeOf(err)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Name() == "" || t.Name() == "errorString" || t.Name() == "wrapError" {
		return "Error"
	}
	return t.Name()
}

// SecretPatterns are file names agents may never read or write (tools.SECRET_PATTERNS).
var SecretPatterns = []string{".env", ".env.*", "*.pem", "*.key", "id_rsa*", "id_ed25519*", "*.p12", "*.pfx",
	".netrc", ".pgpass", "credentials*", "*secret*"}

// IsSecretFile is tools.is_secret_file: the name matches a secret pattern, or the path goes through .ssh or .aws.
func IsSecretFile(p string) bool {
	base := filepath.Base(p)
	for _, pat := range SecretPatterns {
		if ok, _ := path.Match(pat, base); ok {
			return true
		}
	}
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if part == ".ssh" || part == ".aws" {
			return true
		}
	}
	return false
}

// ResolveInWorkspace is tools.resolve_in_workspace: the path made absolute inside the workspace, refusing
// paths outside it and secrets files.
func ResolveInWorkspace(workspace, p string) (string, error) {
	root := resolvePath(workspace)
	var full string
	if filepath.IsAbs(p) {
		full = resolvePath(p)
	} else {
		full = resolvePath(filepath.Join(root, p))
	}
	if rel, err := filepath.Rel(root, full); err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", Errorf("path '%s' is outside the workspace %s", p, root)
	}
	if IsSecretFile(full) {
		return "", Errorf("'%s' looks like a secrets file; agents may not read or write it", p)
	}
	return full, nil
}

// resolvePath is Path.resolve(): absolute, with symlinks followed as far as the path exists.
func resolvePath(p string) string {
	abs, err := filepath.Abs(expandHome(p))
	if err != nil {
		return p
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	// Resolve the longest existing prefix, keep the rest.
	dir, rest := abs, ""
	for dir != filepath.Dir(dir) {
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = filepath.Dir(dir)
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(r, rest)
		}
	}
	return abs
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}
