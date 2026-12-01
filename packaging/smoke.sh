#!/usr/bin/env bash
# Smoke test of an installed or unpacked Invisible College (CI, on each platform's runner):
#   packaging/smoke.sh DIR_WITH_DIXIE_EXECUTABLE
# Starts the server headless with a fresh data folder, waits for /_go/health, checks that Postgres's initdb and
# the migrations ran, creates a second research area through the setup wizard's API, finishes the wizard, and
# shuts down cleanly (dixie stop: the server stops and stops its Postgres); then starts once more on the same
# data folder (the restart path), makes a backup (System > Backups and `dixie backups`), stops, restores it, and
# checks the restored areas. The wizard must offer only the UAP area (the others have [app] offer_in_setup =
# false); the other two are created through the wizard's areas API by name, and the Bestiary (cryptozoology) must
# have its seed creature register once it is created. Form posts are made as a browser makes them
# (Origin and the form's t). The starter collection is installed from a local feed: packaging/smoke-starter.json
# (signed with the release key) names the published pack at 127.0.0.1:18799, served from SMOKE_STARTER_DIR (the
# workflow downloads the pack there; the step is skipped without it). A new UAP area must have its default news
# feeds, and an upgrade from a setup.json without step versions must send the front page to the new steps only.
set -euo pipefail

# contains PATTERN: like grep -q, but reads all of its input, so the command feeding it never gets SIGPIPE when the
# match comes early (with pipefail that made a found match look like a failure: flaky on fast runners)
contains() { local r=0; grep -q "$@" || r=$?; cat >/dev/null; return $r; }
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
"$DIXIE" paths | contains "pg binaries .*pgsql" || { echo "bundled Postgres not found" >&2; exit 1; }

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
case "$areas" in *'"name":"invisible-college"'*) ;; *) echo "the wizard does not offer invisible-college" >&2; exit 1 ;; esac
for a in esoteric cryptozoology flatline; do
  case "$areas" in *"\"name\":\"$a\""*) echo "the wizard offers $a" >&2; exit 1 ;; esac
done
# the areas not offered are still created when asked for by name (existing installs, the dev box)
curl -sf -XPOST -H 'X-Setup: 1' -H 'Content-Type: application/json' "$B/setup/api/areas?t=$TOKEN" -d '{"areas":["invisible-college","esoteric","cryptozoology"]}'; echo
areas=$(curl -sf "$B/setup/api/state?t=$TOKEN" | grep -o '"name":"[a-z-]*"' | head -20 | tr '\n' ' '); echo "areas listed once created: $areas"
for a in invisible-college esoteric cryptozoology; do
  case "$areas" in *"\"name\":\"$a\""*) ;; *) echo "the wizard does not list the created area $a" >&2; exit 1 ;; esac
done
for a in esoteric cryptozoology; do
  "$DIXIE" -p $a migrate --status | tee "$HOME_DIR/migrate-$a.txt"
  grep -q "pending \[\]" "$HOME_DIR/migrate-$a.txt" || { echo "the new area $a is not migrated" >&2; exit 1; }
done
# the Bestiary's seed register is there as soon as the area is
bestiary() { curl -sf -H 'X-Dixie-Profile: cryptozoology' "$B/creatures?t=$TOKEN"; }
bestiary > "$HOME_DIR/creatures.html" || { echo "no Bestiary page" >&2; exit 1; }
grep -q "Bigfoot" "$HOME_DIR/creatures.html" || { echo "the Bestiary's seed register is missing" >&2; head -c 2000 "$HOME_DIR/creatures.html" >&2; exit 1; }
echo "Bestiary seed register: $(grep -o 'href="/creatures/[a-z0-9-]*' "$HOME_DIR/creatures.html" | sort -u | wc -l | tr -d ' ') creature link(s)"
code=$(curl -s -o /dev/null -w "%{http_code}" "$B/?t=$TOKEN&profile=esoteric"); echo "switch to esoteric: $code"
# a new UAP area starts with its default news feeds (internal/feedpack); the wizard's news step shows them
have=$(curl -sf "$B/setup/api/state?t=$TOKEN" | grep -o '"area":"invisible-college"[^}]*"have":[0-9]*' | grep -o '[0-9]*$' || true)
echo "default feeds in the new UAP area: ${have:-none}"
[ "${have:-0}" -ge 11 ] || { echo "the new UAP area lacks its default feeds" >&2; curl -sf "$B/setup/api/state?t=$TOKEN" | grep -o '"feeds":\[[^]]*' >&2; exit 1; }
curl -sf -XPOST -H 'X-Setup: 1' -H 'Content-Type: application/json' "$B/setup/api/keys?t=$TOKEN" -d '{"HF_TOKEN":"hf_smoke_not_a_key"}'; echo
curl -sf -XPOST -H 'X-Setup: 1' "$B/setup/api/finish?t=$TOKEN"; echo
code=$(curl -s -o /dev/null -w "%{http_code}" "$B/?t=$TOKEN"); [ "$code" = 200 ] || { echo "front page after setup: $code" >&2; exit 1; }
code=$(curl -s -o /dev/null -w "%{http_code}" "$B/library?t=$TOKEN"); echo "library page: $code"; [ "$code" = 200 ]

