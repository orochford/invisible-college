// Package modelcheck says whether a model can run on this install, without calling it: a hosted model needs
// the key of its provider, a local model needs to be installed. The web pages (the "Choose a chat model" item
// of Get started, the chat's no-model message, System > Models) and the jobs that would otherwise fail on every
// call (graph extraction at import, the processing chain, news sightings) ask the same question here.
package modelcheck

import (
	"context"
	"errors"
	"os"
	"strings"

	"dixie/internal/llm"
	"dixie/internal/localmodels"
	"dixie/internal/modelroles"
	"dixie/internal/setup"
)

// NotReady is the note a job leaves when it skips a step for want of a usable model.
const NotReady = "no chat model is ready (System → Models)"

// KeyLabel is how the setup wizard names a key variable ("Hugging Face" for HF_TOKEN).
func KeyLabel(env string) string {
	for _, k := range setup.Keys {
		if k.Env == env {
			l := k.Label
			if i := strings.Index(l, " ("); i > 0 {
				l = l[:i]
			}
			return l
		}
	}
	return env
}

// Problem says why ref cannot run on this install ("" = it can, as far as can be told without calling it):
// a hosted model whose key is missing, a local model that is not installed or whose file is gone.
func Problem(ref llm.ModelRef) string {
	if llm.IsLocalModel(ref.Model) {
		id := strings.TrimPrefix(ref.Model, "local/")
		m, ok := localmodels.LibraryModel(id)
		if !ok {
			return "the local model " + id + " is not installed"
		}
		if _, err := os.Stat(m.Path); err != nil {
			return "the file of the local model " + m.Label + " is gone"
		}
		return ""
	}
	if ref.APIBase != "" {
		return "" // a server the person pointed an alias at (LM Studio, Ollama, ...): assumed up
	}
	v, err := llm.MissingKey(ref)
	if err != nil {
		return err.Error()
	}
	if v != "" {
		return "it needs a " + KeyLabel(v) + " key (" + v + ")"
	}
	return ""
}

// State resolves name (an alias, a model string, local/<id>, role:<role>; "" = def) and says whether it can
// run: the resolved label and the problem ("" = usable). A name that resolves through a model role (role:chat,
// or an alias that holds a role's model, such as "chat" or "small") is labelled by its role: "the Chat role
// (anthropic/claude-sonnet-5-5)"; a role with no model yet says so.
func State(ctx context.Context, q llm.Querier, name, def string) (label, problem string) {
	label = name
	if label == "" {
		label = def
	}
	ref, err := llm.Resolve(ctx, q, name, def)
	if err != nil {
		var mu *llm.ModelUnavailableError
		if errors.As(err, &mu) {
			return label, "it points at a model server that is not set up (" + mu.Var + ")"
		}
		var ru *llm.RoleUnsetError
		if errors.As(err, &ru) {
			if r, ok := modelroles.RoleByID(ru.Role); ok {
				return "the " + r.Label + " role", "it has no model yet"
			}
		}
		return label, err.Error()
	}
	label = ref.Label()
	if r, ok := modelroles.RoleByID(modelroles.RoleOfAlias(strings.ToLower(ref.Alias))); ok {
		label = "the " + r.Label + " role (" + ref.Model + ")"
	}
	return label, Problem(ref)
}

// Usable is State's "can it run".
func Usable(ctx context.Context, q llm.Querier, name, def string) bool {
	_, p := State(ctx, q, name, def)
	return p == ""
}
