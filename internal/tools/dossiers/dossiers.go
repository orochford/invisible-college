// Package dossiers is the add_to_dossier tool: an agent files an answer from the conversation it runs in into a
// case dossier's "From research chats" section, as the chat's "Add to dossier" does (internal/dossierchat). It
// asks for approval first (approval_default), and is a Go-only tool of the core module (blank-imported from
// cmd/dixie/tools_native.go).
package dossiers

import (
	"context"
	_ "embed"
	"fmt"
	"strings"
	"time"

	"dixie/internal/agent"
	"dixie/internal/dossierchat"
	"dixie/internal/sourcecheck"
)

//go:embed specs.json
var specsJSON []byte

// Host replaces the source checker's host (tests serve pages locally); nil = the library's.
var Host *sourcecheck.DixieHost

func init() {
	spec := agent.SpecsFromJSON(specsJSON)["add_to_dossier"]
	agent.AddNative(agent.NativeTool{Spec: spec, New: func(env *agent.NativeEnv) agent.Executor {
		if env.DB == nil {
			return nil
		}
		return agent.NativeExact(func(ctx context.Context, call agent.Call) (string, error) {
			a, err := agent.PyArgs(spec, call)
			if err != nil {
				return "", err
			}
			return AddToDossier(ctx, env, call, a.Str("dossier", ""), a.Str("new_title", ""), a.Str("answer", ""), a.Str("note", ""))
		})
	}})
}

func workspace(env *agent.NativeEnv) string {
	if env.Workspace != "" {
		return env.Workspace
	}
	return agent.DefaultWorkspace()
}

// pick finds the dossier the agent named: its slug, else the one title that matches (exactly, else by words).
func pick(ws, name string) (string, error) {
	name = strings.TrimSpace(name)
	if _, ok := dossierchat.ReadDossier(ws, name); ok {
		return name, nil
	}
	if _, ok := dossierchat.ReadDossier(ws, dossierchat.Slugify(name)); ok {
		return dossierchat.Slugify(name), nil
	}
	found := dossierchat.Find(ws, name, 8)
	for _, d := range found {
		if strings.EqualFold(d.Label, name) || strings.EqualFold(strings.TrimPrefix(d.Label, "Dossier: "), name) {
			return d.Slug, nil
		}
	}
	switch len(found) {
	case 0:
		return "", agent.Errorf("no dossier matches %q; give its slug, or new_title to start one", name)
	case 1:
		return found[0].Slug, nil
	}
	var names []string
	for _, d := range found {
		names = append(names, fmt.Sprintf("%s (%s)", d.Slug, d.Label))
	}
	return "", agent.Errorf("several dossiers match %q: %s; call again with one slug", name, strings.Join(names, ", "))
}

// AddToDossier is the tool.
func AddToDossier(ctx context.Context, env *agent.NativeEnv, call agent.Call, dossier, newTitle, answer, note string) (string, error) {
	ws := workspace(env)
	to := dossierchat.Target{NewTitle: strings.TrimSpace(newTitle)}
	if to.NewTitle == "" {
		if strings.TrimSpace(dossier) == "" {
			return "", agent.Errorf("say which dossier (its slug or title), or give new_title to start one")
		}
		slug, err := pick(ws, dossier)
		if err != nil {
			return "", err
		}
		to.Slug = slug
	}
	cid := call.Turn.Conversation
	var att *dossierchat.Attachment
	if strings.TrimSpace(answer) != "" {
		att = &dossierchat.Attachment{Answer: strings.TrimSpace(answer), Agent: call.Agent.Name, Model: call.Agent.Model}
		now := time.Now().UTC()
		att.AnsweredAt = &now
		if cid != 0 {
			q, qid, doc, err := dossierchat.LastQuestion(ctx, env.DB, cid)
			if err != nil {
				return "", err
			}
			c := cid
			att.ConversationID, att.DocumentID, att.Question = &c, doc, q
			if qid != 0 {
				att.MessageIDs = []int64{qid}
			}
		}
		dossierchat.Finish(att)
	} else {
		if cid == 0 {
			return "", agent.Errorf("not in a conversation: give the answer to file")
		}
		var err error
		if att, err = dossierchat.LastAnswer(ctx, env.DB, cid); err != nil {
			return "", err
		}
		if att == nil {
			return "", agent.Errorf("this conversation has no saved answer yet: give the answer to file")
		}
	}
	by := call.Agent.Name
	if by == "" {
		by = "agent"
	}
	res, err := dossierchat.Add(ctx, dossierchat.Env{Pool: env.DB, Workspace: ws, Models: env.Models, Worker: env.Worker, By: by},
		to, []*dossierchat.Attachment{att}, note, by, dossierchat.CheckOpts{Site: env.DB.Config().ConnConfig.Database, Host: Host})
	if err != nil {
		if err == dossierchat.ErrNoDossier {
			return "", agent.Errorf("no such dossier: %s", to.Slug)
		}
		return "", err
	}
	counts := map[string]int{}
	for _, c := range att.Citations {
		counts[c.Verdict]++
	}
	what := "an existing dossier"
	if res.Created {
		what = "a new dossier from chats"
	}
	out := fmt.Sprintf("Filed into %s, %q (/dossier/view/%s#chats), as attachment %d.", what, res.Label, res.Slug, res.IDs[0])
	if n := len(att.Citations); n > 0 {
		out += fmt.Sprintf(" Citations checked: %d verified, %d mismatch, %d unchecked.", counts["verified"], counts["mismatch"],
			counts["unchecked"])
		for _, c := range att.Citations {
			if c.Verdict == "mismatch" {
				out += fmt.Sprintf("\n- %s %s: %s", c.Ref, c.Href, c.Why)
			}
		}
	} else {
		out += " The answer cites nothing."
	}
	if res.Refresh != nil {
		out += "\nThe dossier's files or library copy were not updated: " + res.Refresh.Error()
	}
	return out, nil
}
