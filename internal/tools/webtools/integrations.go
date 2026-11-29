package webtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"dixie/internal/agent"
	"dixie/internal/rag"
	sc "dixie/internal/sourcecheck"
)

// integrations: list_integrations, read_integration_docs, call_api (tools.py). Keys come from the environment
// (secrets.env is loaded into it at start, as secrets.load_into_env) and never reach the model.

func init() {
	add("list_integrations", listIntegrations, hasDB)
	add("read_integration_docs", readIntegrationDocs, hasDB)
	add("call_api", callAPI, hasDB)
}

type integration struct {
	Name, Description, BaseURL, AuthHeader, AuthTemplate string
	SecretName                                          *string
	Approval                                            string
	DocsDocumentID                                      *int64
	KeyOptional                                         bool
}

const integrationCols = "name, description, base_url, auth_header, auth_template, secret_name, approval, docs_document_id, key_optional"

func scanIntegration(row pgx.Row) (*integration, error) {
	var i integration
	err := row.Scan(&i.Name, &i.Description, &i.BaseURL, &i.AuthHeader, &i.AuthTemplate, &i.SecretName, &i.Approval, &i.DocsDocumentID, &i.KeyOptional)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &i, err
}

func getIntegration(ctx context.Context, env *agent.NativeEnv, name string) (*integration, error) {
	return scanIntegration(env.DB.QueryRow(ctx, "SELECT "+integrationCols+" FROM integrations WHERE lower(name)=lower($1)", name))
}

func secretName(i *integration) string {
	if i.SecretName == nil {
		return ""
	}
	return *i.SecretName
}

// secret is secrets.get: the environment.
func secret(name string) string {
	if name == "" {
		return ""
	}
	return os.Getenv(name)
}

func listIntegrations(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	rows, err := env.DB.Query(ctx, "SELECT "+integrationCols+" FROM integrations ORDER BY name")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		i, err := scanIntegration(rows)
		if err != nil {
			return "", err
		}
		key := "set"
		if sn := secretName(i); sn != "" && secret(sn) == "" {
			key = "MISSING: " + sn
		}
		docs := "none"
		if i.DocsDocumentID != nil && *i.DocsDocumentID != 0 {
			docs = fmt.Sprintf("doc %d", *i.DocsDocumentID)
		}
		lines = append(lines, fmt.Sprintf("- %s: %s — %s [key %s; approval %s; docs %s]", i.Name, i.BaseURL,
			or(i.Description, "no description"), key, i.Approval, docs))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "No integrations registered.", nil
	}
	return strings.Join(lines, "\n"), nil
}

func pyIsDigitStr(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) && !unicode.Is(unicode.No, r) {
			return false
		}
	}
	return true
}

// documentText is repo.get_document's text: the pages (labelled when there are several), else the chunks.
func documentText(ctx context.Context, env *agent.NativeEnv, id int64) (string, bool, error) {
	var one int
	if err := env.DB.QueryRow(ctx, "SELECT 1 FROM documents WHERE id=$1", id).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	collect := func(q string) ([][2]string, error) {
		rows, err := env.DB.Query(ctx, q, id)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out [][2]string
		for rows.Next() {
			var l, t string
			if err := rows.Scan(&l, &t); err != nil {
				return nil, err
			}
			out = append(out, [2]string{l, t})
		}
		return out, rows.Err()
	}
	pages, err := collect("SELECT label, text FROM doc_pages WHERE document_id=$1 ORDER BY idx")
	if err != nil {
		return "", false, err
	}
	var parts []string
	if len(pages) > 0 {
		for _, p := range pages {
			head := ""
			if len(pages) > 1 {
				if pyIsDigitStr(p[0]) {
					head = "[p. " + p[0] + "]\n"
				} else {
					head = "[" + p[0] + "]\n"
				}
			}
			parts = append(parts, head+p[1])
		}
	} else {
		chunks, err := collect("SELECT '', content FROM chunks WHERE document_id=$1 ORDER BY idx")
		if err != nil {
			return "", false, err
		}
		for _, c := range chunks {
			parts = append(parts, c[1])
		}
	}
	return strings.Join(parts, "\n\n"), true, nil
}

func readIntegrationDocs(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	name := a.Str("integration", "")
	i, err := getIntegration(ctx, env, name)
	if err != nil {
		return "", err
	}
	if i == nil {
		return "", agent.Errorf("no integration '%s'", name)
	}
	if i.DocsDocumentID == nil || *i.DocsDocumentID == 0 {
		return fmt.Sprintf("%s has no docs registered. Base URL %s. %s", i.Name, i.BaseURL, i.Description), nil
	}
	if q := a.Str("query", ""); q != "" && env.Models != nil {
		res, err := rag.Search(ctx, env.DB, env.Models, q, rag.Options{TopK: 6, Tags: []string{"integration-" + strings.ToLower(i.Name)},
			Collections: call.Turn.Collections, Documents: call.Turn.Documents})
		if err != nil {
			return "", err
		}
		var parts []string
		for _, c := range res.Chunks {
			if c.DocumentID == *i.DocsDocumentID {
				parts = append(parts, c.Content)
			}
		}
		if len(parts) > 0 {
			return truncate(strings.Join(parts, "\n\n---\n\n")), nil
		}
	}
	text, ok, err := documentText(ctx, env, *i.DocsDocumentID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "Docs document was deleted.", nil
	}
	return truncate(fmt.Sprintf("# %s API docs (base %s)\n\n%s", i.Name, i.BaseURL, text)), nil
}

