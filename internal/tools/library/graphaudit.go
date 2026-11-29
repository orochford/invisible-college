package library

// graph_audit and graph_split (dixie/graph_tools.py over graph_audit.audit and split_entity).

import (
	"context"
	"fmt"
	"strings"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
	"dixie/internal/web"
)

func init() {
	add("graph_audit", params("", "limit", "type"), graphAuditTool)
	add("graph_split", params("", "entity_id!", "aliases!", "new_name", "new_type"), graphSplitTool)
}

func graphAuditTool(ctx context.Context, t *tc, a *Args) (string, error) {
	limit, err := a.Int("limit", 20)
	if err != nil {
		return "", err
	}
	typ, err := a.Str("type", "")
	if err != nil {
		return "", err
	}
	found, err := clijobs.GraphAudit(ctx, t.jobsEnv(), int(min(max(1, limit), 100)), typ)
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "no suspect entities found", nil
	}
	var lines []string
	for _, f := range found {
		lines = append(lines, fmt.Sprintf("- entity %d '%s' (%s, %d links, %d sources, %d aliases)", f.ID, f.Name, f.Type, f.Degree,
			f.Sources, f.NAliases))
		for _, p := range f.Problems {
			lines = append(lines, "    "+p.Kind+": "+p.Detail)
		}
	}
	return agent.Truncate(strings.Join(lines, "\n"), agent.MaxOutput), nil
}

func graphSplitTool(ctx context.Context, t *tc, a *Args) (string, error) {
	id, err := a.Int("entity_id", 0)
	if err != nil {
		return "", err
	}
	aliases, err := a.Strs("aliases")
	if err != nil {
		return "", err
	}
	newName, err := a.Str("new_name", "")
	if err != nil {
		return "", err
	}
	newType, err := a.Str("new_type", "")
	if err != nil {
		return "", err
	}
	r, err := web.SplitEntity(ctx, t.db(), id, aliases, newName, newType)
	if err != nil {
		if se, ok := err.(*web.SplitError); ok {
			return "", toolErr("%s", se.Msg)
		}
		return "", err
	}
	kind := "existing "
	if r.Created {
		kind = "new "
	}
	return fmt.Sprintf("split %d alias(es) from '%s' (entity %d) into %sentity %d '%s': %d link(s) and %d evidence row(s) moved; "+
		"%d link(s) stayed (their quotes don't name only the moved aliases)", r.AliasesMoved, r.From, r.FromID, kind, r.ToID, r.To,
		r.RelationsMoved, r.EvidenceMoved, r.RelationsKept), nil
}
