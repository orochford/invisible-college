// Package clijobs runs the headless commands of dixie/cli.py that have been ported to Go (events, geocode,
// backup, refcounts, timeline, ...), with the same arguments, printed lines and result JSON.
//
// A command runs as a job of kind cli, as before, so the Jobs page and `dixie job` see no difference. Which
// side runs a cli job is decided when it is queued: Route(argv) says whether Go handles that command line (some
// commands keep a mode in Python, e.g. `events --review` asks a model), and the job's args then carry
// "runner": "go". The Go executor claims only cli jobs marked so; the Python runner (dixie/jobs_runner.py) skips
// them. The rules live here only, so the two runners never disagree about a job.
package clijobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"dixie/internal/asr"
	"dixie/internal/jobs"
	"dixie/internal/rag"
)

// Env is what a command runs with: the profile's database and workspace, and the job's output.
type Env struct {
	Pool      *pgxpool.Pool
	Workspace string // the profile's workspace (graph backups, exports)
	Repo      string // the checkout
	DSN       string // for pg_dump
	HTTP      *http.Client
	LLM       Completer // model calls (nil = an llm.Client recording usage in llm_usage)
	Graph     GraphOps  // graph-audit --fix / --apply-plan (internal/web.GraphFix)
	// NoSightings: the research area has no sightings module (news.process skips the sighting classification,
	// the import chain skips sighting extraction)
	NoSightings bool
	NoSky       bool // the research area has no sky module (the import chain skips the sky checks)
	// NoUAPStats: no uap-stats module, so the import chain and news.sightings don't place reports in families
	NoUAPStats bool
	// Creatures: the research area has the creatures module, so the sighting extraction asks for creature reports
	// (sightings_creatures.go) and links them to the creature register
	Creatures bool
	// WorkerURL is the Python worker (embeddings, local OCR); "" = $DIXIE_WORKER_URL or 127.0.0.1:8770
	WorkerURL string
	Embed     rag.Models // embeddings (nil = rag.Worker on WorkerURL, recording usage)
	// ASR transcribes 16 kHz mono PCM (nil = whisper.cpp, internal/asr): tests give a canned transcript
	ASR       func(ctx context.Context, pcm []byte) ([]asr.Segment, error)
	say       func(string)
	stop      func() bool
	scoreSink func(id int64, score int, why string) // ScoreNewsDry

	// sightings --recheck-quotes --ocr-all: read every page of a document, not only the likely ones
	recheckAllPages bool
	recheckDocs     []int64 // sightings --recheck-quotes --docs: only these documents
	// sightings --recheck-quotes --ocr-cached-only: use the cached OCR readings, read no page again
	recheckCachedOnly bool
}

// Say adds one line to the job's output (Python's `await progress(msg)`).
func (e *Env) Say(msg string) {
	if e.say != nil { // sinks must be safe for concurrent use (the graph and sighting steps report from goroutines)
		e.say(msg)
	}
}

func (e *Env) Sayf(format string, a ...any) { e.Say(fmt.Sprintf(format, a...)) }

// Stopped reports a cancel request (the job's Stop button, Ctrl-C on `dixie job`, server shutdown): long
// commands check it between steps and return what they have, as Python's stop() checkpoints do.
func (e *Env) Stopped() bool { return e.stop != nil && e.stop() }

// Command is one ported command: its options (as cli.build_parser declares them), and Run.
type Command struct {
	Name string
	Opts []Opt
	Pos  []Pos
	// Python reports command lines that still run in Python (a mode that asks a model, needs embeddings or a
	// Python-only library). nil: every mode runs in Go.
	Python func(a Args) bool
	Run    func(ctx context.Context, env *Env, a Args) (any, error)
}

var commands = map[string]*Command{}

func register(c *Command) { commands[c.Name] = c }

// queued cli jobs (the Add page's uploads and their process job, jobs.Queue.EnqueueOpts) are routed by Route
func init() { jobs.RouteCLI = Route }

// Commands lists the ported command names.
func Commands() []string { return sortedKeys(commands) }

// Route reports whether Go runs this command line. Arguments that don't parse are Go's too when the command is
// ported: it fails them with argparse's message, as Python would.
func Route(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	c := commands[argv[0]]
	if c == nil {
		return false
	}
	a, err := parse(c.Name, c.Opts, c.Pos, argv[1:])
	if err != nil {
		return true
	}
	return c.Python == nil || !c.Python(a)
}

// PyError is an exception as the Python runner records it: "ValueError: no entity matches 'x'".
type PyError struct{ Type, Msg string }

func (e *PyError) Error() string { return e.Type + ": " + e.Msg }

func valueError(format string, a ...any) error {
	return &PyError{"ValueError", fmt.Sprintf(format, a...)}
}

// errText is the job's error text.
func errText(err error) error {
	var ae *ArgError
	if errors.As(err, &ae) {
		return &PyError{"ValueError", ae.Error()}
	}
	return err
}

// Run parses argv and runs the command. The result is what jobs_runner.run_cli stores: {"summary": the last
// line, "command": argv, "result": the command's value}.
func Run(ctx context.Context, env *Env, argv []string) (map[string]any, error) {
	if len(argv) == 0 || commands[argv[0]] == nil {
		return nil, valueError("not a job command: %v", argv)
	}
	c := commands[argv[0]]
	a, err := parse(c.Name, c.Opts, c.Pos, argv[1:])
	if err != nil {
		return nil, errText(err)
	}
	if c.Python != nil && c.Python(a) {
		return nil, valueError("%s: this mode runs in the Python job runner", c.Name)
	}
	var last string
	said := false
	inner := env.say
	env.say = func(m string) {
		last, said = m, true
		if inner != nil {
			inner(m)
		}
	}
	res, err := c.Run(ctx, env, a)
	env.say = inner
	if err != nil {
		return nil, errText(err)
	}
	summary := last
	if !said {
		summary = c.Name + ": done"
	}
	return map[string]any{"summary": summary, "command": argv, "result": resultValue(res)}, nil
}

// resultValue keeps dicts, lists, numbers and strings (Python: isinstance(result, (dict, list, int, float,
// str))); anything else is null.
func resultValue(v any) any {
	switch v.(type) {
	case nil:
		return nil
	case map[string]any, []any, int, int64, float64, PyFloat, string, bool:
		return v
	}
	switch jsonRound(v).(type) {
	case map[string]any, []any:
		return v
	}
	return nil
}
