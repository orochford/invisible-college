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
  saves, dossier builds, graph backups and every headless command (`dixie job …`, kind `cli`, `dixie/cli.py`).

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
