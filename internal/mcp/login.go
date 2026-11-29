package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
)

// CallbackPath is the Go server's OAuth redirect route (cmd/dixie serves it ahead of the research areas: the
// authorization server's redirect carries no web token, the one-time state is what it is checked by).
const CallbackPath = "/mcp/oauth/callback"

// LoginTTL is how long a started login waits for its callback.
var LoginTTL = 15 * time.Minute

type pendingLogin struct {
	server   string
	handler  *transport.OAuthHandler
	verifier string
	redirect string
	at       time.Time
}

// ErrNotOAuth: the server is not configured with "auth": "oauth".
var ErrNotOAuth = errors.New("this MCP server does not use OAuth")

// StartLogin begins the OAuth code flow with PKCE for a server: discovery, dynamic client registration when there
// is no client yet (bound to redirect), and the authorization URL the operator opens. It returns "" when the
// server needs no login (it connected).
func (m *Manager) StartLogin(ctx context.Context, name, redirect string) (string, error) {
	cfgs, err := LoadConfig()
	if err != nil {
		return "", err
	}
	cfg, ok := cfgs[name]
	if !ok {
		return "", fmt.Errorf("no MCP server '%s' in %s", name, configFile())
	}
	if cfg.URL == "" || cfg.Auth != "oauth" {
		return "", ErrNotOAuth
	}
	if err := transport.ValidateRedirectURI(redirect); err != nil {
		return "", fmt.Errorf("the OAuth redirect %s can't be used (%v): open Dixie on http://localhost:<port> "+
			"(e.g. through ssh -L) or set DIXIE_PUBLIC_URL to its https address", redirect, err)
	}
	cctx, cancel := context.WithTimeout(ctx, ConnectTimeout)
	defer cancel()
	c, _, _, err := connect(cctx, name, cfg, redirect)
	if c != nil {
		c.Close()
	}
	if err == nil {
		m.Reconnect(ctx, name)
		return "", nil
	}
	h := client.GetOAuthHandler(err)
	if h == nil {
		return "", fmt.Errorf("the server did not ask for a login: %s", errText(err))
	}
	if h.GetClientID() == "" {
		if err := h.RegisterClient(ctx, "Dixie"); err != nil {
			return "", fmt.Errorf("client registration failed: %w", err)
		}
	}
	if err := saveHandlerClient(name, h, redirect); err != nil {
		return "", err
	}
	verifier, err := client.GenerateCodeVerifier()
	if err != nil {
		return "", err
	}
	state, err := client.GenerateState()
	if err != nil {
		return "", err
	}
	authURL, err := h.GetAuthorizationURL(ctx, state, client.GenerateCodeChallenge(verifier))
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	for st, p := range m.logins {
		if time.Since(p.at) > LoginTTL || p.server == name {
			delete(m.logins, st)
		}
	}
	m.logins[state] = &pendingLogin{server: name, handler: h, verifier: verifier, redirect: redirect, at: time.Now()}
	if s := m.servers[name]; s != nil {
		s.status, s.err = Login, "waiting for the browser login"
	}
	m.mu.Unlock()
	return authURL, nil
}

func saveHandlerClient(name string, h *transport.OAuthHandler, redirect string) error {
	return authFor(name).saveClient(clientInfo{ClientID: h.GetClientID(), ClientSecret: h.GetClientSecret(),
		RedirectURIs: []string{redirect}}, redirect, h.GetCredentialsIssuer(), h.GetTokenEndpointAuthMethod())
}

// FinishLogin takes the authorization server's redirect (code, state, iss or error), exchanges the code for
// tokens (saved in the server's auth file) and reconnects the server. It returns the server's name.
func (m *Manager) FinishLogin(ctx context.Context, q url.Values) (string, error) {
	state := q.Get("state")
	m.mu.Lock()
	p := m.logins[state]
	delete(m.logins, state)
	m.mu.Unlock()
	if state == "" || p == nil || time.Since(p.at) > LoginTTL {
		return "", errors.New("no login is waiting for this answer (it expired, or was already used): start it again from System → MCP")
	}
	if e := q.Get("error"); e != "" {
		return p.server, fmt.Errorf("authorization failed: %s %s", e, q.Get("error_description"))
	}
	if err := p.handler.ProcessAuthorizationCallback(ctx, q, p.verifier); err != nil {
		return p.server, fmt.Errorf("the token exchange failed: %w", err)
	}
	if err := saveHandlerClient(p.server, p.handler, p.redirect); err != nil {
		return p.server, err
	}
	m.mu.Lock()
	if s := m.servers[p.server]; s != nil {
		s.status, s.tried = Disconnected, time.Time{}
	}
	m.mu.Unlock()
	go m.Reconnect(context.Background(), p.server)
	return p.server, nil
}
