// Package library is the Go version of the library, graph and analysis tools of the agent catalog
// (dixie/tools.py, collection_tools.py, graph_tools.py, analysis_tools.py, news_tools.py, timelines.py,
// disputes.py): each tool registers with agent.AddNative under its Python catalog entry, word for word
// (specs.json, from scripts/gen_tool_specs.py), and gives the same output text for the same arguments.
//
// Conventions kept from tools.execute: handler(ctx, **args) TypeErrors ("bad arguments for NAME: ..."), a
// ToolError is "Error: <msg>", and an output is truncated only where the Python tool calls truncate().
package library

import (
	"bytes"
	"context"
	"dixie/internal/fetcherr"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/agent"
	"dixie/internal/clijobs"
)

//go:embed specs.json
var specsJSON []byte

// Specs are the catalog entries of every tool this package covers (ported or not), by name.
var Specs = loadSpecs()

func loadSpecs() map[string]agent.Spec {
	out := map[string]agent.Spec{}
	var rows []agent.Spec
	if err := json.Unmarshal(specsJSON, &rows); err != nil {
		panic("library: specs.json: " + err.Error())
	}
	for _, s := range rows {
		var b bytes.Buffer
		if err := json.Compact(&b, s.Parameters); err != nil {
			panic("library: specs.json: " + s.Name + ": " + err.Error())
		}
		s.Parameters = json.RawMessage(b.Bytes())
		out[s.Name] = s
	}
	return out
}

// tc is one tool call: the research area and the call.
type tc struct {
	env  *agent.NativeEnv
	call agent.Call
	// prev is the bridged version of the tool (nil without a bridge), for modes still in Python.
	prev agent.Executor
}

func (t *tc) db() *pgxpool.Pool { return t.env.DB }

// agentName is ctx.agent.name (created_by of what the tool writes).
func (t *tc) agentName() string { return t.call.Agent.Name }

type handler func(ctx context.Context, t *tc, a *Args) (string, error)

// errBridge from a handler runs the call through the bridged (Python) tool instead.
var errBridge = errors.New("run in python")

var ported []string

// add registers a ported tool under its Python spec.
func add(name string, s sig, h handler) {
	spec, ok := Specs[name]
	if !ok {
		panic("library: no spec for " + name)
	}
	ported = append(ported, name)
	agent.AddNative(agent.NativeTool{Spec: spec, New: func(env *agent.NativeEnv) agent.Executor {
		if env == nil || env.DB == nil {
			return nil // no database: keep the bridged tool
		}
		var prev agent.Executor
		if env.Registry != nil {
			if old, ok := env.Registry.Get(name); ok && old.Bridged {
				prev = old.Exec
			}
		}
		return agent.ExecFunc(func(ctx context.Context, call agent.Call) (agent.Output, error) {
			t := &tc{env: env, call: call, prev: prev}
			a, err := bind(call, s)
			var out string
			if err == nil {
				out, err = h(ctx, t, a)
			}
			if errors.Is(err, errBridge) {
				if prev == nil {
					return agent.Output{OK: false, Output: "Error: this mode of " + name + " still runs in Python, and the tool bridge is unavailable", Args: call.Args}, nil
				}
				return prev.Exec(ctx, call)
			}
			if err != nil {
				return agent.Output{OK: false, Output: "Error: " + errText(err), Args: call.Args}, nil
			}
			return agent.Output{OK: true, Output: out, Args: call.Args}, nil
		})
	}})
}

// Ported lists the tools this package runs in Go.
func Ported() []string {
	out := append([]string(nil), ported...)
	sort.Strings(out)
	return out
}

// errText is how tools.execute words a failure: a ToolError's message, else "<Type>: <msg>".
func errText(err error) string {
	var te *agent.ToolError
	if errors.As(err, &te) {
		return te.Msg
	}
	var ce *clijobs.ToolError
	if errors.As(err, &ce) {
		return ce.Msg
	}
	var pe *clijobs.PyError
	if errors.As(err, &pe) {
		return pe.Type + ": " + pe.Msg
	}
	if isFetchErr(err) { // a plain sentence already ("Nothing found at this address."), no type name in front
		return fetcherr.Plain(err)
	}
	return errTypeName(err) + ": " + err.Error()
}

func isFetchErr(err error) bool {
	var se *fetcherr.StatusError
	var ne *fetcherr.NetError
	return errors.As(err, &se) || errors.As(err, &ne)
}

func errTypeName(err error) string {
	t := reflect.TypeOf(err)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Name() == "" || t.Name() == "errorString" || t.Name() == "wrapError" {
		return "Error"
	}
	return t.Name()
}

func toolErr(format string, a ...any) error { return agent.Errorf(format, a...) }

var _ = fmt.Sprintf
