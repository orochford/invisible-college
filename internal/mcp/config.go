// Package mcp runs the configured MCP servers (~/.config/dixie/mcp.json, shared by every research area) in the
// Go server and offers their tools to agents in chat (dixie/mcp_client.py's MCPManager, on
// github.com/mark3labs/mcp-go): stdio, streamable HTTP and SSE servers, OAuth 2.1 with PKCE for remote ones,
// the login finished through the Go server's /mcp/oauth/callback route.
//
// Tools are registered as mcp__<server>__<tool> with source "mcp:<server>"; agents get single tools or a whole
// server ("mcp:<server>"). Approval per server: auto (ask unless the tool says it is read-only), ask, never.
// Tokens live in ~/.config/dixie/mcp_auth/<server>.json (mode 600) and are never logged or shown.
package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ConfigDir is ~/.config/dixie (a variable so tests use a temporary one).
var ConfigDir = func() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".config", "dixie")
}()

func configFile() string { return filepath.Join(ConfigDir, "mcp.json") }
func authDir() string    { return filepath.Join(ConfigDir, "mcp_auth") }

// ServerConfig is one entry of mcpServers.
type ServerConfig struct {
	Command      string            `json:"command,omitempty"`
	Args         []any             `json:"args,omitempty"`
	Env          map[string]any    `json:"env,omitempty"`
	Cwd          string            `json:"cwd,omitempty"`
	URL          string            `json:"url,omitempty"`
	Transport    string            `json:"transport,omitempty"` // http | sse (urls); stdio otherwise
	Headers      map[string]any    `json:"headers,omitempty"`
	Auth         string            `json:"auth,omitempty"` // "oauth"
	Scope        string            `json:"scope,omitempty"`
	Approval     string            `json:"approval,omitempty"` // auto | ask | never
	Enabled      *bool             `json:"enabled,omitempty"`
	Description  string            `json:"description,omitempty"`
	CallbackPort int               `json:"callback_port,omitempty"` // the Python client's; unused by Go
	Extra        map[string]string `json:"-"`
}

// IsEnabled is cfg.get("enabled", True).
func (c ServerConfig) IsEnabled() bool { return c.Enabled == nil || *c.Enabled }

// TransportName is tool_bridge.mcp_servers' transport: http | sse | stdio.
func (c ServerConfig) TransportName() string {
	t := c.Transport
	if t == "" {
		if c.URL != "" {
			t = "http"
		} else {
			t = "stdio"
		}
	}
	if t != "http" && t != "sse" && t != "stdio" {
		t = "http"
	}
	return t
}

// ApprovalMode is auto | ask | never.
func (c ServerConfig) ApprovalMode() string {
	if c.Approval == "ask" || c.Approval == "never" {
		return c.Approval
	}
	return "auto"
}

// LoadConfig is mcp_client.load_config: the mcpServers map ({} without a file).
func LoadConfig() (map[string]ServerConfig, error) {
	raw, err := os.ReadFile(configFile())
	if os.IsNotExist(err) {
		return map[string]ServerConfig{}, nil
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(raw)) == "" {
		return map[string]ServerConfig{}, nil
	}
	var doc struct {
		Servers map[string]ServerConfig `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc.Servers == nil {
		doc.Servers = map[string]ServerConfig{}
	}
	return doc.Servers, nil
}

// ServerInfo is tool_bridge.mcp_servers' row: nothing secret.
type ServerInfo struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Approval  string `json:"approval"`
	Enabled   bool   `json:"enabled"`
}

// Servers lists the configured servers by name, without urls, headers, env or args.
func Servers() []ServerInfo {
	cfg, err := LoadConfig()
	if err != nil {
		return []ServerInfo{}
	}
	names := make([]string, 0, len(cfg))
	for n := range cfg {
		names = append(names, n)
	}
	sort.Strings(names)
	out := []ServerInfo{}
	for _, n := range names {
		c := cfg[n]
		out = append(out, ServerInfo{Name: n, Transport: c.TransportName(), Approval: c.ApprovalMode(), Enabled: c.IsEnabled()})
	}
	return out
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expand is mcp_client.expand: ${NAME} from the environment (which holds the secrets store's keys).
func expand(v string) string {
	return envRef.ReplaceAllStringFunc(v, func(m string) string { return os.Getenv(m[2 : len(m)-1]) })
}

func str(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

var nonIdent = regexp.MustCompile(`[^A-Za-z0-9_]`)

// ToolName is mcp_client.tool_name: mcp__<server>__<tool>, cut to 64 characters.
func ToolName(server, tool string) string {
	n := "mcp__" + server + "__" + nonIdent.ReplaceAllString(tool, "_")
	if r := []rune(n); len(r) > 64 {
		n = string(r[:64])
	}
	return n
}
