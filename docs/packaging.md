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
| module choices | `config/areas.json` (System → Research areas) | `~/.config/dixie/areas.json` |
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
`DIXIE_WHISPER`, `DIXIE_TESSERACT`, `DIXIE_FFMPEG`), next to the executable, Resources, `bin/`, then `PATH`. The
Windows GPU builds (`llama-server-vulkan`, `whisper-cli-vulkan`) are found the same way, or set with
`DIXIE_LLAMA_SERVER_GPU` and `DIXIE_WHISPER_GPU` (see "GPU acceleration").

## GPU acceleration (`internal/gpu`, Windows)

The Windows app ships two builds of the two model helpers:
- `llama-server.exe` and `whisper-cli.exe`: CPU only (AVX2), as before;
- `llama-server-vulkan.exe` and `whisper-cli-vulkan.exe`: the same sources and patches (the BERT pair-types
  patch, the whisper VAD-thread patch) with ggml's Vulkan backend.

Vulkan runs on NVIDIA, AMD and Intel GPUs from one binary. The only thing it needs at run time is the
`vulkan-1.dll` that every current GPU driver installs into System32, so nothing extra ships. The Vulkan
backend and its shaders are compiled in, with the static C runtime as for the CPU builds. On macOS the one
build uses Metal by itself, and nothing changes there.

