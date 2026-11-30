// Package modelroles fills the app's model roles (chat, small, vision, extraction, offline, decision) from the
// models this install can actually use: hosted providers whose key is there and works, model servers running
// on this computer, and the local models of the app's library that fit.
//
// A role is Automatic (the default: the best available model under Policy, picked again whenever what is
// available changes) or Pinned to one model the person chose (never changed by the app). A role's model is
// stored where the code has always looked for it, in model_aliases (llm.RoleAliases: chat → "chat" and "big",
// small → "small", decision → "jev" and "decider", ...), so code that names an alias keeps working, and
// "role:<name>" resolves to it (llm.Resolve). The modes, and which alias rows the app wrote itself, are kept in
// the settings row "model_roles".
package modelroles

import "dixie/internal/llm"

// Role is one model role.
type Role struct {
	ID    string
	Label string // "Chat"
	What  string // what it is used for
	// Aliases hold its model (llm.RoleAliases), primary first. Secondary aliases are written only when the app
	// wrote them before, or what they point at cannot run (an alias someone configured that works is kept).
	Aliases []string
	// Needs is what a model must do for the role ("" = any chat model): tools, vision, logprobs.
	Needs string
}

// Roles in the order the pages show them.
var Roles = []Role{
	{ID: "chat", Label: "Chat", What: "Chat and the agents", Aliases: []string{"chat", "big"}, Needs: "tools"},
	{ID: "small", Label: "Small jobs", What: "cheap, quick jobs: news scoring, naming, summaries, helpers",
		Aliases: []string{"small", "phi"}, Needs: "tools"},
	{ID: "vision", Label: "Vision", What: "reading scans (OCR) and describing images and video frames", Aliases: []string{"vision"},
		Needs: "vision"},
	{ID: "extraction", Label: "Extraction", What: "sightings and graph extraction from documents", Aliases: []string{"extraction"},
		Needs: "tools"},
	{ID: "offline", Label: "Offline fallback", What: "answers from the library when the hosted model fails",
		Aliases: []string{"offline", "local"}},
	{ID: "decision", Label: "Decisions", What: "choosing, ranking and scoring options with calibrated probabilities (decide)",
		Aliases: []string{"jev", "decider"}, Needs: "logprobs"},
}

// RoleByID finds a role.
func RoleByID(id string) (Role, bool) {
	for _, r := range Roles {
		if r.ID == id {
			return r, true
		}
	}
	return Role{}, false
}

// RoleOfAlias is the role an alias belongs to ("" = none).
func RoleOfAlias(alias string) string {
	for _, r := range Roles {
		for _, a := range r.Aliases {
			if a == alias {
				return r.ID
			}
		}
	}
	return ""
}

// Ref is the model name agents use for a role ("role:chat").
func Ref(role string) string { return llm.RolePrefix + role }

func init() {
	// the aliases resolve as the roles declare (llm cannot import this package)
	for _, r := range Roles {
		if _, ok := llm.RoleAliases[r.ID]; !ok {
			panic("modelroles: llm.RoleAliases lacks " + r.ID)
		}
	}
}
