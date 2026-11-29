package clijobs

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Entry points for the agents' tools (internal/tools/webtools): case_dossier (dossier.case_dossier) and
// claim_lineage (claims.claim_lineage), on the same code as the dossier and claims --claim commands.

// ToolError is a failure the tool shows the model as "Error: <msg>" (Python's ToolError).
type ToolError struct{ Msg string }

func (e *ToolError) Error() string { return e.Msg }

// CaseDossier builds a dossier (dossier.build) and words the tool's reply.
func (e *Env) CaseDossier(ctx context.Context, incident, model, createdBy string) (string, error) {
	res, err := e.dosBuild(ctx, incident, model, createdBy)
	if err != nil {
		return "", err
	}
	if res.choices != nil {
		lines := []string{"Several incidents match; call again with one of these:"}
		for _, c := range res.choices {
			lines = append(lines, "- "+c.query+": "+c.label)
		}
		return strings.Join(lines, "\n"), nil
	}
	if res.errMsg != "" {
		return "", &ToolError{res.errMsg}
	}
	doc := "None"
	if res.docID != nil {
		doc = fmt.Sprint(*res.docID)
	}
	c := dosChecked{counts: res.check}
	return fmt.Sprintf("Dossier on %s: %d report(s), saved as library doc %s (%s). Summary check: %d verified, %d partly, "+
		"%d left out.\n\n", res.label, res.reports, doc, res.path, c.count("verified"), c.count("partial"), len(res.dropped)) + res.md, nil
}

// ClaimLineage is the claim_lineage tool: the lineage of a thread, claim entity or claim words, described with at
// most limit sources. An unknown claim is a ToolError.
func (e *Env) ClaimLineage(ctx context.Context, claim string, limit int) (string, error) {
	lin, err := claimLineage(ctx, e, claim)
	var pe *PyError
	if errors.As(err, &pe) && pe.Type == "ValueError" {
		return "", &ToolError{pe.Msg}
	}
	if err != nil {
		return "", err
	}
	return describeLineage(lin, limit), nil
}

// toolArgs parses a command line for a tool the way the CLI would (the options the Python tool passes).
func toolArgs(cmd string, argv ...string) (Args, error) {
	c := commands[cmd]
	return parse(c.Name, c.Opts, c.Pos, argv)
}

// ImportFolder is the import_folder tool (job_tools.import_folder): import_drop of a workspace path, with the
// tool's lines (importer.summary and the first 60 imported documents).
func (e *Env) ImportFolder(ctx context.Context, path, collection string, graph bool) (string, error) {
	argv := []string{path}
	if collection != "" {
		argv = append(argv, "--collection", collection)
	}
	if graph {
		argv = append(argv, "--graph")
	}
	a, err := toolArgs("import", argv...)
	if err != nil {
		return "", err
	}
	rs, err := e.jobImport(ctx, a, path, "")
	if err != nil {
		return "", err
	}
	return importToolLines(rs), nil
}

func importToolLines(rs []*fileResult) string {
	lines := []string{importSummary(rs)}
	n := 0
	for _, r := range rs {
		if r.Status != "imported" || n >= 60 {
			continue
		}
		n++
		doc := "None"
		if r.DocID != nil {
			doc = fmt.Sprint(*r.DocID)
		}
		l := fmt.Sprintf("- doc %s %s: %s (%d page(s)", doc, r.Kind, r.Title, r.Pages)
		if r.Message != "" {
			l += "; " + r.Message
		}
		lines = append(lines, l+")")
	}
	return strings.Join(lines, "\n")
}

// FetchFiles is the fetch_files tool (job_tools.fetch_files over cli.job_fetch).
func (e *Env) FetchFiles(ctx context.Context, url, collection string, importAfter, graph bool, follow string, dryRun bool) (string, error) {
	argv := []string{url}
	if collection != "" {
		argv = append(argv, "--collection", collection)
	}
	if graph {
		argv = append(argv, "--graph")
	}
	a, err := toolArgs("fetch", argv...)
	if err != nil {
		return "", err
	}
	into := filepath.Join(e.Workspace, "downloads", "release")
	if collection != "" {
		into = filepath.Join(e.Workspace, "collections", slugify(collection, 60))
	}
	var fol *regexp.Regexp
	if follow != "" {
		if fol, err = regexp.Compile(pyPattern(follow)); err != nil {
			return "", &PyError{"error", err.Error()} // re.error
		}
	}
	res, err := fetchListing(ctx, e, url, into, 2048, fol, 20, dryRun, nil, false)
	if err != nil {
		return "", err
	}
	if dryRun {
		return fmt.Sprintf("%d file link(s):\n", len(res.Links)) + strings.Join(res.Links, "\n"), nil
	}
	var imported []*fileResult
	if importAfter {
		if imported, err = e.jobImport(ctx, a, into, url); err != nil {
			return "", err
		}
	}
	out := fmt.Sprintf("downloaded %d, skipped %d, failed %d of %d link(s)", len(res.Downloaded), len(res.Skipped), len(res.Failed), len(res.Links))
	if len(res.Links) == 0 {
		out += "\nThe page links to no files Dixie can import. If the URL is meant to be a document itself " +
			"(an HTML article), use ingest_url instead."
	}
	for i, s := range res.Skipped {
		if i == 15 {
			break
		}
		out += "\nskipped " + s[0] + ": " + s[1]
	}
	for i, f := range res.Failed {
		if i == 15 {
			break
		}
		out += "\nfailed " + f[0] + ": " + f[1]
	}
	if len(imported) > 0 {
		out += "\n" + importSummary(imported)
	}
	return out, nil
}
