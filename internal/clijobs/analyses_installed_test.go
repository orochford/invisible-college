package clijobs

import (
	"context"
	"strings"
	"testing"

	"dixie/internal/analyses"
)

// Every analysis on System → Analyses runs the way the installed app runs it: no source checkout (Repo is empty)
// and an empty, newly made database. Each must either finish or fail with a plain reason, never because a file
// that only exists in the git checkout is missing (refcounts did, in 0.3.1).
func TestAnalysesRunWithoutACheckout(t *testing.T) {
	d := newDB(t)
	ctx := context.Background()
	t.Setenv("DIXIE_REPO", t.TempDir()) // anything that still looks up the checkout finds an empty folder
	s := Setup{Pool: d.Pool, Workspace: d.WS, DSN: d.DSN}
	for i := range analyses.All {
		a := &analyses.All[i]
		switch a.ID {
		case "geocode", "knownanimals", "habitat": // they call public services per report; none here, but skip the network
			continue
		}
		argv := a.Command(ctx, d.Pool, d.WS) // no model is set up here, so it adds the no-model options itself
		err := RunInline(ctx, s, argv)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		t.Logf("%-18s %v → %s", a.ID, argv, firstLine(msg))
		low := strings.ToLower(msg)
		if strings.Contains(low, "no such file") || strings.Contains(low, "filenotfound") ||
			strings.Contains(low, "cannot find the path") || strings.Contains(low, "panic") {
			t.Errorf("%s needs a file the installed app does not have: %s", a.ID, msg)
		}
	}
}

func firstLine(s string) string {
	if s == "" {
		return "ok"
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