// httpxParam is how httpx writes a query value: str as is, bools lower-case, None empty, numbers as str().
func httpxParam(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case bool:
		if x {
			return "true"
		}
		return "false"
	case string:
		return x
	}
	return agent.PyStr(v)
}

// writeCompact is httpx's json= encoding (0.28): json.dumps(ensure_ascii=False, separators=(",", ":")).
func writeCompact(b *strings.Builder, v any) {
	switch x := v.(type) {
	case *sc.Obj:
		b.WriteString("{")
		for i, k := range x.Keys {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(sc.PyJSONUnicode(k) + ":")
			writeCompact(b, x.Vals[i])
		}
		b.WriteString("}")
	case []any:
		b.WriteString("[")
		for i, e := range x {
			if i > 0 {
				b.WriteString(",")
			}
			writeCompact(b, e)
		}
		b.WriteString("]")
	default:
		b.WriteString(sc.PyJSONUnicode(x))
	}
}

func callAPI(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	name := a.Str("integration", "")
	i, err := getIntegration(ctx, env, name)
	if err != nil {
		return "", err
	}
	if i == nil {
		return "", agent.Errorf("no integration '%s'; see list_integrations", name)
	}
	method := strings.ToUpper(a.Str("method", ""))
	base := strings.TrimRight(i.BaseURL, "/") + "/"
	bu, err := url.Parse(base)
	if err != nil {
		return "", &ValueError{err.Error()}
	}
	ref, err := url.Parse(strings.TrimLeft(a.Str("path", ""), "/"))
	if err != nil {
		return "", &ValueError{err.Error()}
	}
	full := bu.ResolveReference(ref)
	u := full.String()
	if full.Host != bu.Host || !strings.HasPrefix(u, strings.TrimRight(base, "/")) {
		return "", agent.Errorf("path must stay under the integration's base URL")
	}
	sn := secretName(i)
	key := secret(sn)
	if sn != "" && key == "" && !i.KeyOptional {
		return "", agent.Errorf("API key %s is not set; ask the operator to run /key %s", sn, sn)
	}
	// The approval itself was asked by the loop (agent.callAPIApproval, the same rule); a call that needed it
	// and wasn't approved is refused here, as the Python tool's own check does.
	ov, _ := agent.LoadOverrides(ctx, env.DB)
	mode := ov["call_api"].Approval
	ask := mode == "always" || (mode != "never" && (i.Approval == "always" || (i.Approval == "writes" && method != "GET")))
	if ask && !call.Approved {
		return "The operator denied this API call. Do not retry it.", nil
	}
	t, err := intArg(a, "timeout", 60)
	if err != nil {
		return "", err
	}
	var rawArgs map[string]json.RawMessage
	json.Unmarshal(call.Args, &rawArgs)
	reqURL := *full
	if q, err := sc.DecodeOrdered(rawArgs["query"]); err == nil {
		if qo, ok := q.(*sc.Obj); ok && len(qo.Keys) > 0 {
			var extra []string
			for n, k := range qo.Keys {
				v := qo.Vals[n]
				if l, ok := v.([]any); ok {
					for _, e := range l {
						extra = append(extra, url.QueryEscape(k)+"="+url.QueryEscape(httpxParam(e)))
					}
					continue
				}
				extra = append(extra, url.QueryEscape(k)+"="+url.QueryEscape(httpxParam(v)))
			}
			if reqURL.RawQuery != "" {
				reqURL.RawQuery += "&"
			}
			reqURL.RawQuery += strings.Join(extra, "&")
		}
	}
	var body io.Reader
	if jb, err := sc.DecodeOrdered(rawArgs["json_body"]); err == nil && jb != nil {
		var b strings.Builder
		writeCompact(&b, jb)
		body = strings.NewReader(b.String())
	}
	req, err := http.NewRequestWithContext(ctx, method, reqURL.String(), body)
	if err != nil {
		return "", err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "dixie/0.1")
	if key != "" {
		req.Header.Set(i.AuthHeader, strings.ReplaceAll(i.AuthTemplate, "{secret}", key))
	}
	resp, err := httpxClient(time.Duration(clamp(t, 1, 300))*time.Second, false).Do(req)
	if err != nil {
		return "", httpErr(redactErr(err, key))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	text := respText(resp, raw)
	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "json") {
		if parsed, err := sc.DecodeOrdered(raw); err == nil {
			text = PyIndent(parsed, 2)
		}
	} else if strings.Contains(ct, "html") {
		text = blankRe.ReplaceAllString(stripHTML(text), "\n\n")
	}
	if key != "" {
		text = strings.ReplaceAll(text, key, "[redacted]")
	}
	if _, ok := resp.Header["Content-Type"]; !ok {
		ct = "-"
	}
	return truncate(fmt.Sprintf("HTTP %d %s %s\ncontent-type: %s\n\n%s", resp.StatusCode, method, u, ct, text)), nil
}


// redactErr keeps a key out of a transport error's text.
func redactErr(err error, key string) error {
	if key == "" || !strings.Contains(err.Error(), key) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), key, "[redacted]"))
}
