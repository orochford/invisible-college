package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
)

// authFile is ~/.config/dixie/mcp_auth/<server>.json, shared with the Python client: "tokens" and "client_info"
// in the MCP SDK's shapes; what only Go keeps (issuer, expiry time, the redirect it registered) is under
// "dixie_go". Unknown keys are kept on write. Mode 600, directory 700. Nothing here is ever logged.
type authFile struct {
	path string
	mu   sync.Mutex
}

var authFiles sync.Map // server -> *authFile

func authFor(server string) *authFile {
	v, _ := authFiles.LoadOrStore(server, &authFile{path: filepath.Join(authDir(), server+".json")})
	return v.(*authFile)
}

func (a *authFile) read() map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	raw, err := os.ReadFile(a.path)
	if err == nil {
		json.Unmarshal(raw, &out)
	}
	return out
}

func (a *authFile) write(data map[string]json.RawMessage) error {
	if err := os.MkdirAll(filepath.Dir(a.path), 0o700); err != nil {
		return err
	}
	os.Chmod(filepath.Dir(a.path), 0o700)
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	tmp := a.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	os.Chmod(tmp, 0o600)
	return os.Rename(tmp, a.path)
}

// goState is what only the Go client keeps.
type goState struct {
	Issuer            string    `json:"issuer,omitempty"`
	ExpiresAt         time.Time `json:"expires_at,omitzero"`
	RedirectURI       string    `json:"redirect_uri,omitempty"`
	CredentialsIssuer string    `json:"credentials_issuer,omitempty"`
	AuthMethod        string    `json:"token_endpoint_auth_method,omitempty"`
}

type pyTokens struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in,omitempty"`
	Scope        string `json:"scope,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
}

type clientInfo struct {
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret,omitempty"`
	RedirectURIs []string `json:"redirect_uris,omitempty"`
}

func (a *authFile) goState(d map[string]json.RawMessage) goState {
	var g goState
	json.Unmarshal(d["dixie_go"], &g)
	return g
}

// GetToken is transport.TokenStore.
func (a *authFile) GetToken(ctx context.Context) (*transport.Token, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	d := a.read()
	var t pyTokens
	if len(d["tokens"]) == 0 || json.Unmarshal(d["tokens"], &t) != nil || t.AccessToken == "" {
		return nil, transport.ErrNoToken
	}
	g := a.goState(d)
	return &transport.Token{Issuer: g.Issuer, AccessToken: t.AccessToken, TokenType: t.TokenType, RefreshToken: t.RefreshToken,
		ExpiresIn: t.ExpiresIn, Scope: t.Scope, ExpiresAt: g.ExpiresAt}, nil
}

// SaveToken is transport.TokenStore.
func (a *authFile) SaveToken(ctx context.Context, t *transport.Token) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	d := a.read()
	raw, _ := json.Marshal(pyTokens{AccessToken: t.AccessToken, TokenType: t.TokenType, ExpiresIn: t.ExpiresIn, Scope: t.Scope,
		RefreshToken: t.RefreshToken})
	d["tokens"] = raw
	g := a.goState(d)
	g.Issuer, g.ExpiresAt = t.Issuer, t.ExpiresAt
	if g.ExpiresAt.IsZero() && t.ExpiresIn > 0 {
		g.ExpiresAt = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
	}
	gr, _ := json.Marshal(g)
	d["dixie_go"] = gr
	return a.write(d)
}

// client is the registered client (client_info) and the redirect it was registered with.
func (a *authFile) client() (clientInfo, goState) {
	a.mu.Lock()
	defer a.mu.Unlock()
	d := a.read()
	var c clientInfo
	json.Unmarshal(d["client_info"], &c)
	return c, a.goState(d)
}

func (a *authFile) saveClient(c clientInfo, redirect, credIssuer, method string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	d := a.read()
	var old map[string]any
	json.Unmarshal(d["client_info"], &old)
	if old == nil {
		old = map[string]any{}
	}
	old["client_id"] = c.ClientID
	if c.ClientSecret != "" {
		old["client_secret"] = c.ClientSecret
	} else {
		delete(old, "client_secret")
	}
	old["redirect_uris"] = c.RedirectURIs
	raw, _ := json.Marshal(old)
	d["client_info"] = raw
	g := a.goState(d)
	g.RedirectURI, g.CredentialsIssuer, g.AuthMethod = redirect, credIssuer, method
	gr, _ := json.Marshal(g)
	d["dixie_go"] = gr
	return a.write(d)
}

func (a *authFile) hasTokens() bool {
	t, err := a.GetToken(context.Background())
	return err == nil && t != nil
}

// clear is FileTokenStore.clear (logout).
func (a *authFile) clear() {
	a.mu.Lock()
	defer a.mu.Unlock()
	os.Remove(a.path)
}
