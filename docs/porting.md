# Porting a page from Python to Go

The Go server (`cmd/dixie`, `internal/web`) owns some routes and reverse-proxies everything else to the Python
web UI. A page moves to Go by registering a Go handler for its path, and only after the parity check shows that
the Go output matches the Python output for real data. Python keeps serving the page until then, and the setting
`go_routes_off` (comma-separated paths or `prefix/`) sends a moved route back to Python without a rebuild.

## Steps for one page module (`dixie/web_X.py`)

1. **Move the static parts into `webassets/`.** CSS, HTML templates, inline JS that `web_X.py` builds as string
   constants go into `webassets/X.css`, `webassets/X.html`, `webassets/X.js.html`, … Python then reads them
   with `from .assets import asset` (`asset("X.css")`), exactly as `web_home.py`, `pageview.STYLE`, `web_nav`
   do. Do this first and run the module's pytest tests: nothing may change. Go embeds the same files
   (`webassets.Get("X.css")`; `webassets/embed.go` embeds `*.css *.html` — add a pattern there if you need
   `*.js` or `*.json`).
2. **Write the Go handler** in `internal/web/pages_X.go` (package `web`, methods on `*Server`), registered from
   one function `func (s *Server) registerX()` called in `New()` (server.go) — add one line there. Reproduce
   the Python module's SQL (copy the queries; pgx with `$1` placeholders works the same) and fill the same
   templates. Helpers in `internal/web/frame.go`:
   - `H(s)` escapes like Python's `html.escape(s, quote=True)` (`'` → `&#x27;`), `N(n)` is `f"{n:,}"`,
     `Q(token, path, k, v, …)` builds `/path?t=…&k=v` like Python's `urlencode` (keeps order, skips empty);
   - `Nav(token, here, active, extra, site)` is `web_nav.topbar(...)`; `webassets.Get("topbar.html")` is
     `TOPBAR_CSS`; `webassets.Get("style.css")` is `pageview.STYLE`; `webassets.Get("skeleton.html")`
     wraps the page (`__PAGE__`), as `env.skeleton(...)` does;
   - `s.Page(w, r, title, here, active, css, body)` exists for new pages; for ports, write exactly what the
     Python handler writes (same title format, same order of style/nav/main).
   Times: asyncpg returns timestamps in UTC; pgx returns local time — call `.UTC()` before formatting.
   Python `str(date)`/`strftime` formats must be reproduced exactly (`%-d %b %Y` → `2 Jan 2006` etc.).
   JSON endpoints: field names and types as Python returns them; numbers may differ in formatting (2.0 vs 2)
   but not in value.
3. **Check parity** with both servers running (see "Preview" below):
   `bin/dixie-go debug parity --py http://127.0.0.1:<pyport> --go http://127.0.0.1:<goport> /path "/path?x=1" …`
   It compares HTML after removing whitespace, JSON escaping differences and the token, and JSON as data. Run
   it over a representative set of URLs (every view, filter, empty and full states, a few ids). Fix until all
   are `same`. Where a difference is intended or unavoidable (e.g. a random sample, the current time), say so
   in the handler's comment and in your report, and make the test cover it.
4. **Test**: add Go tests in `internal/web/pages_X_test.go` using `internal/testdb` (a throwaway DB with the
   migrations applied) for the handler, and keep the Python tests passing.
5. Leave POST/write routes of the page in Python for now unless told otherwise (they move in phase 7); register
   only the GET paths you ported. Don't register a path you haven't parity-checked.

## Preview

Run a Python web UI and a Go server on your own ports (given in your brief), in the background:

    cd ~/dixie && set -a && . ./.env && set +a && DIXIE_WORKER_URL=http://127.0.0.1:8770 \
        .venv/bin/dixie --profile invisible-college web --port <pyport>
    cd ~/dixie && PATH=$HOME/.local/go-sdk/go/bin:$PATH go build -o /tmp/claude-1000/dixie-go-<you> ./cmd/dixie && \
        /tmp/claude-1000/dixie-go-<you> -p invisible-college serve --port <goport> --python http://127.0.0.1:<pyport> --no-schedule

Build your own binary path (not `bin/dixie-go`, which the live server uses). Stop servers by PID from
`ss -ltnp | grep :<port>`, never `pkill -f`. Screenshots: `PORT=<goport> OUT=… ~/dixie-workspace/tools/shot.sh /path`.

## Rules

- Read-only on the real database (the previews open it). Never print the web token or `.env`.
- Don't touch port 8766, `bin/dixie-go`, or the docker containers. Don't commit.
- Don't edit files other agents own (your brief lists yours). Shared files you may add one line to:
  `internal/web/server.go` (the `registerX()` call in `New`), `webassets/embed.go` (an embed pattern).
- Tests: `go vet ./... && go test ./...` and the pytest files for your modules
  (`cd ~/dixie && .venv/bin/python -m pytest -q tests/…`).
