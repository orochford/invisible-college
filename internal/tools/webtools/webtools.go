// Package webtools is the Go port of the agents' tools outside the library and graph: web and recon, OSINT and
// archives, source checks, models, the board and delegation, integrations, jobs and the workspace shell
// (dixie/tools.py, osint_tools.py, job_tools.py, dossier.py, claims.py). Each tool keeps the Python catalog
// entry (specs.json, from scripts/gen_tool_specs.py) and the Python output text.
package webtools

import (
	"context"
	_ "embed"
	"fmt"

	"dixie/internal/agent"
)

//go:embed specs.json
var specsJSON []byte

var specs = agent.SpecsFromJSON(specsJSON)

// toolFn is one tool: the area's environment, the call and its checked arguments.
type toolFn func(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error)

// add registers a Go tool under its Python catalog entry. need (optional) leaves the tool bridged for an area
// that lacks something it needs (it returns false).
func add(name string, fn toolFn, need ...func(env *agent.NativeEnv) bool) {
	spec, ok := specs[name]
	if !ok {
		panic("webtools: no catalog entry for " + name)
	}
	agent.AddNative(agent.NativeTool{Spec: spec, New: func(env *agent.NativeEnv) agent.Executor {
		for _, n := range need {
			if !n(env) {
				return nil
			}
		}
		return agent.NativeExact(func(ctx context.Context, call agent.Call) (string, error) {
			a, err := agent.PyArgs(spec, call)
			if err != nil {
				return "", err
			}
			return fn(ctx, env, call, a)
		})
	}})
}

func hasDB(env *agent.NativeEnv) bool { return env.DB != nil }

// intArg reads an integer argument; a bad one fails as Python's int() would (ValueError).
func intArg(a agent.Args, k string, def int) (int, error) {
	n, err := a.Int(k, def)
	if err != nil {
		return 0, &ValueError{err.Error()}
	}
	return n, nil
}

// ValueError and TypeError print as Python's "Error: ValueError: ..." (agent.NativeExact names the Go type).
type ValueError struct{ Msg string }

func (e *ValueError) Error() string { return e.Msg }

type TypeError struct{ Msg string }

func (e *TypeError) Error() string { return e.Msg }

func truncate(s string) string { return agent.Truncate(s, agent.MaxOutput) }

var _ = fmt.Sprintf
