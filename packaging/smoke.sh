#!/usr/bin/env bash
# Smoke test of an installed or unpacked Invisible College (CI, on each platform's runner):
#   packaging/smoke.sh DIR_WITH_DIXIE_EXECUTABLE
# Starts the server headless with a fresh data folder, waits for /_go/health, checks that Postgres's initdb and
# the migrations ran, creates a second research area through the setup wizard's API, finishes the wizard, and
# shuts down cleanly (dixie stop: the server stops and stops its Postgres); then starts once more on the same
# data folder (the restart path) and stops again.
set -euo pipefail
BIN=$1
EXE=dixie; case "$(uname -s)" in MINGW*|MSYS*|CYGWIN*) EXE=dixie.exe; WIN=1 ;; *) WIN=0 ;; esac
DIXIE="$BIN/$EXE"
[ -x "$DIXIE" ] || { echo "no $DIXIE" >&2; exit 1; }
HOME_DIR=${SMOKE_HOME:-${RUNNER_TEMP:-/tmp}/ic smoke home}
rm -rf "$HOME_DIR"; mkdir -p "$HOME_DIR"
if [ "$WIN" = 1 ]; then export DIXIE_HOME=$(cygpath -w "$HOME_DIR"); else export DIXIE_HOME=$HOME_DIR; fi
unset DATABASE_URL DIXIE_PG_BIN
PORT=${SMOKE_PORT:-18766}
step() { echo; echo "== $*"; }

step "layout"
"$DIXIE" version
"$DIXIE" paths
"$DIXIE" paths | grep -q "pg binaries .*pgsql" || { echo "bundled Postgres not found" >&2; exit 1; }

start() {
  "$DIXIE" serve --port "$PORT" >>"$HOME_DIR/serve.log" 2>&1 &
  SERVE_PID=$!
  for i in $(seq 1 180); do
    if curl -sf "http://127.0.0.1:$PORT/_go/health" >/dev/null; then echo "healthy after ${i}s"; return 0; fi
    if ! kill -0 "$SERVE_PID" 2>/dev/null; then echo "serve exited" >&2; cat "$HOME_DIR/serve.log" >&2; return 1; fi
    sleep 1
  done
  echo "no health after 180 s" >&2; cat "$HOME_DIR/serve.log" >&2; return 1
}
stop() {
  "$DIXIE" stop
  for i in $(seq 1 60); do kill -0 "$SERVE_PID" 2>/dev/null || break; sleep 1; done
  if kill -0 "$SERVE_PID" 2>/dev/null; then echo "serve still running after stop" >&2; exit 1; fi
  if [ -f "$HOME_DIR/postgres/postmaster.pid" ]; then echo "postgres still running (postmaster.pid)" >&2; cat "$HOME_DIR/logs/postgres.log" >&2; exit 1; fi
  echo "stopped cleanly"
}

step "first start (initdb, migrations)"
start
curl -sf "http://127.0.0.1:$PORT/_go/health"; echo
[ -f "$HOME_DIR/postgres/PG_VERSION" ] || { echo "initdb did not run" >&2; exit 1; }
echo "PG_VERSION $(cat "$HOME_DIR/postgres/PG_VERSION")"
"$DIXIE" migrate --status | tee "$HOME_DIR/migrate.txt"
grep -q "pending \[\]" "$HOME_DIR/migrate.txt" || { echo "migrations pending" >&2; exit 1; }
grep -n "listen_addresses = '127.0.0.1'" "$HOME_DIR/postgres/postgresql.conf"
TOKEN=$(tr -d '\r\n' < "$HOME_DIR/config/web_token")
B="http://127.0.0.1:$PORT"

step "the wizard"
code=$(curl -s -o /dev/null -w "%{http_code}" "$B/?t=$TOKEN"); [ "$code" = 303 ] || { echo "front page $code, want the redirect to /setup" >&2; exit 1; }
code=$(curl -s -o /dev/null -w "%{http_code}" "$B/setup/api/state"); [ "$code" = 403 ] || { echo "wizard without token: $code" >&2; exit 1; }
curl -sf "$B/setup/api/state?t=$TOKEN" | head -c 600; echo
areas=$(curl -sf "$B/setup/api/state?t=$TOKEN" | grep -o '"name":"[a-z-]*"' | head -20 | tr '\n' ' '); echo "areas offered: $areas"
curl -sf -XPOST -H 'X-Setup: 1' -H 'Content-Type: application/json' "$B/setup/api/areas?t=$TOKEN" -d '{"areas":["invisible-college","esoteric"]}'; echo
"$DIXIE" -p esoteric migrate --status | tee "$HOME_DIR/migrate2.txt"
grep -q "pending \[\]" "$HOME_DIR/migrate2.txt" || { echo "the new area is not migrated" >&2; exit 1; }
code=$(curl -s -o /dev/null -w "%{http_code}" "$B/?t=$TOKEN&profile=esoteric"); echo "switch to esoteric: $code"
curl -sf -XPOST -H 'X-Setup: 1' -H 'Content-Type: application/json' "$B/setup/api/keys?t=$TOKEN" -d '{"HF_TOKEN":"hf_smoke_not_a_key"}'; echo
curl -sf -XPOST -H 'X-Setup: 1' "$B/setup/api/finish?t=$TOKEN"; echo
code=$(curl -s -o /dev/null -w "%{http_code}" "$B/?t=$TOKEN"); [ "$code" = 200 ] || { echo "front page after setup: $code" >&2; exit 1; }
code=$(curl -s -o /dev/null -w "%{http_code}" "$B/library?t=$TOKEN"); echo "library page: $code"; [ "$code" = 200 ]

step "clean shutdown"
stop

step "restart on the same data folder"
start
"$DIXIE" status
curl -sf "$B/_go/health" >/dev/null
stop
echo; echo "SMOKE TEST PASSED"
