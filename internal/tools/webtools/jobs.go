package webtools

import (
	"context"
	"fmt"
	"strings"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
)

// jobs: import_folder and fetch_files run the Go import pipeline (internal/clijobs), deep_research the research
// command (clijobs.Env.ResearchJob, whose web searches are web_search's).

func init() {
	add("import_folder", importFolder, hasDB)
	add("fetch_files", fetchFiles, hasDB)
	add("deep_research", deepResearch, hasDB)
	clijobs.WebSearch = func(ctx context.Context, query string, maxResults int) (string, error) {
		out, err := webSearchQuery(ctx, query, maxResults)
		if err != nil { // named as Python names them (ConnectError, ReadTimeout, ToolError, ...)
			return "", &clijobs.PyError{Type: agent.PyErrName(err), Msg: err.Error()}
		}
		return out, nil
	}
}

// deepResearch is job_tools.deep_research: job_research with the tool's arguments; the report, cut to length.
func deepResearch(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	o := clijobs.DefaultResearchOptions()
	o.Depth = a.Str("depth", "standard")
	o.LibraryTags = a.StrList("tags")
	o.UseWeb = !a.Bool("library_only", false)
	res, err := cliEnv(env).ResearchJob(ctx, a.Str("topic", ""), o, a.StrList("collections"))
	if err != nil {
		return "", cliErr(err)
	}
	doc := "None"
	if res.DocID != 0 {
		doc = fmt.Sprint(res.DocID)
	}
	return truncate(fmt.Sprintf("Report saved to %s (library doc %s, sources tagged #%s).\n\n%s", res.Path, doc, res.Tag, res.Report)), nil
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
