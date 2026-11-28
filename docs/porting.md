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
- **The job runners** (`dixie/jobs_runner.py`, services `jobs` and `jobs-heavy`): feeds, news scoring, news
  saves, dossier builds and the headless commands not yet ported (`dixie job …`, kind `cli`, `dixie/cli.py`).
  Graph backups and the ported commands (events, geocode, backup, refcounts, timeline, retellings, the
  listings of claims, disputes and graph-audit) run in the Go server (`internal/clijobs`).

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
