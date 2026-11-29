# Packaging: Invisible College for Windows and macOS

The packaged app is for people who don't use a terminal. It has no Docker. Each user runs their own copy, with
a bundled Postgres, the helper binaries, a tray or menu-bar icon and a setup page in the browser. The user
sees the name **Invisible College** everywhere. In code it is still `dixie`. Builds are unsigned while we test
(see `packaging/READ-ME-FIRST.txt` for the tester notes).

## The data folder (`internal/paths`)

Every path goes through `internal/paths`. There are two layouts:

| | app layout | XDG layout (Linux, the dev box) |
|---|---|---|
| root | Windows `%LOCALAPPDATA%\Invisible College`, macOS `~/Library/Application Support/Invisible College`, or `$DIXIE_HOME` anywhere | — |
| settings, keys | `config/.env` (mode 600), `config/setup.json`, `config/postgres.json`, `config/web_token` | `~/.config/dixie/.env` |
| research areas | `config/profiles/` plus the bundled `profiles/` | `~/.config/dixie/profiles/`, `<repo>/profiles/` |
| MCP | `config/mcp.json`, `config/mcp_auth/` | `~/.config/dixie/mcp.json` |
| workspace = library root | `workspace/` (`collections/<slug>/…`, `<area>/`) | `~/dixie-workspace` (`DIXIE_WORKSPACE`) |
| caches | `cache/` (gguf, whisper/ggml, tessdata, sky, pages, run, families) | `~/.cache/dixie` |
| helper binaries | beside the executable; `bin/` for later downloads | `~/.local/share/dixie/bin` |
| Postgres cluster | `postgres/` | `~/.local/share/dixie/postgres` (only with `DIXIE_DB=embedded`) |
| logs | `logs/postgres.log`, `logs/dixie.log` (written by the tray) | `~/.local/share/dixie/logs` |
| running server | `run/serve.json` (pid, port, link with token, control token; mode 600) | `~/.local/share/dixie/run` |

The Windows root is in `LOCALAPPDATA`, not the roaming `APPDATA`, because a database cluster should not roam
with a Windows profile. The XDG layout is the one the dev box has always used, with the `XDG_*` variables now
honoured, so nothing moves there. `dixie paths` prints the layout in use.

Bundled read-only files sit beside the executable on Windows and in `Contents/Resources` in the macOS app. The
`.dixie-bundle` marker tells `paths.Resources()` where they are. They are `profiles/`, `pgsql/`, `tessdata/` and
`licenses/`. Helpers are looked up in this order: the environment variable (`DIXIE_LLAMA_SERVER`,
`DIXIE_WHISPER`, `DIXIE_TESSERACT`, `DIXIE_FFMPEG`), next to the executable, Resources, `bin/`, then `PATH`.

## Library root: portable file paths

About 600 documents record their file as an absolute host path (`meta.original_path`, `meta.frames`). Those
paths break when the library moves to another machine, user or OS. Since this change:

- The importer also writes `meta.library_path` (and `meta.library_frames`): the same file, relative to
  `paths.Library()`, with forward slashes. `paths.Library()` is `$DIXIE_LIBRARY`, otherwise the workspace.
- The reader, the review page and page re-reading try `library_path` under the current library root first.
  They fall back to `original_path`. `paths.LibraryAbs` refuses absolute paths and `..` components.
- `dixie paths backfill [--from OLD_ROOT] [--dry-run]` adds `library_path` to existing documents whose
  `original_path` lies under the root. It only adds JSON keys: it never removes or rewrites `original_path`.
  It is idempotent, runs in one transaction, and `--dry-run` runs in a read-only transaction.