step "The UAP area has the official report counts on first start, and the job runs without a source checkout"
"$DIXIE" -p invisible-college job refcounts --list | contains "AARO" || { echo "official report counts not loaded on first start" >&2; exit 1; }
"$DIXIE" -p invisible-college job refcounts | contains "loaded from the built-in list" || { echo "refcounts job failed in the installed app" >&2; exit 1; }

step "System > Models and Retrieval show the local models, not the worker"
curl -sf "$B/system/models?t=$TOKEN" > "$HOME_DIR/models.html"
for want in "This computer" "llama-server" "Local models" "Download a model" "Models on this computer" "Which model does what" "Online services" "Search and speech models"; do
  grep -q "$want" "$HOME_DIR/models.html" || { echo "System > Models lacks '$want'" >&2; exit 1; }
done
curl -sf "$B/system/rag?t=$TOKEN" > "$HOME_DIR/rag.html"
grep -q "worker not answering" "$HOME_DIR/rag.html" && { echo "System > Retrieval talks about the worker" >&2; exit 1; }
grep -q "fastembed/BAAI/bge-m3" "$HOME_DIR/rag.html" || { echo "the app does not embed locally by default" >&2; exit 1; }
echo "models and retrieval pages: local"

step "form posts as a browser makes them (System > Retrieval)"
# pages are served with Referrer-Policy same-origin: under no-referrer browsers post "Origin: null" and every
# System form answered "forbidden"
curl -sfI "$B/system/rag?t=$TOKEN" | tr -d '\r' | contains -i '^referrer-policy: same-origin' || { echo "pages are not served with Referrer-Policy same-origin" >&2; exit 1; }
ragpost() { # ORIGIN SEC-FETCH-SITE
  curl -s -o /dev/null -w "%{http_code}" -XPOST -H "Origin: $1" -H "Sec-Fetch-Site: $2" \
    --data-urlencode "t=$TOKEN" -d do=save -d rag_top_k=5 -d rag_candidates=20 -d max_tool_steps=30 -d rag_hybrid=1 \
    "$B/system/rag?t=$TOKEN&_profile=invisible-college"
}
code=$(ragpost "$B" same-origin); [ "$code" = 303 ] || { echo "RAG form post from the page: $code, want 303" >&2; exit 1; }
code=$(ragpost null same-origin); [ "$code" = 303 ] || { echo "RAG form post with Origin null (same-origin fetch): $code, want 303" >&2; exit 1; }
code=$(ragpost https://evil.example cross-site); [ "$code" = 403 ] || { echo "cross-site form post: $code, want 403" >&2; exit 1; }
code=$(ragpost null cross-site); [ "$code" = 403 ] || { echo "cross-site form post with Origin null: $code, want 403" >&2; exit 1; }
echo "form posts: same-origin 303, cross-site 403"

step "starter collection from a local feed"
if [ -n "${SMOKE_STARTER_DIR:-}" ] && ls "$SMOKE_STARTER_DIR"/*.zip >/dev/null 2>&1; then
  HERE=$(cd "$(dirname "$0")" && pwd)
  cp "$HERE/smoke-starter.json" "$SMOKE_STARTER_DIR/starter.json"
  if [ "$WIN" = 1 ]; then PY=python; else PY=$(command -v python3 || command -v python); fi
  "$PY" -m http.server 18799 --bind 127.0.0.1 --directory "$SMOKE_STARTER_DIR" >/dev/null 2>&1 &
  FEED_PID=$!
  for i in $(seq 1 30); do curl -sf -o /dev/null http://127.0.0.1:18799/starter.json && break; sleep 1; done
  # the server reads the feed from config/starter.json (as a user would set it)
  printf '{"feed":"http://127.0.0.1:18799/starter.json"}' > "$HOME_DIR/config/starter.json"
  sleep 11 # an earlier "not available" answer is kept for 10 s
  curl -sf "$B/setup/api/state?t=$TOKEN" > "$HOME_DIR/state.json"
  grep -o '"summary":"[^"]*"' "$HOME_DIR/state.json" || { echo "the wizard does not offer the starter collection:" >&2; grep -o '"starter":{[^}]*}' "$HOME_DIR/state.json" >&2; exit 1; }
  curl -sf -XPOST -H 'X-Setup: 1' "$B/setup/api/starter?t=$TOKEN"; echo
  for i in $(seq 1 600); do
    st=$(curl -sf "$B/setup/api/state?t=$TOKEN" | grep -o '"installed":"[^"]*"' | head -1 || true)
    case "$st" in *'"installed":"installed'*) echo "starter: $st after ${i}s"; break ;; esac
    if curl -sf "$B/setup/api/state?t=$TOKEN" | contains '"failed: '; then curl -sf "$B/setup/api/state?t=$TOKEN" | head -c 3000 >&2; echo "starter install failed" >&2; exit 1; fi
    sleep 1
  done
  kill $FEED_PID 2>/dev/null || true
  case "$st" in *installed*) ;; *) echo "starter collection not installed after 600 s" >&2; exit 1 ;; esac
  n=$(curl -sf "$B/library?t=$TOKEN" | grep -c 'href="/doc/' || true)
  echo "library links after the starter: $n"
else
  echo "skipped: no SMOKE_STARTER_DIR with the pack"
fi

step "clean shutdown"
stop

step "restart on the same data folder"
start
"$DIXIE" status
curl -sf "$B/_go/health" >/dev/null
# the System menu links the wizard (app only) and Backups
curl -sf "$B/library?t=$TOKEN" | contains 'href="/setup?t=' || { echo "no setup wizard link in the System menu" >&2; exit 1; }

step "backups"
"$DIXIE" backups settings
"$DIXIE" backups create | tee "$HOME_DIR/backup.txt"
NAME=$("$DIXIE" backups list | grep -o '[0-9]\{4\}-[0-9][0-9]-[0-9][0-9]_[0-9]\{6\}-manual[-0-9]*' | head -1)
[ -n "$NAME" ] || { echo "no backup listed" >&2; exit 1; }
ls -la "$HOME_DIR/Backups/$NAME"
for f in manifest.json config.tar.gz; do [ -f "$HOME_DIR/Backups/$NAME/$f" ] || { echo "backup lacks $f" >&2; exit 1; }; done
[ "$(ls "$HOME_DIR/Backups/$NAME"/*.dump | wc -l | tr -d ' ')" = 3 ] || { echo "want 3 database dumps" >&2; exit 1; }
curl -sf "$B/system/backups?t=$TOKEN" | contains "$NAME" || { echo "System > Backups does not list $NAME" >&2; exit 1; }
code=$(curl -s -o /dev/null -w "%{http_code}" "$B/system/backups/restore?t=$TOKEN&name=$NAME"); [ "$code" = 200 ] || { echo "restore confirmation page: $code" >&2; exit 1; }
stop
"$DIXIE" backups restore "$NAME" | contains -- "--yes" || { echo "restore without --yes did not ask" >&2; exit 1; }
"$DIXIE" backups restore "$NAME" --yes | tee "$HOME_DIR/restore.txt"
[ "$(grep -c "^  .* restored; paths" "$HOME_DIR/restore.txt")" = 3 ] || { echo "want 3 areas restored" >&2; exit 1; }
start
for a in invisible-college esoteric cryptozoology; do
  "$DIXIE" -p $a migrate --status | contains "pending \[\]" || { echo "$a is not migrated after the restore" >&2; exit 1; }
done
bestiary | contains "Bigfoot" || { echo "the Bestiary's register is missing after the restore" >&2; exit 1; }
code=$(curl -s -o /dev/null -w "%{http_code}" "$B/library?t=$TOKEN"); [ "$code" = 200 ] || { echo "library after the restore: $code" >&2; exit 1; }
stop

step "upgrade from a wizard without step versions"
# the setup.json of an earlier version (done, no steps) and no key for the hosted chat model: the front page must
# send the browser to the steps added since (the chat model at least), not to the whole wizard
printf '{"done": true, "areas": ["invisible-college", "esoteric", "cryptozoology"], "done_at": "2026-10-01T10:00:00Z"}' > "$HOME_DIR/config/setup.json"
grep -v '^HF_TOKEN=' "$HOME_DIR/config/.env" > "$HOME_DIR/env.tmp" || true
cat "$HOME_DIR/env.tmp" > "$HOME_DIR/config/.env"; rm -f "$HOME_DIR/env.tmp"
start
r=$(curl -s -o /dev/null -w "%{http_code} %{redirect_url}" "$B/?t=$TOKEN"); echo "front page: $r"
case "$r" in "303 "*/setup\?*) ;; *) echo "after the upgrade the front page does not redirect to the new setup steps" >&2; exit 1 ;; esac
curl -sf "$B/setup/api/state?t=$TOKEN" > "$HOME_DIR/state.json"
pending=$(grep -o '"pending":\[[^]]*\]' "$HOME_DIR/state.json"); echo "$pending"
grep -q '"upgrade":true' "$HOME_DIR/state.json" || { echo "the wizard does not show the upgrade view" >&2; exit 1; }
case "$pending" in *'"chatmodel"'*) ;; *) echo "the chat model step is not offered after the upgrade" >&2; exit 1 ;; esac
case "$pending" in *'"areas"'*|*'"keys"'*|*'"models"'*) echo "steps of the earlier wizard are offered again" >&2; exit 1 ;; esac
curl -sf -XPOST -H 'X-Setup: 1' "$B/setup/api/later?t=$TOKEN"; echo
code=$(curl -s -o /dev/null -w "%{http_code}" "$B/?t=$TOKEN"); [ "$code" = 200 ] || { echo "front page after Do it later: $code" >&2; exit 1; }
curl -sf "$B/?t=$TOKEN" | contains 'Choose a chat model' || { echo "the dashboard does not offer to choose a chat model" >&2; exit 1; }
stop
echo; echo "SMOKE TEST PASSED"
