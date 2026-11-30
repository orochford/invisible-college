package llm

import (
	"context"
	"fmt"
	"strings"
)

// Model roles (internal/modelroles fills them from what is available): a model name "role:<role>" resolves to
// the first of the role's aliases that exists in model_aliases. The aliases are where a role's model is stored,
// so code that names an alias directly ("small", "jev", "vision", "offline") keeps working.
const RolePrefix = "role:"

// RoleAliases are, per role, the aliases that hold its model, primary first. Resolving "role:<r>" takes the
// first that exists.
var RoleAliases = map[string][]string{
	"chat":       {"chat", "big"},
	"small":      {"small"},
	"vision":     {"vision"},
	"extraction": {"extraction", "chat", "small"},
	"offline":    {"offline"},
	"decision":   {"jev", "decider"},
}

// IsRole reports whether name is "role:<known role>".
func IsRole(name string) bool {
	r, ok := strings.CutPrefix(name, RolePrefix)
	_, known := RoleAliases[r]
	return ok && known
}

func resolveRole(ctx context.Context, q Querier, role, defaultModel string) (ModelRef, error) {
	aliases, ok := RoleAliases[role]
	if !ok {
		return ModelRef{}, fmt.Errorf("unknown model role %q", role)
	}
	if q != nil {
		for _, a := range aliases {
			var n int
			if err := q.QueryRow(ctx, "SELECT count(*) FROM model_aliases WHERE lower(alias)=lower($1)", a).Scan(&n); err != nil {
				return ModelRef{}, fmt.Errorf("resolve model role %q: %w", role, err)
			}
			if n > 0 {
				return Resolve(ctx, q, a, "")
			}
		}
	}
	// none of its aliases yet (a database the roles have not been set up in): the chat model
	if defaultModel != "" && !strings.HasPrefix(defaultModel, RolePrefix) {
		return Resolve(ctx, q, defaultModel, "")
	}
	return ModelRef{}, fmt.Errorf("model role %q has no model yet: choose one in System → Models", role)
}

// roleOfAlias is the role whose model an alias holds ("" = none).
func roleOfAlias(alias string) string {
	alias = strings.ToLower(alias)
	for _, r := range []string{"chat", "small", "vision", "extraction", "offline", "decision"} {
		for _, a := range RoleAliases[r] {
			if a == alias {
				return r
			}
		}
	}
	for _, a := range []string{"phi", "local"} { // secondary aliases of the small and offline roles
		if a == alias {
			return map[string]string{"phi": "small", "local": "offline"}[a]
		}
	}
	return ""
}

// RoleUnsetError: an alias that holds a role's model is not there (the role has no model yet). It matches
// ErrModelUnavailable.
type RoleUnsetError struct{ Alias, Role string }

func (e *RoleUnsetError) Error() string {
	return fmt.Sprintf("no model for the %s role yet (alias '%s'): choose one in System → Models", e.Role, e.Alias)
}

func (e *RoleUnsetError) Is(target error) bool { return target == ErrModelUnavailable }
