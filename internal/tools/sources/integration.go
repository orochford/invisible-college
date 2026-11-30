package sources

// integration_add: the Source builder describes an online API so call_api can use it. The definition is the
// format of integrations/*.toml (dixie/integrations.py), checked field by field and written by this code, never
// as the model sent it: no keys or tokens (secret_name names the environment variable the researcher fills in
// on System → Models), no unknown fields, a name that can't leave the integrations folder. It goes into
// <config>/integrations/<name>.toml (paths.Config: ~/.config/dixie/integrations on Linux) with its docs beside it
// (<name>.md), and is registered in the area's integrations table, its docs in the library, as `/integrate` does.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
	"dixie/internal/modelroles"
	"dixie/internal/paths"
)

// IntegrationsDir is where integration_add writes (the user integrations folder).
func IntegrationsDir() string { return filepath.Join(paths.Config(), "integrations") }

// Integration is one checked definition.
type Integration struct {
	Name         string `toml:"name"`
	Description  string `toml:"description"`
	BaseURL      string `toml:"base_url"`
	AuthHeader   string `toml:"auth_header"`
	AuthTemplate string `toml:"auth_template"`
	SecretName   string `toml:"secret_name"`
	KeyOptional  bool   `toml:"key_optional"`
	Approval     string `toml:"approval"`
}

var (
	integrationNameRx = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	secretNameRx      = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,63}$`)
	headerRx          = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	// what keys and tokens look like: provider prefixes, private keys, a bearer token, "key = value" with a long
	// value, and long runs of letters and digits (a placeholder like <your key> or YOUR_API_KEY passes)
	secretRx = []*regexp.Regexp{
		regexp.MustCompile(`\b(sk|pk|rk)[-_](live|test|proj|ant|or)?[-_]?[A-Za-z0-9_-]{16,}`),
		regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\b(ghp|gho|ghu|ghs|github_pat|glpat|xox[abprs]|hf)_?-?[A-Za-z0-9_]{16,}`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}`),
		regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
		regexp.MustCompile(`(?i)\b(bearer|token|basic)\s+[A-Za-z0-9._~+/=-]{20,}`),
		regexp.MustCompile(`(?i)\b(api[_-]?key|apikey|access[_-]?token|secret|password|passwd|token|auth)\b["']?\s*[:=]\s*["']?[A-Za-z0-9._~+/-]{12,}`),
		regexp.MustCompile(`(?i)[?&](api[_-]?key|apikey|key|token|access_token|sig|signature)=[A-Za-z0-9._~+/-]{8,}`),
		regexp.MustCompile(`\b[A-Za-z0-9_+/=-]*[0-9][A-Za-z0-9_+/=-]*[A-Za-z][A-Za-z0-9_+/=-]{30,}\b`),
	}
	// environment variables an integration must not send to another site: the database, the app's own
	// settings, and the model providers' keys
	reservedSecrets = map[string]bool{"DATABASE_URL": true, "PATH": true, "HOME": true, "OPENAI_API_KEY": true,
		"ANTHROPIC_API_KEY": true, "OPENROUTER_API_KEY": true, "GEMINI_API_KEY": true, "GOOGLE_API_KEY": true,
		"MISTRAL_API_KEY": true, "GROQ_API_KEY": true, "DEEPSEEK_API_KEY": true, "XAI_API_KEY": true, "ZAI_API_KEY": true,
		"TOGETHER_API_KEY": true, "FIREWORKS_API_KEY": true, "HF_TOKEN": true, "HUGGINGFACE_API_KEY": true}
)

func providerKey(name string) bool {
	for _, p := range modelroles.Providers {
		if p.KeyVar == name {
			return true
		}
	}
	return false
}

// looksSecret reports what in s looks like a key or token ("" when nothing does). Addresses and docs skip the
// last pattern (a long run of letters and digits), which a URL path can be.
func looksSecret(s string) string { return matchSecret(s, secretRx) }

func looksSecretInText(s string) string { return matchSecret(s, secretRx[:len(secretRx)-1]) }

func matchSecret(s string, rxs []*regexp.Regexp) string {
	for _, rx := range rxs {
		if m := rx.FindString(s); m != "" {
			if len(m) > 12 {
				m = m[:6] + "…"
			}
			return m
		}
	}
	return ""
}

