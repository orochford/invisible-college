package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"dixie/internal/mcp"
)

// System → MCP: the servers in ~/.config/dixie/mcp.json as the Go server runs them (internal/mcp), with log in,
// reconnect and log out. The OAuth redirect lands on mcp.CallbackPath, served by cmd/dixie (MCPCallback).

func (s *Server) registerMCP() {
	s.Handle("/system/mcp", http.HandlerFunc(s.mcpPage))
	s.Handle("/system/mcp/", http.HandlerFunc(s.mcpAction))
}

func (s *Server) mcpPage(w http.ResponseWriter, r *http.Request) {
	if !newsIsGet(r) {
		s.notServed(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	mcp.Default.Sync(ctx, 10*time.Second)
	st := mcp.Default.Status()
	if r.URL.Query().Get("format") == "json" {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"servers": st})
		return
	}
	t := r.URL.Query().Get("t")
	var b strings.Builder
	b.WriteString(`<main class="sys">` + head("MCP servers", `Configured in <span class="mono">`+H(mcp.ConfigPath())+`</span>; `+
		`their tools are offered in chat to agents granted them (each call asks first unless the server's approval is `+
		`<span class="mono">never</span>, or the tool says it is read-only and approval is <span class="mono">auto</span>).`,
		`<a class="btn" href="`+H(Q(t, "/system/mcp/edit"))+`">Add MCP server</a>`))
	b.WriteString(flashHTML(r))
	if len(st) == 0 {
		b.WriteString(`<p class="note">No MCP servers configured. Add one with the button above.</p>`)
	}
	for _, sv := range st {
		b.WriteString(`<section class="card"><h2><span class="mono">` + H(sv.Name) + `</span> · ` + H(sv.Transport) + ` · ` + H(sv.Status))
		if sv.Server != "" {
			b.WriteString(` · ` + H(sv.Server))
		}
		b.WriteString(`</h2>`)
		if sv.Error != "" {
			b.WriteString(`<p class="note">` + H(sv.Error) + `</p>`)
		}
		if len(sv.Tools) > 0 {
			b.WriteString(`<p class="note mono">` + H(strings.Join(sv.Tools, ", ")) + `</p>`)
		}
		b.WriteString(`<div class="actions">`)
		act := func(path, label string) {
			tip := map[string]string{"logout": "Forget the login to this server", "login": "Open the sign-in page of this server",
				"reconnect": "Connect to this server again and reload its tools"}[path]
			b.WriteString(`<form class="inline" method="post" action="` + H(Q(t, "/system/mcp/"+path, "server", sv.Name)) + `"><button class="link" title="` + H(tip) + `">` + label + `</button></form>`)
		}
		if sv.OAuth {
			if sv.LoggedIn {
				act("logout", "Log out")
			}
			act("login", "Log in")
		}
		act("reconnect", "Reconnect")
		b.WriteString(`<a style="font-size:13px;text-decoration:none" title="Change this server's address, sign-in and approval" href="` + H(Q(t, "/system/mcp/edit", "server", sv.Name)) + `">Edit</a>`)
		b.WriteString(`</div></section>`)
	}
	b.WriteString(`</main>`)
	s.Page(w, r, "MCP", "MCP servers", "tools", sysCSS, b.String())
}

// mcpRedirect is where the authorization server sends the browser back: DIXIE_PUBLIC_URL, else this request's
// own address (localhost through ssh -L is fine; other plain-http hosts are refused by the OAuth rules).
func mcpRedirect(r *http.Request) string {
	if base := mcp.Default.RedirectBase; base != "" {
		return strings.TrimRight(base, "/") + mcp.CallbackPath
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host + mcp.CallbackPath
}

func (s *Server) mcpAction(w http.ResponseWriter, r *http.Request) {
	action := strings.TrimPrefix(r.URL.Path, "/system/mcp/")
	if action == "edit" && newsIsGet(r) {
		s.mcpEditPage(w, r)
		return
	}
	if r.Method != http.MethodPost {
		s.notServed(w, r)
		return
	}
	switch action {
	case "save", "test", "remove": // they write mcp.json, .env or run a program: the site's own pages only
		if !postGuard(s, w, r) {
			return
		}
		switch action {
		case "save":
			s.mcpSave(w, r)
		case "test":
			s.mcpTest(w, r)
		default:
			s.mcpRemove(w, r)
		}
		return
	}
	name := r.URL.Query().Get("server")
	if name == "" {
		r.ParseForm()
		name = r.PostForm.Get("server")
	}
	ctx := r.Context()
	switch action {
	case "login":
		u, err := mcp.Default.StartLogin(ctx, name, mcpRedirect(r))
		if err != nil {
			redirect(w, r, "/system/mcp", "!"+name+": "+err.Error())
			return
		}
		if u == "" {
			redirect(w, r, "/system/mcp", name+" is connected; no login needed")
			return
		}
		http.Redirect(w, r, u, http.StatusSeeOther) // to the authorization server
	case "reconnect":
		if err := mcp.Default.Reconnect(ctx, name); err != nil {
			redirect(w, r, "/system/mcp", "!"+err.Error())
			return
		}
		redirect(w, r, "/system/mcp", "reconnected "+name)
	case "logout":
		mcp.Default.Logout(name)
		redirect(w, r, "/system/mcp", "logged out of "+name)
	default:
		s.notServed(w, r)
	}
}

// MCPCallback wraps the site: it answers mcp.CallbackPath (the OAuth redirect, checked by its one-time state,
// not the web token, which must never travel to an authorization server) and passes everything else on.
func MCPCallback(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != mcp.CallbackPath {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		server, err := mcp.Default.FinishLogin(ctx, r.URL.Query())
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte("Dixie: " + err.Error() + "\n"))
			return
		}
		w.Write([]byte("Dixie: login to " + server + " complete; it is reconnecting. You can close this tab.\n"))
	})
}
