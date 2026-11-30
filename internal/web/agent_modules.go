package web

// Stock agents that belong to a feature module (profile.Agents: the "osint" agent and the OSINT module) are hidden
// where their module is off, the way archived agents are: not in System → Agents' list, not offered in Chat. Their
// rows, tools and conversations stay; switching the module on (System → Research areas) shows them again.

import (
	"fmt"
	"strings"

	"dixie/internal/profile"
)

// agentOn reports whether an agent's module (if it has one) is on in this research area.
func (s *Server) agentOn(name string) bool { return s.Profile.Features.Has(profile.AgentModule(name)) }

func (s *Server) chShownAgents(in []chAgentRow) []chAgentRow {
	out := in[:0:0]
	for _, a := range in {
		if s.agentOn(a.Name) {
			out = append(out, a)
		}
	}
	return out
}

// toolNeedsModule is the label of the module a tool belongs to when that module is off here ("" otherwise): the
// agent editor shows such a grant as "needs the OSINT module" and keeps it.
func (s *Server) toolNeedsModule(name string) string {
	if m := profile.ToolModule(name); !s.Profile.Features.Has(m) {
		return profile.ModuleLabel(m)
	}
	return ""
}

// offModuleToolsNote is the Tools page's line about the tools of modules that are off here ("" when none): they
// are not in the list above and no agent is offered them.
func (s *Server) offModuleToolsNote(t string) string {
	by := map[string][]string{}
	for name, m := range profile.Tools {
		if !s.Profile.Features.Has(m) {
			by[m] = append(by[m], name)
		}
	}
	var parts []string
	for _, m := range profile.Modules {
		if names := by[m.Name]; len(names) > 0 {
			parts = append(parts, fmt.Sprintf(`%s module: %d tool(s)`, H(m.Label), len(names)))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return `<p class="note needs-module">Not offered to any agent here, because their module is off in this research area (switch it on under <a href="` +
		H(Q(t, "/system/areas")) + `">Research areas</a>): ` + strings.Join(parts, "; ") + `.</p>`
}

