package library

// graph_cleanup (dixie/analysis_tools.py over graph_clean.clean_graph), on the graph-clean command's Go port.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"dixie/internal/clijobs"
)

func init() {
	add("graph_cleanup", params("", "apply", "review"), graphCleanupTool)
}

func graphCleanupTool(ctx context.Context, t *tc, a *Args) (string, error) {
	apply, review := a.Bool("apply", false), a.Bool("review", true)
	argv := []string{"graph-clean"}
	if apply {
		argv = append(argv, "--apply")
	}
	if !review {
		argv = append(argv, "--no-review")
	}
	env := t.jobsEnv()
	if t.env.LLM != nil {
		env.LLM = t.env.LLM
	}
	res, err := clijobs.Run(ctx, env, argv)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(res["result"])
	if err != nil {
		return "", err
	}
	var r map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&r); err != nil {
		return "", err
	}
	s := func(k string) string { return pyStrJSON(r[k]) }
	verb, merged, after := "Would delete", "would merge", "…"
	if apply {
		verb, merged, after = "Deleted", "merged", s("entities_after")
	}
	out := fmt.Sprintf("%s %s junk entities (%s relations); %s %s exact and %s reviewed duplicates (%s of %s candidate pairs confirmed). "+
		"Entities %s → %s.\nLog: %s", verb, s("junk"), s("junk_relations"), merged, s("exact_merged"), s("review_merged"),
		s("confirmed"), s("candidates"), s("entities_before"), after, s("log"))
	if truthyAny(r["backup"]) {
		out += "\nBackup: " + s("backup")
	}
	return out, nil
}

func truthyAny(v any) bool {
	b, _ := json.Marshal(v)
	return truthy(b)
}