// ParseIntegration checks a definition (the TOML the agent wrote) against the name it is to be saved under.
func ParseIntegration(name, src string) (*Integration, error) {
	if !integrationNameRx.MatchString(name) {
		return nil, fmt.Errorf("bad name %q: lower-case letters, digits, - and _, at most 40, starting with a letter or digit", name)
	}
	var in Integration
	md, err := toml.Decode(src, &in)
	if err != nil {
		return nil, fmt.Errorf("the definition is not valid TOML: %v", err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		var keys []string
		for _, k := range und {
			keys = append(keys, k.String())
		}
		return nil, fmt.Errorf("unknown field(s) %s: only name, description, base_url, auth_header, auth_template, "+
			"secret_name, key_optional and approval (a key goes in an environment variable, named by secret_name)", strings.Join(keys, ", "))
	}
	if in.Name == "" {
		in.Name = name
	}
	if in.Name != name {
		return nil, fmt.Errorf("the definition's name %q is not %q", in.Name, name)
	}
	if len([]rune(in.Description)) > 400 {
		return nil, errors.New("the description is over 400 characters")
	}
	b, err := url.Parse(in.BaseURL)
	switch {
	case in.BaseURL == "" || err != nil:
		return nil, errors.New("base_url is needed: the API's address, e.g. https://api.example.org/v1")
	case b.Scheme != "https" && b.Scheme != "http", b.Host == "":
		return nil, errors.New("base_url must be an http(s) address")
	case b.User != nil:
		return nil, errors.New("base_url must not hold a user name or password")
	case b.RawQuery != "" || b.Fragment != "":
		return nil, errors.New("base_url must not have a query or fragment (a key never goes in the address)")
	}
	if in.AuthHeader == "" {
		in.AuthHeader = "Authorization"
	}
	if !headerRx.MatchString(in.AuthHeader) {
		return nil, fmt.Errorf("auth_header %q is not a header name", in.AuthHeader)
	}
	if in.SecretName != "" {
		if !secretNameRx.MatchString(in.SecretName) {
			return nil, fmt.Errorf("secret_name %q must be an UPPER_CASE environment variable name, e.g. EXAMPLE_API_KEY", in.SecretName)
		}
		if reservedSecrets[in.SecretName] || providerKey(in.SecretName) || strings.HasPrefix(in.SecretName, "DIXIE_") || strings.HasPrefix(in.SecretName, "PG") {
			return nil, fmt.Errorf("secret_name %s is reserved (the app's own settings or a model provider's key): name a variable for this API, e.g. %s_API_KEY",
				in.SecretName, strings.ToUpper(strings.ReplaceAll(name, "-", "_")))
		}
		if in.AuthTemplate == "" {
			in.AuthTemplate = "Bearer {secret}"
		}
		if strings.Count(in.AuthTemplate, "{secret}") != 1 {
			return nil, errors.New("auth_template must hold {secret} once, where the key goes (e.g. \"Bearer {secret}\")")
		}
		if len(in.AuthTemplate) > 64 {
			return nil, errors.New("auth_template is too long: it is a prefix and {secret}, e.g. \"Bearer {secret}\"")
		}
	} else {
		if in.AuthTemplate != "" && in.AuthTemplate != "Bearer {secret}" {
			return nil, errors.New("auth_template without secret_name: name the key's environment variable, or leave both out for an open API")
		}
		in.AuthTemplate = "Bearer {secret}"
		in.KeyOptional = false
	}
	switch in.Approval {
	case "":
		in.Approval = "writes"
	case "always", "writes", "never":
	default:
		return nil, fmt.Errorf("approval %q is one of always, writes, never", in.Approval)
	}
	for field, v := range map[string]string{"description": in.Description, "base_url": in.BaseURL,
		"auth_template": strings.ReplaceAll(in.AuthTemplate, "{secret}", "")} {
		m := looksSecret(v)
		if field == "base_url" {
			m = looksSecretInText(v)
		}
		if m != "" {
			return nil, fmt.Errorf("%s holds what looks like a key or token (%s): keys never go in the definition; "+
				"name an environment variable with secret_name instead", field, m)
		}
	}
	return &in, nil
}

// TOML is the file integration_add writes.
func (in *Integration) TOML(docs string) []byte {
	var b bytes.Buffer
	b.WriteString("# Written by the Source builder (integration_add). No key in here: set " + or(in.SecretName, "(none needed)") +
		" on System → Models → Keys for integrations.\n")
	enc := toml.NewEncoder(&b)
	type out struct {
		Integration
		Docs string `toml:"docs,omitempty"`
	}
	if err := enc.Encode(out{*in, docs}); err != nil {
		panic(err) // a struct of strings and a bool always encodes
	}
	return b.Bytes()
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// writeFile writes data to dir/name atomically; name is checked to stay in dir.
func writeFile(dir, name string, data []byte) (string, error) {
	target := filepath.Join(dir, name)
	if rel, err := filepath.Rel(dir, target); err != nil || rel != name || strings.Contains(rel, string(filepath.Separator)) {
		return "", fmt.Errorf("bad file name %q", name)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return target, os.Rename(tmp.Name(), target)
}

func integrationAddTool(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	name := strings.TrimSpace(a.Str("name", ""))
	in, err := ParseIntegration(name, a.Str("toml", ""))
	if err != nil {
		return "", agent.Errorf("not added: %s", err.Error())
	}
	docs := strings.TrimSpace(a.Str("docs", ""))
	if len(docs) > 200_000 {
		return "", agent.Errorf("not added: the docs are over 200,000 characters; keep the endpoints the researcher needs")
	}
	if m := looksSecretInText(docs); m != "" {
		return "", agent.Errorf("not added: the docs hold what looks like a key or token (%s); use a placeholder such as <API key>", m)
	}
	dir := IntegrationsDir()
	file := name + ".toml"
	if _, err := os.Stat(filepath.Join(dir, file)); err == nil && !a.Bool("replace", false) {
		return "", agent.Errorf("not added: %s exists already; say replace=true to replace it (after the researcher agrees)", file)
	}
	var exists bool
	env.DB.QueryRow(ctx, "SELECT true FROM integrations WHERE lower(name)=lower($1)", name).Scan(&exists)
	if exists && !a.Bool("replace", false) {
		return "", agent.Errorf("not added: an integration named %s is registered already; say replace=true to replace it", name)
	}
	docsFile := ""
	if docs != "" {
		docsFile = name + ".md"
		if _, err := writeFile(dir, docsFile, []byte(docs+"\n")); err != nil {
			return "", err
		}
	}
	path, err := writeFile(dir, file, in.TOML(docsFile))
	if err != nil {
		return "", err
	}
	var docID *int64
	docNote := "no docs given"
	if docs != "" {
		if env.Models == nil {
			docNote = "docs saved beside it; not in the library (the knowledge base is unavailable)"
		} else {
			id, _, err := clijobs.IngestText(ctx, cliEnv(env), "API docs: "+name, "integration://"+name, docs,
				[]string{"integration", "integration-" + name}, or(call.Agent.Name, "source-builder"), "text")
			if err != nil {
				return "", err
			}
			docID, docNote = &id, fmt.Sprintf("docs in the library as doc %d (read_integration_docs)", id)
		}
	}
	var secret any
	if in.SecretName != "" {
		secret = in.SecretName
	}
	if _, err := env.DB.Exec(ctx, `INSERT INTO integrations(name, description, base_url, auth_header, auth_template, secret_name,
		approval, docs_document_id, key_optional) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT (name) DO UPDATE SET description=EXCLUDED.description, base_url=EXCLUDED.base_url,
		auth_header=EXCLUDED.auth_header, auth_template=EXCLUDED.auth_template, secret_name=EXCLUDED.secret_name,
		approval=EXCLUDED.approval, docs_document_id=coalesce(EXCLUDED.docs_document_id, integrations.docs_document_id),
		key_optional=EXCLUDED.key_optional`,
		in.Name, in.Description, in.BaseURL, in.AuthHeader, in.AuthTemplate, secret, in.Approval, docID, in.KeyOptional); err != nil {
		return "", err
	}
	out := fmt.Sprintf("Added the integration %q (%s, approval %s): wrote %s; %s.", in.Name, in.BaseURL, in.Approval, path, docNote)
	switch {
	case in.SecretName == "":
		out += " It needs no key: test it with call_api now."
	case os.Getenv(in.SecretName) == "" && in.KeyOptional:
		out += fmt.Sprintf(" It works without a key; for steady access the researcher can set %s on System → Models → Keys for integrations.", in.SecretName)
	case os.Getenv(in.SecretName) == "":
		out += fmt.Sprintf(" It needs a key: ask the researcher to set %s on System → Models → Keys for integrations, then test it with call_api. Never ask them to paste the key into the chat.", in.SecretName)
	default:
		out += fmt.Sprintf(" %s is set: test it with call_api now.", in.SecretName)
	}
	return out, nil
}