**Builds.** `scripts/build_llama.sh` and `scripts/build_whisper.sh` take `VARIANT=vulkan`. The `vulkan` job
in `helpers.yml` installs the LunarG Vulkan SDK (1.4.357.0, as llama.cpp's own release builds use) on the
Windows runner. It uploads `helpers-windows-amd64-vulkan` (the two `-vulkan.exe` files,
`licenses/vulkan-NOTICE.txt` and `BUILDINFO-vulkan.txt`). `package.yml` adds them to the Windows bundle.
- **Licences.** The SDK is used only to build: the Vulkan headers are Apache-2.0 OR MIT, glslc is
  Apache-2.0, and the shaders are ggml's (MIT). The loader is Khronos' Vulkan-Loader (Apache-2.0). It is part
  of the driver and is not shipped. `licenses/vulkan-NOTICE.txt` says so.
- **CUDA.** CUDA is the other option (`-DGGML_CUDA=ON`), and it can be faster on NVIDIA. It only runs on
  NVIDIA, though, and it needs cudart and cublas DLLs of several hundred MB beside the exe. Vulkan covers all
  three vendors for a few MB. If NVIDIA users need more speed, a CUDA build could be a third, optional
  variant chosen the same way.

**Choosing at run time.** Once per process, the first time a local model starts:
1. `DIXIE_GPU=off` (also `0`, `false`, `no`, `cpu`) means the CPU builds, with no probing.
2. No `llama-server-vulkan` found means the CPU builds. It is looked up like the other helpers, or set by
   `DIXIE_LLAMA_SERVER_GPU` and `DIXIE_WHISPER_GPU`.
3. No `vulkan-1.dll` in System32 means the CPU builds. Nothing is started that Windows would refuse to load.
4. `llama-server-vulkan --list-devices` runs with a 20 s timeout. Software rasterisers (llvmpipe and the
   like) are ignored. A discrete card is preferred over an integrated one, then the device with the most free
   memory. No device, an error or a timeout means the CPU builds.
5. Per model: about the weights plus compute buffers plus a margin, minus what this process's other GPU
   servers already took (bge-m3 F16 is about 3.1 GB at its 8192-token batch; the reranker about 0.6 GB).
   - It fits: `--device VulkanN -ngl 99` (every layer).
   - At least 768 MB free: `-ngl auto`, and llama.cpp's `--fit` decides how many layers fit.
   - Less than that: the CPU build.
6. whisper-cli uses `whisper-cli-vulkan -dev N` on the same device.

**Fallback.** These all fall back to the CPU build:
- The GPU llama-server exits while starting or never becomes healthy. It gets one attempt, not three.
- It crashes later.
- The GPU whisper-cli fails on a file. That file is then done again on the CPU.

Each case logs a `gpu: WARNING: the GPU build of … failed, falling back to the CPU: …` line, which goes to
`logs/dixie.log` in the app. The GPU build is then set aside for the rest of that process, and the Models
page says why. Restarting the app tries the GPU again. `DIXIE_GPU=force` uses the GPU builds even when no
device is listed. It is for a driver the probe misjudges, and for testing the fallback: CI does this on the
GPU-less runner.

**Where it shows.**
- System > Models has a line for the local models and one for speech to text. It comes from
  `localmodels.Device()` and `asr.Device()`.
- `dixie models status` prints `device:` and `speech to text:`.
- `dixie models check` runs each downloaded model twice and prints where it ran, with timings.

**What Oliver should see on the RTX machine (6 GB).**
- System > Models: `Local models: GPU: Vulkan, NVIDIA GeForce RTX … (Vulkan0, NNNN of 6144 MiB free)`, and
  the same for speech to text.
- In a terminal in the install folder (`%LOCALAPPDATA%\Programs\Invisible College`):
  - `dixie models status`: the same device line.
  - `dixie models check`: each model `ok … on GPU Vulkan0, NVIDIA … (--device Vulkan0 -ngl 99)`. The second
    call should be much faster than on the CPU (`set DIXIE_GPU=off` and run it again to compare).
- Task Manager > Performance > GPU shows dedicated memory in use while a search or an import embeds. That is
  about 3 GB with both models loaded, freed when they go idle after 10 minutes.
- If it says CPU:
  - the reason is in brackets;
  - `llama-server-vulkan.exe --list-devices` in the install folder shows what Vulkan sees;
  - `logs/dixie.log` has the `gpu:` lines.
  - An old driver can lack Vulkan 1.2 features that ggml needs, and updating the NVIDIA driver is the first
    fix to try.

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
- **Windows trim.** `packaging/windows/trim-pgsql.sh` runs on the bundle in `package.yml`. It keeps what the
  seven programs and pgvector load (checked with `objdump -p`, transitively): libpq, libintl and libiconv, ICU
  (uc, in and the data DLL), OpenSSL, zlib, lz4, zstd and libxml2. It removes:
  - ECPG (`libecpg*`, `libpgtypes`), libcurl, libxslt, and ICU's io and tool libraries;
  - the test and sample modules;
  - PL/Perl, PL/Python and PL/Tcl with their transforms (we ship none of those interpreters);
  - EDB's debugger and `system_stats`, and `pgxml`, which needs libxslt;
  - the client DLLs duplicated in `lib/`;
  - `share/locale`, the message translations (22 MB). The macOS and Linux builds have none either.

  The bundle goes from 90 MB to 64 MB (33.7 MB to 25.5 MB compressed). The script fails if a needed file is
  missing, and it notes the trim in `pgsql/BUILDINFO.txt`.
- **Licences.** PostgreSQL and pgvector use the PostgreSQL Licence. EDB's Windows zip adds no terms of its
  own (`server_license.txt` is the PostgreSQL Licence). After the trim, its third-party DLLs are ICU, OpenSSL,
  zlib, lz4, zstd and libxml2, all permissive, plus libintl and libiconv, which are LGPL-3.0. Those two ship as
  separate, replaceable DLLs, with their licence text and a source offer in `licenses/NOTICE.txt`.
  `edb-commandlinetools_3rd_party_licenses.txt` still covers the removed curl and libxslt; it is a superset,
  which is harmless.

## First-run setup wizard (`internal/setup`, `/setup`)

In the app layout, the front page redirects to `/setup` until the wizard has finished. Every request needs
the web token, and every POST needs the `X-Setup: 1` header (a same-origin fetch).

**Versioned steps.** Each step has an id and a version (`setup.Steps`: `areas`, `keys`, `models`,
`chatmodel`, `roles`, `starter`, `feeds`, all at 1). `setup.json` records the steps done (`steps`) and skipped or put
off (`skipped`), id to version. Finishing the wizard records the steps not done as skipped.
- After an upgrade that adds a step, or raises a step's version, the front page redirects to the wizard once
  more. The wizard then shows only those steps under "N new setup steps", with **Do it later**
  (`/setup/api/later`, which records them as skipped) and **Done**.
- A step whose result is there already is not offered and is recorded as done (`stepSatisfied` in
  `cmd/dixie/app.go`): every served area's default chat model can run, the chat role can run and no key's
  suggestions wait for an answer (`roles`), the UAP area has documents (or is not served), every area with a
  default feed list has feeds.
- A `setup.json` from before the versions (`done: true`, no `steps`) counts `areas`, `keys` and `models` as
  done, and `starter` when it was installed or skipped. So an install like Oliver's (no model, no starter, no
  feeds) is sent to the three new steps.
