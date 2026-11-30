package webtools

import (
	"context"
	"errors"
	"fmt"

	"dixie/internal/agent"
	"dixie/internal/llm"
	"dixie/internal/profile"
	"dixie/internal/rag"
)

// MaxDelegationDepth is tools.MAX_DELEGATION_DEPTH.
const MaxDelegationDepth = 2

func init() { add("delegate", delegate, hasDB) }

// delegate runs another agent on a self-contained prompt with the Go agent loop (tools.delegate): the sub-agent
// has its own grants and the turn's approvals, scope and library, one level deeper.
func delegate(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	if call.Turn.Depth >= MaxDelegationDepth {
		return "", agent.Errorf("delegation depth limit reached; do the work yourself")
	}
	name, prompt := a.Str("agent", ""), a.Str("prompt", "")
	sub, err := agentByName(ctx, env, name)
	if err != nil {
		return "", err
	}
	if sub == nil || (env.Has != nil && !env.Has(profile.AgentModule(sub.Name))) { // hidden with its module
		return "", agent.Errorf("no agent named '%s'", name)
	}
	built := agent.BuildMessages(ctx, env.DB, env.Models, *sub, prompt, agent.BuildOptions{UseRAG: true,
		Workspace: env.Workspace, Scope: call.Turn.Scope,
		Search: rag.Options{Collections: call.Turn.Collections, Documents: call.Turn.Documents}})
	ref, err := agent.ResolveModel(ctx, env.DB, *sub, call.Turn.DefaultModel)
	if errors.Is(err, llm.ErrModelUnavailable) {
		return "", agent.Errorf("%s", err.Error())
	}
	if err != nil {
		return "", err
	}
	reg := env.Registry
	if reg == nil {
		return "", agent.Errorf("no tool registry for the sub-agent")
	}
	deps := agent.Deps{LLM: client(env), Registry: reg, DB: env.DB, Models: env.Models, Approve: call.Approve}
	opts := agent.Options{Model: ref, MaxSteps: call.Turn.MaxSteps, Kind: "delegate", TaskID: call.Turn.TaskID,
		Scope: call.Turn.Scope, Collections: call.Turn.Collections, Documents: call.Turn.Documents,
		DefaultModel: call.Turn.DefaultModel, Depth: call.Turn.Depth + 1}
	final, calls := "", 0
	for ev, err := range agent.Run(ctx, deps, *sub, built.Messages, opts) {
		if err != nil {
			return "", err
		}
		switch e := ev.(type) {
		case agent.ToolCall:
			calls++
		case agent.Final:
			final = e.Text
		}
	}
	return truncate(fmt.Sprintf("[%s answered after %d tool call(s)]\n\n%s", sub.Name, calls, final)), nil
}
