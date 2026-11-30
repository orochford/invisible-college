package dossiers

// dossier_add_item and sighting_add_manual: an agent adds a note, a link, a news item, a passage or a sighting to a
// dossier, or enters a sighting by hand, as the dossier page's Add menu and the "Add to dossier" buttons do. Both
// ask for approval (approval_default) and record the agent's name as who added it.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"dixie/internal/agent"
	"dixie/internal/dossierchat"
)

func init() {
	specs := agent.SpecsFromJSON(specsJSON)
	item := specs["dossier_add_item"]
	agent.AddNative(agent.NativeTool{Spec: item, New: func(env *agent.NativeEnv) agent.Executor {
		if env.DB == nil {
			return nil
		}
		return agent.NativeExact(func(ctx context.Context, call agent.Call) (string, error) {
			a, err := agent.PyArgs(item, call)
			if err != nil {
				return "", err
			}
			return AddItem(ctx, env, call, a)
		})
	}})
	manual := specs["sighting_add_manual"]
	agent.AddNative(agent.NativeTool{Spec: manual, New: func(env *agent.NativeEnv) agent.Executor {
		if env.DB == nil {
			return nil
		}
		return agent.NativeExact(func(ctx context.Context, call agent.Call) (string, error) {
			a, err := agent.PyArgs(manual, call)
			if err != nil {
				return "", err
			}
			return AddManual(ctx, env, call, a)
		})
	}})
}

func agentName(call agent.Call) string {
	if call.Agent.Name != "" {
		return call.Agent.Name
	}
	return "agent"
}

// target is the dossier the call names (nil when it names none and none is required).
func target(ws string, a agent.Args, required bool) (*dossierchat.Target, error) {
	if t := strings.TrimSpace(a.Str("new_title", "")); t != "" {
		return &dossierchat.Target{NewTitle: t}, nil
	}
	name := strings.TrimSpace(a.Str("dossier", ""))
	if name == "" {
		if required {
			return nil, agent.Errorf("say which dossier (its slug or title), or give new_title to start one")
		}
		return nil, nil
	}
	slug, err := pick(ws, name)
	if err != nil {
		return nil, err
	}
	return &dossierchat.Target{Slug: slug}, nil
}

func toolErr(err error) error {
	var in *dossierchat.ErrInput
	if errors.As(err, &in) {
		return agent.Errorf("%s", in.Msg)
	}
	if errors.Is(err, dossierchat.ErrNoDossier) {
		return agent.Errorf("no such dossier")
	}
	return err
}

func intArg(a agent.Args, k string) (int64, error) {
	n, err := a.Int(k, 0)
	return int64(n), err
}

// AddItem is dossier_add_item.
func AddItem(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	ws := workspace(env)
	to, err := target(ws, a, true)
	if err != nil {
		return "", err
	}
	in := dossierchat.ItemInput{Kind: strings.TrimSpace(a.Str("kind", "")), Title: a.Str("title", ""), Text: a.Str("text", ""),
		URL: a.Str("url", ""), Note: a.Str("note", "")}
	for k, p := range map[string]*int64{"news_item_id": &in.NewsItemID, "document_id": &in.DocumentID,
		"annotation_id": &in.AnnotationID, "sighting_id": &in.SightingID} {
		if *p, err = intArg(a, k); err != nil {
			return "", agent.Errorf("bad arguments for dossier_add_item: %s must be a number", k)
		}
	}
	if a.Has("page") {
		n, err := intArg(a, "page")
		if err != nil || n < 1 {
			return "", agent.Errorf("bad arguments for dossier_add_item: page must be a page number from 1")
		}
		n--
		in.Page = &n
	}
	if l, ok := a["tags"].([]any); ok {
		for _, t := range l {
			if s, ok := t.(string); ok {
				in.Tags = append(in.Tags, s)
			}
		}
	}
	if in.Kind == "file" {
		return "", agent.Errorf("an agent can't upload files: add a link, or the library document as a passage")
	}
	it, err := dossierchat.Prepare(ctx, env.DB, in)
	if err != nil {
		return "", toolErr(err)
	}
	by := agentName(call)
	res, err := dossierchat.AddItem(ctx, dossierchat.Env{Pool: env.DB, Workspace: ws, Models: env.Models, Worker: env.Worker, By: by},
		*to, it, by)
	if err != nil {
		return "", toolErr(err)
	}
	what := "the dossier"
	if res.Created {
		what = "a new dossier"
	}
	name := it.Title
	if name == "" {
		name = strings.Join(strings.Fields(it.Body), " ")
		if r := []rune(name); len(r) > 60 {
			name = string(r[:59]) + "…"
		}
	}
	out := fmt.Sprintf("Added %s %q to %s %q (/dossier/view/%s#item-%d) as item %d, recorded as added by %s.",
		strings.ToLower(dossierchat.KindLabel[it.Kind]), name, what, res.Label, res.Slug, it.ID, it.ID, by)
	if it.Meta["quote_found"] == false {
		out += " Note: the quote was not found on the page; check it."
	}
	if res.Refresh != nil {
		out += "\nThe dossier's files or library copy were not updated: " + res.Refresh.Error()
	}
	return out, nil
}

// AddManual is sighting_add_manual.
func AddManual(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	ws := workspace(env)
	to, err := target(ws, a, false)
	if err != nil {
		return "", err
	}
	m, err := dossierchat.ManualFromJSON(map[string]any(a))
	if err != nil {
		return "", toolErr(err)
	}
	if strings.TrimSpace(m.Citation) == "" {
		return "", agent.Errorf("say where this comes from (source)")
	}
	by := agentName(call)
	slug := ""
	if to != nil {
		slug = to.Slug
	}
	tx, err := env.DB.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if err := dossierchat.CreateManual(ctx, tx, m, slug, by); err != nil {
		return "", toolErr(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	out := fmt.Sprintf("Entered sighting %d by hand (%s), flagged manual and recorded as added by %s; it shows in the Atlas "+
		"(/atlas?s=%d) and sighting_search as one report from the source \"Researcher\".", m.SightingID,
		dossierchat.SightingTitle(m.Date, m.Place, m.Country), by, m.SightingID)
	if m.Lat != nil {
		out += fmt.Sprintf(" Placed at %.4f, %.4f (%s).", *m.Lat, *m.Lon, m.GeoPrecision)
	} else {
		out += " Not placed on the map yet: `dixie geocode` looks the place up."
	}
	if to != nil {
		it, err := dossierchat.Prepare(ctx, env.DB, dossierchat.ItemInput{Kind: "sighting", SightingID: m.SightingID,
			Note: a.Str("note", "")})
		if err != nil {
			return "", toolErr(err)
		}
		res, err := dossierchat.AddItem(ctx, dossierchat.Env{Pool: env.DB, Workspace: ws, Models: env.Models, Worker: env.Worker,
			By: by}, *to, it, by)
		if err != nil {
			return out + "\nIt could not be added to the dossier: " + toolErr(err).Error(), nil
		}
		out += fmt.Sprintf(" Added to the dossier %q (/dossier/view/%s#item-%d).", res.Label, res.Slug, it.ID)
		if res.Refresh != nil {
			out += "\nThe dossier's files or library copy were not updated: " + res.Refresh.Error()
		}
	}
	return out, nil
}