- `/setup?step=starter` shows that one step: the dashboard links it.
- The dev box (XDG layout) has no wizard and no redirect, as before.

**"Get started" on the dashboard** (`internal/web/getstarted.go`), per area, until each item is done or
dismissed (`settings.getstarted_dismissed[:conversation]`; "Hide this" dismisses all):
- *Choose a chat model*: done when the default model can run (a key for its hosted provider, a local model
  that is installed, or an alias to a server). Links System > Models, which now says at the top which model
  chat uses and whether it can run.
- *Install the starter collection* (app, UAP area, empty library): links `/setup?step=starter`.
- *Subscribe to news feeds* (areas with a default list): done when the area has feeds; the button adds the list.
- *Import your first document*: links Add.

**Chat with no usable model.** Before a turn, the chat checks the model (and the offline fallback). When
neither can run it answers "No chat model is ready yet", says why (for example "it needs a Hugging Face key
(HF_TOKEN)") and links System > Models, instead of passing on the provider's error.

**Model roles** (`internal/modelroles`, docs/porting.md "Agents and model roles in an install"). The jobs are
Chat, Quick jobs, Reading images, Extraction, Backup (when the internet or the provider fails) and Decisions
(OpenJEV), each chosen by the app (Automatic: the best model available, a hosted model whose key works, else one
on this computer that fits) or by the person.

System > Models is one page, for people who are not technical (`internal/web/models_ui.go`,
`internal/web/models_chooser.go`):
1. **Which model does what**: a table, one row per job (Chat, Quick jobs, Reading images, Extraction, Backup,
   Decisions) with its one-line description, and in each row:
   - a **Provider** dropdown: Automatic (the app picks; the row then says in grey what it uses now, "now: GLM-5.3
     · Hugging Face"), Hugging Face, OpenAI, Anthropic, Local (this computer), and OpenRouter or Gemini once they
     have a key. A provider without a key is still offered, as "OpenAI (needs a key)": choosing it shows a
     "paste your OpenAI key" field in the row, saved with the row;
   - a **Model** dropdown with that provider's models that can do the job: Hugging Face's router list
     (`GET router.huggingface.co/v1/models`), OpenAI's and Anthropic's `/v1/models`, fetched when their key is
     there (`modelroles.Discoverer.List`: cached 6 h, 2 min after a failure, 10 s timeout, User-Agent
     `InvisibleCollege/1 (model list)`), else the built-in catalog with a note; Local lists the library, LM
     Studio's and Ollama's files and the models of servers running here, with "fits your graphics card" or
     "slower". Reading images offers only models that read images, Decisions only decision models (OpenJEV,
     logprobs); a listed model whose ability nobody checked is offered "(not checked)". Each list ends with
     "Other model id…" (Local: "A .gguf file on this computer…", added to the library where it is);
   - the **status** (works / not working: why / not tested; a test result counts only for the model it tried),
     **Save** (highlighted once the row changed) and **Test**. With the script, both are sent in the background
     (header `X-MX: 1`, JSON answer with the table drawn again); without it, a plain form post.
   Under the table, one line when a key just added is not used yet: "Your OpenAI key works. [Use OpenAI for all
   jobs] [Not now]", and a job filled from it because it had nothing, with Undo.
2. **Models on this computer**: one list of the library, LM Studio's and Ollama's model files found on disk
   and the models of servers running here, with Use for…, Test and Remove; "Download a model" (the catalog,
   with size and fit) and "Add a model file" are folded under it.
3. **Online services**: each provider's key with its state; add, replace, remove.
4. **Advanced** (folded): every model by provider, the hardware, the search models and the model aliases.

A choice is stored as before: Automatic (`modelroles.SetAuto`) or the job pinned to the model
(`modelroles.Pin`: the role's aliases hold it; a model of a local server keeps its `api_base`). The agent
editor's model field is the same two dropdowns, its provider list starting with the jobs' models ("Chat model
(now …)", which saves `role:chat`), and the wizard's "Which model does what" step is the same table
(`RolesPanelHTML`; the wizard runs its script after inserting it, and its forms come back to `/setup`).

**Local models in the roles.** Discovery offers, besides the library and running servers, the GGUF files of
LM Studio and Ollama found on disk (`localmodels.FindInstalled`): they run in the app's llama-server, so LM
Studio and Ollama need not be open. Choosing one (or Automatic picking it) adds it to the library by reference
(`modelroles.Adopt`). A server model's size is read from its name ("qwen3:14b"), so Automatic can rank it and
take a small one for quick jobs. Detection honours `OLLAMA_HOST` and `DIXIE_<KIND>_URL` (DIXIE_LMSTUDIO_URL).

**Provider errors.** A provider's error keeps its message (`httperr.Reason`, any shape: Anthropic's error
object, OpenAI's, the HF router's, FastAPI's detail list), and well-known cases get a plain hint
(`httperr.Hint`: "Anthropic credit balance is too low: top up at console.anthropic.com → Plans & Billing", an
OpenAI quota, Hugging Face or OpenRouter credits, a rejected key, a rate limit). An account problem (credit, quota,
key) is remembered per provider (`llm.Failures`, until a call works, the key changes, or 6 hours): its models
show as not working, the Automatic jobs on it move to what still works ("Switched from …: why"), and running out
of credit counts as the provider being down, so a chat turn falls back to the Backup model.

A key added (wizard, Models page, or found
in `config/.env` at start) is checked with a free model-list call; when it works, the line under the table offers "Use <provider> for
all jobs" or "Not now" (the wizard's fallback list keeps "Use", "Let the app choose", "Use all", "Not now").
Nothing is chosen without a click, and Automatic jobs do not move to a key added later until the person
chooses it for a job or for all jobs (`modelroles.State.Allowed`); the keys already there when an older install is migrated count
as answered. Only a job with nothing that can run (the first key on a fresh install) is filled from the new
key at once, and the card says so with an Undo. A key removed or rejected moves the jobs that used it to what
still works, and the row says why.

**Local model downloads.** Download in the wizard and on System > Models, and Add for a GGUF file, call
`web.AdoptLocalModel` when the file is in: the model is available, and the Automatic roles are picked again,
so it takes a role only where it is the best model available (on a machine with a working key: the offline
fallback). A pinned role, or a hosted model that works, is never replaced.

**Default feeds (`internal/feedpack`).** `internal/feedpack/packs/<area>.json` is a reviewed list per area:
`invisible-college.json` (11 news feeds and the `pursue` and `aaro-imagery` page watches) and an empty
`cryptozoology.json`. The Scriptorium has none. A list is added only:
- when the area's database is created (the first migration, in `openAreas`), or
- when the person clicks Subscribe (wizard step 6, the dashboard).

It is never added to an existing area on a start. Applying a list only adds what is missing: a feed with the
same address, or a watch with the same name, stays as the person has it. A new watch's first check is a
baseline (`first_check`, default `baseline`, listed in `settings.watch_baseline_pending`): it records what the
page links to without downloading, so only later releases are fetched. The starter collection holds the
earlier ones.

The format (`"format": "invisible-college/feed-pack"`, `format_version` 1, `id`, `version`, `updated`,
`revision`, `area`, `title`, `feeds[]`, `watches[]`) is also what the public data repository publishes: see
"Recommended feeds" below. `feedpack.Parse` checks it: public http(s) addresses, sane intervals, unique feed
titles, addresses and watch names, no unknown fields.

1. **Research areas.** The list is read from the install's profiles at run time, so an area such as
   Cryptozoology shows up when its profile is added. The `flatline` stock profile is hidden. When you create
   areas, their databases are made and migrated, and they are served at once with no restart: a new set of
   areas is swapped in and the old pools close 5 seconds later.
2. **API keys** (Anthropic, Hugging Face, OpenAI, OpenRouter, Google Gemini). They are merged into `config/.env` with mode 600, written
   atomically, other lines kept, and read back with the app's own parser. They are also set in the running
   process. The page never sends key values back.
3. **Local models**, with sizes, free disk space and a progress bar each, downloaded one at a time:
   - bge-m3 F16: 1.16 GB
   - the MiniLM reranker: 68 MB
   - whisper small: 488 MB, optional
   - Silero VAD: 0.9 MB, optional

   Each download is checked against its sha256 pin. The whisper pins are the files' LFS oids on Hugging Face.
4. **Models on this computer** (optional) One chat model from the catalog is recommended for the
   detected GPU and memory (`localmodels.Recommend`), with its download size and licence; Download fetches it
   and makes it available to the jobs. Model servers already running here (Ollama, LM Studio, llama.cpp,
   vLLM, Jan) and LM Studio's and Ollama's GGUF files are listed as found: they are offered in the next step's
   pickers as they are.
   Then **Which model does what**: the same rows and picker as System > Models, and the suggestions for keys just added.
5. **Starter collection** (optional, skippable). A pack bundled in `Resources/starter/*.zip` or
   `config/starter/*.zip` is installed as before. Otherwise the wizard reads the signed index `starter.json`
   (`starter.FeedURL`: `DIXIE_STARTER_FEED`, else `config/starter.json` `{"feed": URL | "off"}`, else
   `https://github.com/orochford/invisible-college-data/releases/latest/download/starter.json`). The index is
   the update feed's Ed25519 envelope, signed with the same keys (`internal/update/keys.go`); its payload names
   the zip's URL, size and sha256, the collections, the document count and a licence summary. The download goes
   to `cache/starter/`, resumes after an interruption (Range), is checked against the size and hash, and is
   then installed with `starter.Install` into the area the pack names. Without a published index the step says
   "not available yet". Make the index with
   `dixie starter index --zip PACK.zip --url URL --key KEYFILE --out starter.json`.

   Starter manifests never name the collections left out: `excluded` stays empty, with `excluded_count` and
   `excluded_note` instead (their names can be private).
6. **News feeds** (optional): each created area's default list (see "Default feeds" above), with Subscribe.
   A new UAP area has it already.

The app has one web token, in `config/web_token`, for every area. That way the tray's link keeps working when
the set of areas changes. The System menu links back to the wizard (**Setup wizard**, app only) and to
**Backups**.

In the app, the bundled profiles' `workspace = "~/dixie-workspace[/sub]"` (the dev box's folder) means the
app's own `workspace[/sub]`, not a folder in the person's home (`profile.appWorkspace`). Before this fix the
packaged app would have used `~/dixie-workspace`.

## Tray (`tray/`, `dixie-tray`)

The menu has: Open Invisible College, a status line, Start/Stop, Start at login, Show data folder, Check for
updates (and **Update to X** when there is one; see `docs/update-and-backup.md`) and Quit.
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

The workflow runs on a push to `packaging` or `packaging-2`, or by dispatch with the `pg_run`, `helpers_run`,
`starter_url` and `starter_sha256` inputs. It
takes the Postgres bundles and the helper binaries from the build-ingredients release named by `BUILD_DEPS` in
its `env` (next section), or, when the `pg_run` / `helpers_run` inputs are given, from those runs of
`postgres.yml` / `helpers.yml`.

### Build ingredients (`BUILD_DEPS`, `packaging/publish-build-deps.sh`)

The Postgres bundles (`postgres.yml`, about an hour) and the helper binaries (`helpers.yml`) change rarely, so
package.yml does not rebuild them. They used to come straight from the artifacts of earlier runs, but artifacts
expire (helpers after 14 days, Postgres after 30) and disappear with their run, and packaging then breaks. They
are now kept in a GitHub Release used only as storage:

- Tag `build-deps-YYYY-MM-DD`, title "Build ingredients YYYY-MM-DD (not an app release)", marked
  **prerelease** and not latest, so `releases/latest` still points at the app.
- One asset `NAME.zip` per artifact (`pgsql-windows-amd64`, `pgsql-darwin-arm64`, `pgsql-darwin-amd64`,
  `pgsql-linux-amd64`, `helpers-windows-amd64`, `helpers-windows-amd64-vulkan`, `helpers-darwin-arm64`,
  `helpers-darwin-amd64`). Unzipped into a directory it gives exactly what `actions/download-artifact` gave
  for that artifact. Plus `SHA256SUMS.txt`.
- The current one is `build-deps-2026-11-30`: Postgres run 46491859515, helpers run 46491865997.

`packaging/fetch-build-deps.sh` downloads the assets a job needs with `gh release download`, checks them
against `SHA256SUMS.txt` and unzips them into `dl/pg`, `dl/helpers` and `dl/helpers-vulkan`. Every asset must
be there. With `pg_run` or `helpers_run` it takes those artifacts from the run instead (`gh run download`); a
helpers artifact missing from that run is only a warning, as before.

**New ingredients** (a Postgres or llama.cpp update, say):
1. Run `postgres.yml` and/or `helpers.yml` (dispatch) and wait for them to be green.
2. Try them: dispatch Package with `pg_run` / `helpers_run` set to those run ids.
3. Store them, from a checkout with `gh` logged in (write access), within 14 days of the helpers run:
   `packaging/publish-build-deps.sh build-deps-YYYY-MM-DD PG_RUN HELPERS_RUN [WORKDIR]`. A run that is not
   new still works as long as its artifacts have not expired: take the ids from the current release's notes.
   The script fetches one artifact at a time (about 50 MB each), uploads it, deletes it, and finally prints the
   assets and what `releases/latest` resolves to (it must still be the app).
4. Set `BUILD_DEPS` in package.yml to the new tag, dispatch Package once, and keep the old release until the
   new one has built installers. Never delete a build-deps release that a released tag's package.yml names.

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
  (menu bar only), every Mach-O ad-hoc signed, and an icon made from the vesica eye drawn by `tray/icon` (the tile on
  Apple's icon grid; the Windows installer and shortcuts get the same tile as `InvisibleCollege.ico`). It is packed into a
  UDZO dmg with an Applications link and the tester notes. Artifacts: `InvisibleCollection-macos-arm64` and
  `InvisibleCollection-macos-amd64`.

**Smoke test** (`packaging/smoke.sh`, on each runner, against the installed copy or the app copied out of the
dmg):
1. Fresh data folder (`DIXIE_HOME`), `dixie serve`, then wait for `/_go/health`.
2. Check that `PG_VERSION` exists and `migrate --status` shows no pending migrations.
3. Check that the front page redirects to `/setup` and that the wizard refuses requests without the token.
4. Check that the wizard offers only the UAP area (Invisible College): the Scriptorium and the Bestiary have
   `[app] offer_in_setup = false` for now. They are still created when the areas API is asked for them by name
   (the smoke test does), and an area that exists stays listed. Check that each created area is migrated.
5. Check that the Bestiary's page lists its seed register (Bigfoot among them).
6. Check that the new UAP area has its default feeds (the wizard's news step: at least 11). Save a dummy key
   and finish the wizard. The front page then returns 200, and so does `/library`.
7. `dixie stop`: the server exits and no `postmaster.pid` is left.
8. Restart on the same folder and check `dixie status`. The System menu must link the setup wizard.
9. Backups:
   - `dixie backups create`: three dumps, `config.tar.gz` and `manifest.json`;
   - System > Backups lists the backup, and its restore confirmation page answers;
   - stop, then `dixie backups restore NAME`, which only asks without `--yes`, then with `--yes`: three areas
     restored;
   - start: every area is migrated, the Bestiary's register is there, and `/library` returns 200.
10. Upgrade: write a `setup.json` with `done` and no step versions, remove the key, and start. The front page
    must redirect to the wizard, whose state is the upgrade view with `chatmodel` pending and none of the
    earlier steps. Then Do it later: the front page returns 200 and offers "Choose a chat model".

On Windows the job then uninstalls silently and checks that the data folder is still there. On macOS it also
starts `dixie-tray` and checks that it brought the server up.

**macOS sizes.** In the first runs the arm64 dmg (63 MB) was twice the Intel one (31 MB). Nothing was
duplicated: the Intel job had found no `helpers-darwin-amd64` artifact in that helpers run, so it shipped
without llama-server, whisper-cli, tesseract and ffmpeg ("no helper binaries" warning). With the green helpers
run both carry them: arm64 63.2 MB, Intel 68.7 MB (the x86_64 binaries are larger). The helper artifacts hold
one copy of each binary, plus an `ffprobe` that the bundle doesn't take.

**Actions.** checkout v5, setup-go v6, upload-artifact v6, download-artifact v7 and setup-python v6 all run
on Node 24. `ilammy/msvc-dev-cmd` exists only for Node 20, so `postgres.yml` sets up MSVC itself: vswhere
finds `vcvars64.bat`, and its environment goes into `GITHUB_ENV`.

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

**Leaks.** With `--drop-leaks`, a sighting or evidence row whose quote is found only in unflagged documents is
left out of the pack rather than failing the export, and every check then runs again. The manifest records the
rows dropped (`rows_dropped_for_leaks`, `dropped_samples`). Without the flag, the export fails as before.

**Hosting.** The pack is not in git and not in the installers yet. When Oliver decides, upload the zip, for
example as a release asset, and dispatch `package.yml` with `starter_url` and `starter_sha256`.
`packaging/starter.sh` downloads it, checks the hash, and puts it in `Resources/starter/` (macOS) or
`starter\` beside the executable (Windows), where the wizard's step 4 finds it. A pack can also be dropped into
`config/starter/` by hand.

**Install.** `dixie starter install X.zip`, or the wizard's step 4, loads the pack into an area that has no
documents yet: it checks the schema version and columns, loads all tables in one transaction, then sets the
sequences and writes the families model file under the area's database name.

The tests run on throwaway databases (`internal/starter/starter_test.go`):
- export and install, end to end;
- a planted quote leak is refused;
- nothing flagged means no export;
- the source session refuses writes.

## Recommended feeds (`internal/feedpack`, `dixie feedpack …`)

The default feeds and page watches come from the public data repository, so a new feed or government page
reaches every install without an app release. The compiled-in lists stay as the fallback.

**Published files.** `orochford/invisible-college-data`, folder `feeds/`:
- `<area>.json`: the list, in the compiled-in format, with an integer `version` (raised by one for every
  change) and an `updated` date. There is one file per area, named after the profile (`invisible-college.json`,
  `cryptozoology.json`).
- `<area>.json.sig`: `{"key_id": …, "signature": …}`, the base64 Ed25519 signature of the `.json` file's exact
  bytes, made with a release key from `internal/update/keys.go` (`update.VerifyRaw`, as for `latest.json` and
  `starter.json`). The list stays a plain JSON file so that contributors can edit it in a pull request. A
  maintainer re-signs it after merging:
  `dixie feedpack sign feeds/invisible-college.json --key ~/.config/dixie/release-keys/release-2026-12.key`.
  The command checks that the list parses and has a version, and that the signature verifies. It prints nothing
  from the key.
- `feeds/README.md`: how to propose a feed.

**Fetching.** The list is fetched from `https://raw.githubusercontent.com/orochford/invisible-college-data/main/feeds/<area>.json`
and its `.sig`:
- `serve` checks every area 90 seconds after it starts, then once a day (`watchFeedList`);
- **Check now** on News → Sources checks the current area;
- `dixie feedpack check [AREA…]` checks from the command line, with no database.

Each request sends the User-Agent `InvisibleCollege/1 (recommended feed list; …)` and `If-None-Match` with the
last ETag (a 304 downloads nothing), and has a 20-second timeout. The source folder is `DIXIE_FEEDPACK_URL`,
else `config/feedpack.json` `{"url": "…"}`, else the default. `off` turns updates off. Plain http is accepted
only for this machine (tests).

**Cache.** A list whose signature verifies is kept in `cache/feedpack/<area>.json` with its `.sig`.
`<area>.meta.json` records the ETag, the last check, the last download and the last problem. The cached copy is
verified again each time it is read.

**Which list is used** (`feedpack.Current`; `feedpack.For` everywhere the app used `Builtin`):
- the cached list, unless one of these applies;
- the compiled-in list when updates are off, nothing has been fetched (no network, a 404), or the cached list
  has a lower version than the compiled-in one.

A list that fails its signature check is never cached or used. The failure is logged and shown on the Sources
tab until a later check succeeds, and a good list fetched earlier stays in use. A list with a lower version
than the cached one is refused, so an old signed file served again cannot roll the list back.

**Applying a new version** (`feedpack.Sync`, after each check). An area "took" the pack's feeds or watches when
the pack was applied to it: a new area, auto-subscribe, the wizard, the dashboard, or **Add the missing ones**
(per part). Areas that applied it before this existed (`feedpack:<id>` in settings) count as having taken
both parts. `settings.feedpack_state:<id>` records each entry the app added or adopted, with the values it
set. A feed is identified by its title and a watch by its name. Then:
- a new entry in the list is added (a new watch's first check is a baseline);
- an entry the app added that is no longer in the area was removed by the person. It goes on the area's
  removed list and is never re-added by an update. Only an explicit **Add the missing ones** brings it back;
- an entry dropped from the list stays subscribed, and the Sources and Feeds cards name it as "no longer in the
  recommended list";
- an entry whose address or settings changed is updated only if the area's row still has the values the app
  set. If the person edited it, their version stays. A moved watch's next check is a baseline.

An area that never took the pack is not touched.

**Status line** on News → Sources (`Status.Line`): "Recommended list: version N, updated DATE, from GitHub
(checked …)." Or "…, built into the app (REASON)." when the fallback is in use, with the reason: turned off, not
checked yet, could not reach GitHub, failed its signature check, no list for this area, or older than the
compiled-in one.

**Release key.** `release-2026-12` (`internal/update/keys.go`) signs the published lists. Tests never depend on
the compiled-in keys: they set `feedpack.Keys`.

Tests: `internal/feedpack/remote_test.go` covers a good list, a 304, a bad signature, a tampered cache, an
older list, offline, a 404, the off switch and the status line, all against httptest servers. `sync_test.go`
covers new entries, removed ones that stay removed, dropped ones that stay, the address-change rule, an area
that never took the pack and a legacy area, on throwaway databases. `internal/web/pages_feedlist_test.go`
covers Check now and the line.

## Local models and GPUs (`internal/localmodels`, `internal/gpuinfo`, `internal/localdetect`)

The app runs every local model in llama.cpp's `llama-server`, one process per model, started on demand on a
free port of 127.0.0.1 and stopped after 10 idle minutes: bge-m3 for embeddings (the app's default embedding
model is `fastembed/BAAI/bge-m3`, local; the hosted `huggingface/BAAI/bge-m3` is the default only outside the
app), the MiniLM reranker, and the chat models of the library (`config/local_models.json`): catalog downloads
(pinned files and SHA-256, Apache-2.0 or MIT), GGUF files added by path, and LM Studio's and Ollama's files used
in place. A chat model is `local/<id>` to `internal/llm`; it runs with `--jinja` (tool calls where the model's
template has them, else tools through constrained JSON), a 16k context, and `-ngl` from `localmodels.PlanGPU`.

**GPU placement.** `localmodels.Devices` asks the binary (`llama-server --list-devices`). A CPU build lists
none, and everything runs on the CPU. With a device, each start of a chat model plans its layers against the
device's free memory: the whole model and bge-m3 (about 1.5 GB) when both fit; the whole model with bge-m3
moved to the CPU when only the model fits; otherwise as many layers as fit. On a 6 GB card a 4B Q4 model fits
beside bge-m3 and an 8B one does not. The decision shows on System > Models. `gpuinfo` (nvidia-smi on Windows
and Linux, sysctl on Apple Silicon) is for display and for the wizard's recommendation; it does not need a GPU
build.

**GPU builds of the helpers (not built yet).** What CI needs for them:

- **Vulkan (Windows, Linux; NVIDIA, AMD and Intel).** One build runs on any vendor's driver. Build with
  `-DGGML_VULKAN=ON`; it needs the Vulkan SDK at build time (`glslc` for the shaders, the loader headers):
  on `windows-latest`, install the LunarG SDK (e.g. `humbletim/install-vulkan-sdk` or the SDK installer with
  `--accept-licenses --default-answer --confirm-command install`) before cmake; on Ubuntu, `libvulkan-dev` and
  `glslc` (or the LunarG apt repo). At run time the app ships only `llama-server.exe` plus the ggml DLLs
  (`ggml-vulkan.dll` when built with `GGML_BACKEND_DL=ON`); `vulkan-1.dll` comes with the GPU driver. Ship
  the CPU and Vulkan backends together (`-DGGML_BACKEND_DL=ON -DGGML_CPU_ALL_VARIANTS=ON`) so one binary
  falls back to the CPU on machines without a usable GPU. Size: about +30 MB. whisper.cpp has the same switch
  (`-DGGML_VULKAN=ON`) and needs the same SDK.
- **CUDA (NVIDIA only).** Faster than Vulkan on NVIDIA, but the build needs the CUDA toolkit on the runner
  (`Jimver/cuda-toolkit`, 3-4 GB, 20+ minutes) and the app would ship cudart and cuBLAS (about 400-600 MB,
  redistributable under NVIDIA's EULA). Build with `-DGGML_CUDA=ON -DCMAKE_CUDA_ARCHITECTURES="61;75;86;89"`.
  Not worth it for the installer; Vulkan first.
- **Metal (macOS arm64).** Already on: cmake enables Metal and embeds the shaders on Apple Silicon. Intel Macs
  run on the CPU.
- **Checks in CI.** Runners have no GPU, so a GPU build can only be checked to start and to list no device:
  `llama-server --list-devices` must exit 0, and the smoke test runs the CPU path. `-ngl` with no device is
  ignored by llama-server.

Model servers already running on this computer are found by `internal/localdetect` on their default ports
(Ollama 11434, LM Studio 1234, llama.cpp 8080, vLLM 8000, Jan 1337), with 0.7 s timeouts, and offered as
aliases (System > Models, "Found on this machine") with the tool mode each server reports.
