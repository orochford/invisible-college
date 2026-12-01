package web

// System → Models → Keys for integrations: the keys of the online APIs agents call with call_api (the
// integrations table; the Source builder's integration_add names a key's environment variable, never its value).
// A key is saved like a model provider's (setup.SaveKeys: the settings file, mode 600) and set in this process;
// the page never shows it again. Only a variable an integration names can be set here, and never a model
// provider's key or the app's own settings.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"dixie/internal/modelroles"
	"dixie/internal/setup"
)

var integrationKeyRx = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,63}$`)

type integrationKey struct{ Name, Base, Var string }

func (s *Server) integrationKeys(ctx context.Context) []integrationKey {
	if s.Pool == nil {
		return nil
	}
	rows, err := s.Pool.Query(ctx, "SELECT name, base_url, secret_name FROM integrations WHERE coalesce(secret_name, '') <> '' ORDER BY name")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []integrationKey
	for rows.Next() {
		var k integrationKey
		if rows.Scan(&k.Name, &k.Base, &k.Var) == nil {
			out = append(out, k)
		}
	}
	return out
}

// integrationKeyAllowed: a variable an integration may have set from this page.
func integrationKeyAllowed(v string) bool {
	if !integrationKeyRx.MatchString(v) || strings.HasPrefix(v, "DIXIE_") || strings.HasPrefix(v, "PG") ||
		v == "DATABASE_URL" || v == "PATH" || v == "HOME" {
		return false
	}
	for _, p := range modelroles.Providers {
		if p.KeyVar == v {
			return false
		}
	}
	return true
}

func (s *Server) integrationKeysSection(ctx context.Context, t string) string {
	keys := s.integrationKeys(ctx)
	if len(keys) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(`<section class="card" id="ikeys"><h2>Keys for integrations</h2><p class="mx-note">The online APIs agents may call ` +
		`(call_api). Each key is sent only to its own API and stays on this computer; agents see its name, never its value.</p><div class="mx-rows">`)
	for _, k := range keys {
		state := `<span class="mx-state off"><span class="mx-dot off"></span>no key</span>`
		label, remove := "Add", ""
		if os.Getenv(k.Var) != "" {
			state = `<span class="mx-state ok"><span class="mx-dot"></span>saved</span>`
			label = "Replace"
			remove = fmt.Sprintf(`<button class="mx-btn link bad" name="do" value="ikey_remove" formnovalidate title="Delete this key from this computer" onclick="return confirm('Remove the key for %s?')">Remove</button>`, H(k.Name))
		}
		if !integrationKeyAllowed(k.Var) {
			state = `<span class="mx-state bad"><span class="mx-dot bad"></span>` + H(k.Var) + ` can't be set here</span>`
		}
		fmt.Fprintf(&b, `<div class="mx-row" data-integration="%s"><div class="mx-job"><b>%s</b><span class="mono">%s · %s</span></div><div class="mx-use">%s</div><form class="mx-inline" method="post" action="%s"><input type="hidden" name="t" value="%s"><input type="hidden" name="integration" value="%s"><input type="password" name="key" autocomplete="off" placeholder="paste the key" aria-label="%s key"><button class="mx-btn ghost" name="do" value="ikey_add" title="Save the key you pasted">%s</button>%s</form></div>`,
			H(k.Name), H(k.Name), H(k.Var), H(k.Base), state, H(Q(t, "/system/models")), H(t), H(k.Name), H(k.Name), label, remove)
	}
	b.WriteString(`</div></section>`)
	return b.String()
}

// integrationKeyPost handles do=ikey_add and do=ikey_remove.
func (s *Server) integrationKeyPost(w http.ResponseWriter, r *http.Request, page string, f url.Values) {
	name := f.Get("integration")
	var v string
	for _, k := range s.integrationKeys(r.Context()) {
		if k.Name == name {
			v = k.Var
		}
	}
	if v == "" || !integrationKeyAllowed(v) {
		redirect(w, r, page, "!no such integration key")
		return
	}
	key := strings.TrimSpace(f.Get("key"))
	if f.Get("do") == "ikey_remove" {
		key = ""
	} else if key == "" || strings.ContainsAny(key, "\r\n\"' ") || len(key) > 4096 {
		redirect(w, r, page, "!paste the key (one line, no spaces)")
		return
	}
	if err := setup.SaveKeys(map[string]string{v: key}); err != nil {
		redirect(w, r, page, "!"+err.Error())
		return
	}
	if key == "" {
		os.Unsetenv(v)
		redirect(w, r, page, name+" key removed")
		return
	}
	os.Setenv(v, key)
	redirect(w, r, page, name+" key saved")
}