- On the dev box, `--dry-run --from ~/dixie-workspace` reports **581 of 606** documents that it would make
  relative. The other 25 are under `~/dixie/uploads`, outside the library, and keep their absolute path. This
  box's `.env` sets `DIXIE_WORKSPACE=~/dixie-osint-workspace`, so set `DIXIE_LIBRARY=~/dixie-workspace` before
  running the backfill for real (Oliver's call; nothing has been written).

## Bundled Postgres 16 + pgvector (`internal/pgembed`)

- **Binaries.** `.github/workflows/postgres.yml` builds them on each platform's runner:
  - macOS and Linux: built from source (PostgreSQL 16.16, sha256-checked) with pgvector 0.8.7. Install names
    are rewritten to `@loader_path`, each file is ad-hoc signed again, and `RUNPATH` is `$ORIGIN/../lib`.
  - Windows: the EnterpriseDB binaries zip (sha256 pinned), trimmed, with pgvector built by MSVC.
  - Artifacts are `pgsql-<os>-<arch>`, each a tarball of one relocatable `pgsql/` directory.
- **When it is used.** `pgembed.Wanted()` is true in the app layout when `DATABASE_URL` is unset and the
  binaries are present. `DIXIE_DB=embedded` forces it on and `DIXIE_DB=external` turns it off.
- **First run.** `initdb` runs with `-U dixie -A scram-sha-256 -E UTF8 --no-locale` and a random password,
  stored in `config/postgres.json` with mode 600. `postgresql.conf` gets `listen_addresses='127.0.0.1'`,
  `max_connections=60`, and on Unix `unix_socket_directories=''`, which turns off the socket.
- **Start.** `pg_ctl start -w` runs on a free port, preferring the last one used. On Windows, pg_ctl drops
  administrator rights, which `postgres.exe` started directly would refuse to run with. pg_ctl's output goes
  to a file rather than a pipe, because the server would otherwise hold the pipe open. The server runs in its
  own process group with no console window.
- **Shared servers.** A server another process started is found through `postmaster.pid` and a password
  ping, and then shared. Only the starter stops it (`pg_ctl stop -m fast`). This covers the tray's `serve`
  plus a `dixie job` run from a terminal.
- **Which commands use it.** `serve`, `migrate`, `job`, `starter` and `paths backfill` all use the bundled
  server.
- **Licences.** PostgreSQL and pgvector use the PostgreSQL Licence. EDB's Windows zip adds no terms of its
  own (`server_license.txt` is the PostgreSQL Licence). Its third-party DLLs are ICU, OpenSSL, curl, zlib, lz4,
  zstd, libxml2 and libxslt, all permissive, plus libintl and libiconv, which are LGPL-3.0. Those two ship as
  separate, replaceable DLLs, with their licence text and a source offer in `licenses/NOTICE.txt`.

## First-run setup wizard (`internal/setup`, `/setup`)

In the app layout, the front page redirects to `/setup` until the wizard has finished. Every request needs
the web token, and every POST needs the `X-Setup: 1` header (a same-origin fetch).

1. **Research areas.** The list is read from the install's profiles at run time, so an area such as
   Cryptozoology shows up when its profile is added. The `flatline` stock profile is hidden. When you create
   areas, their databases are made and migrated, and they are served at once with no restart: a new set of
   areas is swapped in and the old pools close 5 seconds later.
2. **API keys** (Anthropic, Hugging Face, OpenAI). They are merged into `config/.env` with mode 600, written
   atomically, other lines kept, and read back with the app's own parser. They are also set in the running
   process. The page never sends key values back.
3. **Local models**, with sizes, free disk space and a progress bar each, downloaded one at a time:
   - bge-m3 F16: 1.16 GB
   - the MiniLM reranker: 68 MB
   - whisper small: 488 MB, optional
   - Silero VAD: 0.9 MB, optional

   Each download is checked against its sha256 pin. The whisper pins are the files' LFS oids on Hugging Face.
4. **Starter pack.** The step appears when `Resources/starter/*.zip` or `config/starter/*.zip` exists, and
   installs the pack into its area.

The app has one web token, in `config/web_token`, for every area. That way the tray's link keeps working when
the set of areas changes.

## Tray (`tray/`, `dixie-tray`)

The menu has: Open Invisible College, a status line, Start/Stop, Start at login, Show data folder and Quit.
- **Starting.** If no server answers, the tray runs `dixie serve` beside itself, with output going to
  `logs/dixie.log` and no console window. It opens the browser the first time the server is up.
- **Status.** It reads `run/serve.json` and the liveness `/_go/health`, which needs no token.
- **Stop and Quit.** Both run `dixie stop`: a POST to `/_go/shutdown` with the control token from
  `serve.json`. The server then stops its Postgres. This also stops a server started from a terminal.
- **Start at login.** On Windows this is the HKCU `Run` key. On macOS it is a LaunchAgent that opens the app
  bundle. On Linux it is an XDG autostart entry.

**Why a separate binary.** Native trays on macOS need Cocoa through cgo (fyne.io/systray's Objective-C), and
the `dixie` binary must stay `CGO_ENABLED=0`. So the tray is its own Go module (`tray/go.mod`):
- `./...` in the main module never builds it, and its dependency doesn't reach the main `go.mod`.
- It is built on the macOS runners with cgo.
- On Windows, fyne.io/systray is pure Go (user32/shell32 syscalls), so that build is `CGO_ENABLED=0` with
  `-H=windowsgui`.

A cgo-free tray on macOS would mean either writing the Objective-C runtime calls by hand through purego,
which is fragile, or putting a web view in the menu. Neither is worth it for a menu with six items.

## Installers and CI (`.github/workflows/package.yml`)

The workflow runs on a push to `packaging`, or by dispatch with the `pg_run` and `helpers_run` inputs. It
takes the Postgres and helper artifacts from earlier green runs of `postgres.yml` and `helpers.yml`, whose
run ids are in its `env`.

Jobs:
- `go`: dixie for windows-amd64 and darwin-arm64/amd64, `CGO_ENABLED=0`, plus `go-modules.txt` with the
  licences of the Go modules.
- `tray`: one build per platform.
- `windows`: builds the bundle and an Inno Setup installer.
  - Per user, so no administrator rights: `{localappdata}\Programs\Invisible College`.
  - Start menu entries, and optional tasks for start at login and a desktop shortcut.
  - It stops the server before an upgrade and before an uninstall.
  - Uninstalling keeps `%LOCALAPPDATA%\Invisible College` unless the user answers Yes, with No as the default.
  - Artifact: `InvisibleCollection-windows-amd64` (`InvisibleCollection-Setup-<ver>-windows-amd64.exe`).
- `macos` (arm64 on macos-15, amd64 on macos-15-intel): builds `Invisible College.app` with `LSUIElement`
  (menu bar only), every Mach-O ad-hoc signed, and an icon made from the tray's drawing. It is packed into a
  UDZO dmg with an Applications link and the tester notes. Artifacts: `InvisibleCollection-macos-arm64` and
  `InvisibleCollection-macos-amd64`.

**Smoke test** (`packaging/smoke.sh`, on each runner, against the installed copy or the app copied out of the
dmg):
1. Fresh data folder (`DIXIE_HOME`), `dixie serve`, then wait for `/_go/health`.
2. Check that `PG_VERSION` exists and `migrate --status` shows no pending migrations.
3. Check that the front page redirects to `/setup` and that the wizard refuses requests without the token.
4. Create Scriptorium through the wizard and check that it is migrated.
5. Save a dummy key and finish the wizard. The front page then returns 200, and so does `/library`.
6. `dixie stop`: the server exits and no `postmaster.pid` is left.
7. Restart on the same folder, check `dixie status`, stop again.

On Windows the job then uninstalls silently and checks that the data folder is still there. On macOS it also
starts `dixie-tray` and checks that it brought the server up.

## Starter pack (`internal/starter`, `dixie starter …`)

**Licence flags.** Each collection's flag lives in `collections.settings.licence` (`shippable`, `licence`,
`attribution`, `source`, `checked`, `note`), and the default is *not shippable*. Two ways to set it:
- `dixie starter flag SLUG --shippable --licence … --attribution …` writes it into a database.
- `packaging/starter-licences.toml` is the reviewed list, and it wins over the database. The export reads it,
  so the real database never needs a write.

`dixie starter flags --licences FILE` lists every collection's flag.

**Export.** `dixie -p invisible-college starter export --licences packaging/starter-licences.toml --out X.zip`:
1. **Snapshot.** The source opens in one `REPEATABLE READ READ ONLY` transaction on a session with
   `default_transaction_read_only=on`, so Postgres itself refuses any write.
2. **Fresh database.** A new database `dixie_starter_<time>` is created and migrated. It is dropped at the
   end unless `--keep`.
3. **Copy.** Rows are copied with `COPY (SELECT …) TO STDOUT` piped into `COPY … FROM STDIN`:
   - collections, documents, `doc_pages` and chunks with their embeddings, for the flagged collections;
   - sightings, sky checks and evidence, only where the source document is flagged;
   - graph entities named by that evidence, and relations evidenced by it.
4. **Strip.** Removed or blanked on the way:
   - sighting reviews;
   - evidence's annotation links;
   - an entity's description and attributes, and a relation's note, when any of its evidence comes from an
     unflagged document;
   - host paths from the documents' meta (`library_path` stays);
   - annotations, dossiers, chat, agents, settings and `llm_usage`, which are never copied.
5. **Checks:**
   - no row points at an unflagged document;
   - every quote in `sightings.quote` and `evidence.quote` (normalised, first 160 characters) is either in its
     own flagged document's text, or nowhere in the unflagged documents' pages and chunks. A quote found only
     in an unflagged document fails the export.
6. **Recompute.** The models are rebuilt on the subset: `events`, `resemblance --train/--score`,
   `flaps --rebuild --no-names`, `graph-communities`, `families --rebuild` (which names families with the
   model; skip it with `--no-families`), and the keyword statistics. Each step's result goes into the
   manifest.
7. **Output.** A zip with `manifest.json` and `data/<table>.copy` (COPY text, deflated), plus the families
   model file. The manifest is also written beside the zip, with per-table rows, bytes and compressed size,
   the included and excluded collections with their licences, the attribution list, the checks and the
   recompute results.

**Install.** `dixie starter install X.zip`, or the wizard's step 4, loads the pack into an area that has no
documents yet: it checks the schema version and columns, loads all tables in one transaction, then sets the
sequences and writes the families model file under the area's database name.

The tests run on throwaway databases (`internal/starter/starter_test.go`):
- export and install, end to end;
- a planted quote leak is refused;
- nothing flagged means no export;
- the source session refuses writes.
