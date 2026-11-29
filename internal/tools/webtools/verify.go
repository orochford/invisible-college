package webtools

import (
	"context"
	"strings"

	"dixie/internal/agent"
	sc "dixie/internal/sourcecheck"
)

// verify: check_sources, check_text, check_page (tools.py, through internal/sourcecheck as sourcecheck_host).

func init() {
	add("check_sources", checkSources, hasDB)
	add("check_text", checkText, hasDB)
	add("check_page", checkPage, hasDB)
}

// site is tools._site: the database name (the source checker's site key).
func site(env *agent.NativeEnv) string { return env.DB.Config().ConnConfig.Database }

// valueErrs are sourcecheck_host's ValueErrors (the tool shows them as its own errors).
var valueErrs = []string{"no citations to check", "at most ", "citation ", "policy must be one of", "an http(s) url is required"}

func scErr(err error) error {
	for _, p := range valueErrs {
		if strings.HasPrefix(err.Error(), p) {
			return agent.Errorf("%s", err.Error())
		}
	}
	return err
}

func runCheck(ctx context.Context, env *agent.NativeEnv, call agent.Call, cits []sc.CitationIn, policy string, paraphrase bool) (string, error) {
	o := sc.CheckOpts{Policy: policy, DocumentRef: "agent:" + call.Agent.Name, TriggeredBy: call.Agent.Name, DeadlineS: sc.FloatNum(90)}
	if paraphrase {
		o.Methods = []string{"exact_passage", "figures", "names", "dates", "regex_patterns", "jev_paraphrase"}
		o.DeadlineS = sc.FloatNum(180)
	}
	if o.Policy == "" {
		o.Policy = "open_web_research"
	}
	res, err := sc.CheckCitations(ctx, env.DB, site(env), cits, o)
	if err != nil {
		return "", scErr(err)
	}
	return truncate(PyIndent1(sc.Summarize(res))), nil
}

func checkSources(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	var cits []sc.CitationIn
	raw, _ := a["citations"].([]any)
	for i, c := range raw {
		m, ok := c.(map[string]any)
		if !ok {
			return "", &AttributeError{"'" + pyTypeName(c) + "' object has no attribute 'get'"}
		}
		ci := sc.CitationIn{URL: strOf(m["url"]), Claim: strOf(m["claim"])}
		if pyTruthy(m["ref"]) {
			ci.Ref = agent.PyStr(m["ref"])
		}
		if pyTruthy(m["title"]) {
			ci.Title = agent.PyStr(m["title"])
		}
		if pyTruthy(m["quote"]) {
			ci.Quote = agent.PyStr(m["quote"])
		}
		_ = i
		cits = append(cits, ci)
	}
	return runCheck(ctx, env, call, cits, a.Str("policy", "open_web_research"), a.Bool("paraphrase", false))
}

// strOf is str(c.get(k) or "").
func strOf(v any) string {
	if !pyTruthy(v) {
		return ""
	}
	return agent.PyStr(v)
}

func checkText(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	cits := sc.CitationsFromText(a.Str("text", ""), nil, 0)
	if len(cits) == 0 {
		return "No citations found: the text has no sentence with a markdown link [title](url).", nil
	}
	return runCheck(ctx, env, call, cits, a.Str("policy", "open_web_research"), false)
}

func checkPage(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	rec, err := sc.CheckPageURL(ctx, env.DB, site(env), a.Str("url", ""), a.Bool("fresh", false), nil)
	if err != nil {
		return "", scErr(err)
	}
	d := rec.Py().(*sc.Obj)
	out := &sc.Obj{}
	for _, k := range []string{"url", "canonical_url", "final_url", "identity", "liveness", "quality", "page_title", "published", "article_id"} {
		out.Set(k, d.Get(k))
	}
	var method, chars any
	if rec.Capture != nil {
		cp := rec.Capture.Py().(*sc.Obj)
		method, chars = cp.Get("method"), cp.Get("chars")
	}
	out.Set("fetched_via", method).Set("chars", chars)
	fs := []any{}
	for _, f := range rec.Findings {
		fo := f.Py().(*sc.Obj)
		fs = append(fs, sc.O("check", fo.Get("check"), "outcome", fo.Get("outcome"), "why", fo.Get("why")))
	}
	out.Set("findings", fs)
	return PyIndent1(out), nil
}

type AttributeError struct{ Msg string }

func (e *AttributeError) Error() string { return e.Msg }

// PyIndent1 is json.dumps(v, ensure_ascii=False, indent=1, default=str) for the source checker's values.
func PyIndent1(v any) string { return PyIndent(v, 1) }

// PyIndent is json.dumps(v, ensure_ascii=False, indent=n).
func PyIndent(v any, n int) string {
	parsed, err := sc.DecodeOrdered([]byte(sc.PyJSONUnicode(v)))
	if err != nil {
		return sc.PyJSONUnicode(v)
	}
	var b strings.Builder
	writeIndent(&b, parsed, n, 0)
	return b.String()
}

func writeIndent(b *strings.Builder, v any, ind, depth int) {
	pad := func(d int) { b.WriteString("\n" + strings.Repeat(" ", ind*d)) }
	switch x := v.(type) {
	case *sc.Obj:
		if len(x.Keys) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteString("{")
		for i, k := range x.Keys {
			if i > 0 {
				b.WriteString(",")
			}
			pad(depth + 1)
			b.WriteString(sc.PyJSONUnicode(k) + ": ")
			writeIndent(b, x.Vals[i], ind, depth+1)
		}
		pad(depth)
		b.WriteString("}")
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteString("[")
		for i, e := range x {
			if i > 0 {
				b.WriteString(",")
			}
			pad(depth + 1)
			writeIndent(b, e, ind, depth+1)
		}
		pad(depth)
		b.WriteString("]")
	default:
		b.WriteString(sc.PyJSONUnicode(x))
	}
}

func pyTypeName(v any) string {
	switch v.(type) {
	case []any:
		return "list"
	case string:
		return "str"
	case bool:
		return "bool"
	case nil:
		return "NoneType"
	}
	if n, ok := v.(interface{ String() string }); ok && strings.ContainsAny(n.String(), ".eE") {
		return "float"
	}
	return "int"
}
