package modelroles

import "sort"

// Choice is what Automatic picks for a role: a model (nil = nothing suitable) and why.
type Choice struct {
	Model *Model
	Why   string
}

// Policy, per role (Pick). Hosted providers are tried in the order of Providers (Anthropic, OpenAI,
// OpenRouter, Hugging Face, Google), taking each provider's suggestion for the role (catalog.go), and only
// where its key works and the provider lists the model.
//
//	chat        the provider's chat model; else the best local model (fits the GPU first, then the largest)
//	small       the provider's small model; else a small local model (≤ 4.5B parameters); else chat's model
//	vision      the provider's vision model; else a local model that reads images; else none (OCR: Tesseract)
//	extraction  chat's model
//	offline     the best local model; else none
//	decision    an OpenJEV/JEV model on this computer; else a local model made for decisions (catalog role
//	            "decider"); else a hosted model whose route returns logprobs; else none (decide falls back to
//	            the "decider" and "small" aliases, as before). Never a general chat model.
//
// A local model named like JEV is only ever picked for decisions.
const Policy = "chat: hosted (Anthropic, OpenAI, OpenRouter, Hugging Face, Google, whichever key works first), else the best local model that fits · " +
	"small: a small hosted model, else a small local model, else the chat model · vision: a hosted vision model, else a local one, else none (Tesseract OCR) · " +
	"extraction: the chat model · offline: the best local model · decision: an OpenJEV model, else a local decision model, else a hosted model with logprobs, else none"

// Pick is Automatic's choice for role among models.
func Pick(role string, models []Model) Choice {
	switch role {
	case "chat":
		if m := hosted(role, models); m != nil {
			return Choice{m, "the " + m.ProviderLabel + " key works"}
		}
		if m := bestLocal(role, models, false); m != nil {
			return Choice{m, localWhy(m, "the best model on this computer")}
		}
		return Choice{Why: "no key works and no model is installed on this computer"}
	case "small":
		if m := hosted(role, models); m != nil {
			return Choice{m, "a small, cheap " + m.ProviderLabel + " model"}
		}
		if m := bestLocal(role, models, true); m != nil {
			return Choice{m, localWhy(m, "a small model on this computer")}
		}
		c := Pick("chat", models)
		if c.Model != nil {
			c.Why = "the chat model (no small model is available)"
		}
		return c
	case "vision":
		if m := hosted(role, models); m != nil {
			return Choice{m, m.ProviderLabel + " reads images"}
		}
		for _, m := range sorted(role, models) {
			if m.Vision {
				return Choice{m, "a local model that reads images"}
			}
		}
		return Choice{Why: "no model that reads images: scans are read with Tesseract OCR, images are not described"}
	case "extraction":
		c := Pick("chat", models)
		if c.Model != nil {
			c.Why = "the chat model"
		}
		return c
	case "offline":
		if m := bestLocal(role, models, false); m != nil {
			return Choice{m, localWhy(m, "the best model on this computer")}
		}
		return Choice{Why: "no model on this computer"}
	case "decision":
		for _, m := range sorted(role, models) {
			if m.JEV {
				return Choice{m, "an OpenJEV decision model on this computer"}
			}
		}
		for _, m := range sorted(role, models) {
			if m.DecisionTuned {
				return Choice{m, "a small local model made for decisions"}
			}
		}
		if m := hosted(role, models); m != nil {
			return Choice{m, m.ProviderLabel + " returns logprobs"}
		}
		return Choice{Why: "no decision model (OpenJEV) found: decide uses the decider and small models"}
	}
	return Choice{Why: "unknown role"}
}

// hosted is the first provider's suggestion for role that is available.
func hosted(role string, models []Model) *Model {
	for _, p := range Providers {
		for i := range models {
			m := &models[i]
			if m.Provider != p.ID || !m.Available || !contains(m.Suggest, role) {
				continue
			}
			if ok, _ := m.Can(role); ok {
				return m
			}
		}
	}
	return nil
}

// sorted are the available local models that can do role, best first: those that fit the GPU (the largest
// first), then the others (the smallest first: on the CPU it is the quickest).
func sorted(role string, models []Model) []*Model {
	var out []*Model
	for i := range models {
		m := &models[i]
		if !m.Local() || !m.Available {
			continue
		}
		if ok, _ := m.Can(role); !ok {
			continue
		}
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Fits != b.Fits {
			return a.Fits
		}
		if a.Fits {
			return a.ParamsB > b.ParamsB // the largest that fits
		}
		return a.ParamsB < b.ParamsB // on the CPU: the smallest is the quickest
	})
	return out
}

// bestLocal is the best local model for role (small: only small ones).
func bestLocal(role string, models []Model, small bool) *Model {
	for _, m := range sorted(role, models) {
		if small && !m.SmallLocal {
			continue
		}
		return m
	}
	return nil
}

func localWhy(m *Model, what string) string {
	if m.FitNote != "" {
		return what + ", " + m.FitNote
	}
	return what
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
