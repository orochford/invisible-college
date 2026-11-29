package webtools

import (
	"context"
	"errors"
	"net/http"
	"time"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
)

// case_dossier (dossier.py) and claim_lineage (claims.py), on internal/clijobs' dossier and claims code.

func init() {
	add("case_dossier", caseDossier, hasDB)
	add("claim_lineage", claimLineageTool, hasDB)
}

func cliEnv(env *agent.NativeEnv) *clijobs.Env {
	return &clijobs.Env{Pool: env.DB, Workspace: workspace(env), Repo: env.Repo, HTTP: &http.Client{Timeout: 30 * time.Second},
		WorkerURL: env.Worker, Embed: env.Models, NoSightings: env.Has != nil && !env.Has("sightings"),
		NoSky: env.Has != nil && !env.Has("sky"), Creatures: env.Has != nil && env.Has("creatures")}
}

func cliErr(err error) error {
	var te *clijobs.ToolError
	if errors.As(err, &te) {
		return agent.Errorf("%s", te.Msg)
	}
	var pe *clijobs.PyError
	if errors.As(err, &pe) {
		return &pyTyped{pe.Type, pe.Msg}
	}
	return err
}

// pyTyped prints as "Error: <Type>: <msg>" (agent.NativeExact names Go types; this one carries Python's).
type pyTyped struct{ typ, msg string }

func (e *pyTyped) Error() string  { return e.msg }
func (e *pyTyped) PyType() string { return e.typ }

func caseDossier(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	by := call.Agent.Name
	if by == "" {
		by = "dossier"
	}
	out, err := cliEnv(env).CaseDossier(ctx, a.Str("incident", ""), a.Str("model", "small"), by)
	if err != nil {
		return "", cliErr(err)
	}
	return truncate(out), nil
}

func claimLineageTool(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	limit, err := intArg(a, "limit", 25)
	if err != nil {
		return "", err
	}
	if limit == 0 {
		limit = 25
	}
	out, err := cliEnv(env).ClaimLineage(ctx, a.Str("claim", ""), clamp(limit, 1, 100))
	if err != nil {
		return "", cliErr(err)
	}
	return out, nil
}
