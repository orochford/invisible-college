package library

// graph_extract (dixie/graph_tools.py), on the import's Go port of it (internal/clijobs/graphextract.go).

import (
	"context"

	"dixie/internal/clijobs"
)

func init() {
	add("graph_extract", params("", "document_id!", "scope", "start", "count", "model"), graphExtractTool)
}

func graphExtractTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("document_id", 0)
	if err != nil {
		return "", err
	}
	scope, err := a.Str("scope", "marks")
	if err != nil {
		return "", err
	}
	start, err := a.Int("start", 1)
	if err != nil {
		return "", err
	}
	count, err := a.Int("count", 5)
	if err != nil {
		return "", err
	}
	model, err := a.Str("model", "small")
	if err != nil {
		return "", err
	}
	env := t.jobsEnv()
	if t.env.LLM != nil {
		env.LLM = t.env.LLM
	}
	return clijobs.GraphExtract(ctx, env, id, scope, int(start), int(count), model, t.agentName())
}
