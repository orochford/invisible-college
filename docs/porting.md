# Porting from Python to Go

Level 1 is done: the Go server (`cmd/dixie`, `internal/web`) serves every page, JSON endpoint and write route
itself, and unknown paths are 404. There is no Python web UI behind it any more, no reverse proxy and no
`go_routes_off` rollback. What still runs in Python:

- **The worker** (`dixie/worker_api.py`, docker service `worker`, port 8770): local embeddings and reranking,
  PDF page rendering and quote boxes, report-family neighbours, and the **tool bridge**
  (`dixie/tool_bridge.py`): `GET /tools` (the catalog), `POST /tools/call` (run one tool for the Go agent loop,
  `internal/agent.Bridge`), `GET /agent-defaults` and `GET /mcp-servers` (the System pages). The tool routes open
  the `DIXIE_PROFILE` database on first use. Requests carry `X-Dixie-Worker-Token` when `DIXIE_WORKER_TOKEN` is
  set; without a worker token, the tool routes want the web token as `X-Dixie-Web-Token`.
- **The job runners** (`dixie/jobs_runner.py`, services `jobs` and `jobs-heavy`): feeds, news saves and the
  embedding half of news processing (`news.sightings`), dossier builds and the headless commands not yet ported
  (`dixie job …`, kind `cli`, `dixie/cli.py`). Graph backups, `news.process` and the ported commands (events
  incl. `--review`, geocode, backup, refcounts, timeline, retellings, skycheck, `claims` incl. `--threads`, the
  `disputes` listing, every mode of `graph-audit`, `graph-clean`) run in the Go server (`internal/clijobs`; the
  sky check's astronomy and time zones are `internal/sky`).

## Porting a tool

A tool moves to Go by registering a Go executor for its name in the agent registry (`internal/agent`), which
replaces the bridged version (`Native(...)` wraps a Go function with Python's error and length conventions).
Keep the catalog entry (description, parameters, approval) identical, so the model sees the same tool. Test it
against the Python tool's own tests: same arguments, same output text, on a throwaway database
(`internal/testdb` in Go, the `dsn` fixture in pytest).

## Porting a job kind

A job kind moves when the Go job executor (`internal/jobs`, `q.Execute` in `cmd/dixie/main.go`) handles it and
the Python runner stops claiming it (`jobs_runner.KINDS` / `NOT_DEFAULT`). Results must keep the same JSON shape:
the pages read them.

## Porting a shell command (kind cli)

The headless commands of `dixie/cli.py` run as jobs of kind `cli` (`{"argv": [...]}`). Ported ones live in
`internal/clijobs`, one file per command, registered in `init()` with the options exactly as `cli.build_parser`
declares them (`args.go` parses like argparse: unique prefixes, `--x=v`, `-cVALUE`, the same error messages).
A command can keep some modes in Python (`Command.Python`, e.g. `events --review` asks a model).

Which runner takes a cli job is decided once, when it is queued: `clijobs.Route(argv)` (the only copy of the
rules) says Go, and the job's args get `"runner": "go"`. The Go executor (`jobs.Queue.Claim`) takes only cli
jobs marked so; the Python runner (`jobs_runner.claim`) skips them. Jobs queued without the mark (older ones,
anything that bypasses Route) still run in Python, which keeps its versions until Level 2 ends. `dixie job CMD`
runs a Go command in its own process (printing as it goes, with a job row for the Jobs page); `--detach` queues
it for the server's executor, which runs cli jobs and `backup.graph` in a lane of their own.

Keep the printed lines, the result JSON (`{"summary", "command", "result"}`, as `jobs_runner.run_cli` stores it)
and the rows written identical. `pyfmt.go` has Python's padding, slicing, repr and float formatting; `pyre()` gives
`\s \d \w` their Unicode meaning (Go's `\b` stays ASCII); `queryDicts` returns rows as asyncpg +
`json.dumps(default=str)` would. Parity tests run the Python command as a subprocess against a throwaway
database (`parity_test.go`: `runPython` blocks the checkout's `.env`, which would otherwise point Python at the
real database, and refuses to run on anything but a `dixie_gotest_` database).

## Porting a command or job that asks a model

Use `Env.complete` / `retry` / `jsonObject` (`internal/clijobs/llmcall.go`): the alias is resolved from
`model_aliases` (`llm.Resolve`), the call goes through `internal/llm` with the Python call's temperature,
max_tokens and usage kind (one `llm_usage` row per attempt), `retry` is `llm._retry` (transient errors only),
and `jsonObject` reads replies at least as tolerantly as `graph_tools._json_object`. There is no fallback model:
where Python lets a failed call fail the job, so does Go; where Python swallows it (a batch left unanswered),
Go does the same and, where it can, says so in the summary. Prompts are copied verbatim.

Tests never call a model: `newFakeModel` (`llmfake_test.go`) is an OpenAI-compatible httptest server behind the
alias, with canned replies picked by a needle in the prompt, or computed from the prompt (`Rule`) where Python
batches in hash order; `runPythonScript` gives Python the same replies by replacing `litellm.acompletion`
(below `llm.complete`, so Python's usage rows are recorded too), and the tests compare rows, printed lines,
written files and `llm_usage`. `dixie debug score-news ID,…|recent:N` scores stored news items with the Go
scoring on a read-only connection beside Python's stored scores (real model calls, nothing written).

Anthropic models that removed sampling parameters (Opus 4.7+, Fable/Mythos, Opus/Sonnet 5.x, Haiku 5.5) get no
temperature unless it is 1, as LiteLLM's `drop_params` did (`internal/llm/anthropic.go`).

## Job leases

The executor renews a job's lease on its own goroutine (`jobs.Lease`, `jobs.HeartbeatEvery`), so a handler in a
long CPU-bound step keeps it (`TestLongCPUStepKeepsTheLease`). Python's asyncio heartbeat can't: that is how a
big `graph-audit --assign` got reaped while it kept running.

## Preview

Run a worker and a Go server on your own ports (given in your brief), in the background:

    cd ~/dixie && systemd-run --user --scope -q -p MemoryMax=1500M env DIXIE_PROFILE=invisible-college \
        DIXIE_WORKER_PORT=<workerport> .venv/bin/python -m dixie.worker_api
    cd ~/dixie && PATH=$HOME/.local/go-sdk/go/bin:$PATH go build -o /tmp/claude-1000/dixie-go-<you> ./cmd/dixie && \
        systemd-run --user --scope -q -p MemoryMax=1500M /tmp/claude-1000/dixie-go-<you> -p invisible-college \
        serve --port <goport> --worker http://127.0.0.1:<workerport> --no-jobs --no-schedule

Build your own binary path (not `bin/dixie-go`, which the live server uses). `--no-jobs --no-schedule` keeps a
preview from running or queueing jobs on the live database. Stop servers by PID from `ss -ltnp | grep :<port>`,
never `pkill -f`. Screenshots: `PORT=<goport> OUT=… ~/dixie-workspace/tools/shot.sh /path`.

## Rules

- Read-only on the real database (the previews open it). Never print the web token or `.env`.
- Don't touch port 8766, `bin/dixie-go`, or the docker containers. Don't commit.
- Don't edit files other agents own (your brief lists yours). Shared files you may add one line to:
  `internal/web/server.go` (the `registerX()` call in `New`), `webassets/embed.go` (an embed pattern).
- Tests: `go vet ./... && go test ./...` and the pytest files for your modules
  (`cd ~/dixie && .venv/bin/python -m pytest -q tests/…`).
