package webtools

import (
	"context"
	"strings"

	"dixie/internal/agent"
)

// jobs: import_folder and fetch_files run the Go import pipeline (internal/clijobs). deep_research stays bridged:
// the research command is still Python.

func init() {
	add("import_folder", importFolder, hasDB)
	add("fetch_files", fetchFiles, hasDB)
}

func importFolder(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	target, err := agent.ResolveInWorkspace(workspace(env), a.Str("path", ""))
	if err != nil {
		return "", err
	}
	out, err := cliEnv(env).ImportFolder(ctx, target, a.Str("collection", ""), a.Bool("graph", false))
	if err != nil {
		return "", cliErr(err)
	}
	return truncate(out), nil
}

func fetchFiles(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	u := a.Str("url", "")
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return "", agent.Errorf("give an http(s) URL")
	}
	dry := a.Bool("dry_run", false)
	out, err := cliEnv(env).FetchFiles(ctx, u, a.Str("collection", ""), a.Bool("import_after", true) && !dry,
		a.Bool("graph", false), a.Str("follow", ""), dry)
	if err != nil {
		return "", cliErr(err)
	}
	return truncate(out), nil
}
