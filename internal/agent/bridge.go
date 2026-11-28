package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Bridge talks to the Python web UI's tool endpoints (dixie/web_api.py): GET /api/tools for the catalog and
// POST /api/tools/call to run one tool. Both take the web token as ?t=.
type Bridge struct {
	Base  string // the Python web UI, e.g. http://127.0.0.1:8765
	Token string
	HTTP  *http.Client
	// CallTimeout bounds one tool call (0 = only the context: tools such as deep_research run for minutes).
	CallTimeout time.Duration
}

func (b *Bridge) client() *http.Client {
	if b.HTTP != nil {
		return b.HTTP
	}
	return http.DefaultClient
}

func (b *Bridge) url(path string) string {
	return strings.TrimRight(b.Base, "/") + path + "?t=" + url.QueryEscape(b.Token)
}

// Catalog is GET /api/tools.
type Catalog struct {
	Tools   []Spec              `json:"tools"`
	Presets map[string][]string `json:"presets"`
}

// BridgeError is a bridge request that failed: unreachable (Status 0) or refused.
type BridgeError struct {
	Path   string
	Status int
	Msg    string
}

func (e *BridgeError) Error() string {
	if e.Status == 0 {
		return "tool bridge " + e.Path + ": " + e.Msg
	}
	return fmt.Sprintf("tool bridge %s: HTTP %d: %s", e.Path, e.Status, e.Msg)
}

func (b *Bridge) do(req *http.Request, path string, out any) error {
	resp, err := b.client().Do(req)
	if err != nil {
		// Never echo the URL: it carries the token.
		if ue, ok := err.(*url.Error); ok {
			err = ue.Err
		}
		return &BridgeError{Path: path, Msg: err.Error()}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return &BridgeError{Path: path, Msg: err.Error()}
	}
	if resp.StatusCode != 200 {
		msg := strings.TrimSpace(string(raw))
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		if r := []rune(msg); len(r) > 300 {
			msg = string(r[:300])
		}
		return &BridgeError{Path: path, Status: resp.StatusCode, Msg: msg}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &BridgeError{Path: path, Status: resp.StatusCode, Msg: "bad JSON: " + err.Error()}
	}
	return nil
}

// Catalog fetches the tool catalog.
func (b *Bridge) Catalog(ctx context.Context) (Catalog, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.url("/api/tools"), nil)
	if err != nil {
		return Catalog{}, err
	}
	var c Catalog
	return c, b.do(req, "/api/tools", &c)
}

// CallRequest is the body of POST /api/tools/call.
type CallRequest struct {
	AgentID      int64           `json:"agent_id"`
	Name         string          `json:"name"`
	Args         json.RawMessage `json:"args"`
	Approved     bool            `json:"approved"`
	Tools        []string        `json:"tools"`         // the loop's effective grants
	LibraryScope []int64         `json:"library_scope"` // null = the Python RAG's default (everything)
	// LibraryDocuments limits searches to these documents (the reader's Ask panel); omitted = no limit.
	LibraryDocuments []int64 `json:"library_documents,omitempty"`
	Scope            *string `json:"scope"`
	TaskID           *int    `json:"task_id"`
	DefaultModel     *string `json:"default_model"`
	MaxSteps         int     `json:"max_steps,omitempty"`
	Depth            int     `json:"depth"`
	Kind             string  `json:"kind,omitempty"`
}

// Call runs one tool in Python.
func (b *Bridge) Call(ctx context.Context, body CallRequest) (Output, error) {
	if b.CallTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, b.CallTimeout)
		defer cancel()
	}
	if len(body.Args) == 0 {
		body.Args = json.RawMessage("{}")
	}
	if body.Tools == nil {
		body.Tools = []string{}
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url("/api/tools/call"), bytes.NewReader(raw))
	if err != nil {
		return Output{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	var out Output
	if err := b.do(req, "/api/tools/call", &out); err != nil {
		return Output{}, err
	}
	return out, nil
}

// bridgeExec runs every call through the bridge.
type bridgeExec struct{ b *Bridge }

func (e bridgeExec) Exec(ctx context.Context, c Call) (Output, error) {
	req := CallRequest{AgentID: c.Agent.ID, Name: c.Name, Args: c.Args, Approved: c.Approved, Tools: c.Agent.Tools,
		LibraryScope: c.Turn.Collections, LibraryDocuments: c.Turn.Documents, MaxSteps: c.Turn.MaxSteps, Depth: c.Turn.Depth, Kind: c.Turn.Kind}
	if c.Turn.Scope != "" {
		req.Scope = &c.Turn.Scope
	}
	if c.Turn.TaskID != 0 {
		req.TaskID = &c.Turn.TaskID
	}
	if c.Turn.DefaultModel != "" {
		req.DefaultModel = &c.Turn.DefaultModel
	}
	return e.b.Call(ctx, req)
}

// Executor is the bridge as an Executor, for every tool the catalog lists.
func (b *Bridge) Executor() Executor { return bridgeExec{b} }

// WebToken reads the web token (settings.web_token) the bridge needs.
func WebToken(ctx context.Context, q Querier) (string, error) {
	var v string
	err := q.QueryRow(ctx, "SELECT value FROM settings WHERE key='web_token'").Scan(&v)
	return v, err
}
