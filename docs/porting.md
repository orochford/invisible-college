# Porting from Python to Go

Level 1 is done: the Go server (`cmd/dixie`, `internal/web`) serves every page, JSON endpoint and write route
itself, and unknown paths are 404. There is no Python web UI behind it any more, no reverse proxy and no
`go_routes_off` rollback. What still runs in Python:

- **The worker** (`dixie/worker_api.py`, docker service `worker`, port 8770): local embeddings and reranking and
  local OCR for the Go importer (`POST /ocr`, RapidOCR), used only with `DIXIE_MODELS_BACKEND=worker`: by default
  the Go server runs them itself (llama.cpp and Tesseract, "Local models without Python" below).
  Besides the models it still answers, as fallbacks only: `/render` and `/boxes` (the reader renders PDF pages and
  finds quote boxes with PDFium in Go first, `internal/pdf`, and asks the worker only where Go can't) and
  `/family-neighbours` (only for a family run built by Python, which has no Go model file). Nothing calls its tool
  routes any more: the catalog is built in Go (`agent.GoCatalog`, below), every tool runs in Go, and the built-in
  agents' defaults are Go's (`agent.AgentDefaults`). `GET /tools`, `POST /tools/call`, `GET /agent-defaults` and
  `GET /mcp-servers` are kept for a rollback.
- **The job runners** (`dixie/jobs_runner.py`, services `jobs` and `jobs-heavy`): no job kind is left. `KINDS` has
  only `cli`, and every command is ported: `clijobs.Route` sends every command line to Go and marks the job, so the
  Python runners claim only cli jobs queued without the mark (none are). `feeds.check` runs in the Go executor
  (`clijobs.FeedsCheckJob`, scheduled by `jobs.Default`), in a lane of its own. Seeding a database (agents, model
  aliases, versioned upgrades: `Repo.seed_defaults`, which every Python job ran) is `agent.SeedDefaults`, run by
  `serve` on every research area it opens (not with `--read-only`) and by `dixie job` (the stock data:
  `internal/agent/seed_defaults.json`, `scripts/gen_seed_defaults.py`).
- Ported in Go (`internal/clijobs`): every command of `dixie/cli.py`, every mode. The last ones: `research` (and the
  `deep_research` tool: `Env.ResearchJob`; its web searches are web_search's, `clijobs.WebSearch`), `geipan`,
  `catalog` (bluebook incl. `--verdicts`/`--dates`, geipan, nuforc), `families` (`--rebuild`, `--assign`, the
  listing), `backup --restore`, and `news add|refresh|save|import-opml|score|sightings` (`newsshell.go`). The sky
  check's astronomy and time zones are `internal/sky`.

## The source checker

`internal/sourcecheck` is `dixie/sourcecheck` and `dixie/sourcecheck_host.py`: the page layer (stored text,
Bluesky's public API, a direct fetch behind the SSRF guard with the same User-Agent, timeout, five redirects and
1 MB cap, Bright Data when DIXIE_SOURCECHECK_BRIGHTDATA=1; neither side reads robots.txt), the 30-day capture
cache and the 7-day lasting-failure skip, the checks, methods, citation verdicts, sentence roll-up and policies,
and the six append-only tables with the same JSON text in their json columns (`EnsureSchema` creates them on first
use, as `DixieHost.ensure_schema` does: they are not in migrations/). `textmatch.go` keeps Python's code point
offsets and Unicode `\b` (patterns run over a one-rune-per-rune word proxy). Known differences: HTML is extracted
with go-trafilatura (`extract.TrafilaturaText`), so body and full text of fetched pages differ from Python
trafilatura's in places (stored text and markdown are the same); transport error texts are Go's; `jev_paraphrase`
has the method but no Invisible College reader for Jev yet. The chat tools that use it (`check_sources`, `check_text`,
`check_page`) and research's `verify_report` (`Env.verifyReport`) run in Go. Tests: the Python suite's cases
(`tests/sourcecheck`, same fixture pages), `parity_test.go` (both sides on throwaway databases, saved pages from a
local server), `agreement_test.go` (text matcher and dates against Python's over library text, read-only, with
SOURCECHECK_AGREEMENT_DSN).

## The import pipeline

`internal/clijobs/importer.go` (importer.import_drop), `importread.go` (media.read_any: PDF text through
`internal/pdf` with OCR of pages under 40 characters, images, video and audio through ffmpeg and whisper.cpp),
`ingest.go` (rag.ingest_source and chunk_text; embeddings through the worker's `/embed`, same model tag and
dimension), `graphextract.go` (graph_extract, extract_graph, rebuild_graph), `sightingsx.go` (extract_sightings),
`process.go` (feeds.run_chain, check_feed). The Add page's uploads and their `process` job are routed by
`clijobs.Route` when queued (`jobs.RouteCLI`, set by clijobs), so they run in Go. `webbooks.go` is `books`
(HTML books: urllib.robotparser's rules and crawl delay, the sha1-named page cache, `--max-pages`, the Blocked
messages), `sightingsmore.go` the other `sightings` modes (the CSV is csv.writer's bytes; `--reread` goes through
`web.GraphFix.RereadPage`, internal/web's page fix), `newsjobs.go` the jobs news.save and news.sightings
(rag.ingest_target: a linked file is downloaded and read like an import, a web page goes through go-trafilatura,
fetched only from public addresses as trafilatura's SSRF protection does). Embeddings and local OCR run in Go's
own subprocesses (llama-server, tesseract; the worker with DIXIE_MODELS_BACKEND=worker). Placing new reports in families (`process`, news.sightings) is `famAssignNew`, called directly.
Known differences, by design: PDF page images (PDFium, not MuPDF) and PDF text-layer spacing (PDFium writes one
space where MuPDF sometimes writes two; soft hyphens at line ends), image scaling (Catmull-Rom), the ffmpeg binary
($DIXIE_FFMPEG or PATH: set it to the imageio-ffmpeg binary for identical keyframes), whisper.cpp for
faster-whisper. A research area without the sightings module gets the graph only from the chain. Parity:
`import_parity_test.go`, `importflow_test.go` (real library files through symlinks; canned models and OCR),
`sightingsmore_test.go`, `webbooks_test.go` (a folder and an httptest site), `newsjobs_test.go`.

## Local models without Python (embeddings, reranking, OCR)

`internal/localmodels` replaces the worker's `/embed` and `/rerank`: llama.cpp's `llama-server`
(`scripts/build_llama.sh`: tag b12427, static CPU build, AVX2/FMA on x86-64, Metal on macOS, no curl/OpenSSL/web
UI, installed to `~/.local/share/dixie/bin`) serving GGUF files from `~/.cache/dixie/gguf`, one process per model.
`rag.Worker` sends `fastembed/...` embeddings and every rerank to `rag.Local` when cmd/dixie sets it
(`DIXIE_MODELS_BACKEND=local`, the default; `worker` keeps the Python worker for one release), so chat, search,
the tools and the importer need no change. A server starts on the first request on a free 127.0.0.1 port
(`--embedding`/`--reranking`, `-np 1`, the model's context as batch and ubatch, `--metrics`) and stops after
`DIXIE_MODEL_IDLE` seconds (600) without requests. Several app processes share one server per model: the
starter holds `~/.cache/dixie/run/<model>.lock` (its pid) and writes the port and pids beside it; the others read
that, use it, and take it over (adopt, then stop when idle) once its owner is gone; a stale lock (dead pid) is
removed. Requests made by other processes count as use (the owner watches `llamacpp:prompt_tokens_total`). A
crashed server is restarted on the next request (a failed request is retried once); three crashes in two minutes
stop the retries with the server's last output. On Linux the child dies with its parent (Pdeathsig); elsewhere an
orphan is adopted by the next user. `dixie models status|fetch` checks and downloads the models (sha256-pinned in
`catalog.go`, free disk checked first); the packaged app ships `llama-server` (and `tesseract`) next to the dixie
executable, where `Binary()` looks first.

The models (`catalog.go`):
- `BAAI/bge-m3`: `gpustack/bge-m3-GGUF` `bge-m3-FP16.gguf` (sha256 daec91ff…062c, 1.16 GB; the same file as
  `lm-kit/bge-m3-gguf`'s F16), run with `--pooling cls`; vectors L2-normalised (llama-server does, Go again).
  bge-m3's dense vector is the [CLS] hidden state, normalised (fastembed's custom model in `dixie/local_embed.py`
  says the same: `PoolingType.CLS, normalization=True`); mean pooling would give different vectors. Inputs are cut
  at 8190 tokens as fastembed truncates at 8192 (`model_max_length`): longer texts are tokenized and detokenized
  through the server.
- `Xenova/ms-marco-MiniLM-L-12-v2` (the default reranker): `mradermacher/ms-marco-MiniLM-L12-v2-GGUF`
  `ms-marco-MiniLM-L12-v2.f16.gguf` (8b79babd…5b5a), patched on download (`gguf.go`) into
  `ms-marco-MiniLM-L12-v2-dixie.gguf` (76c13b7b…4c76): llama.cpp's converter drops BERT's pooler, so the BERT
  pooler dense layer is added as `cls.weight`/`cls.bias` (F32, read by HTTP range requests from
  `cross-encoder/ms-marco-MiniLM-L12-v2` at commit 7b023523), and the special-token keys are set so llama-server
  frames a pair as `[CLS] query [SEP] passage [SEP]`. llama.cpp also gives every token segment id 0;
  `scripts/llama-bert-pair-types.patch` (applied by build_llama.sh) gives BERT rank models segment 1 after the
  first [SEP], as BertTokenizer does. Passages are cleaned as `rerank._clean` and scores are the sigmoid of the
  logit, as the worker's. The other rerankers on the System page (MiniLM-L-6, bge-reranker-v2-m3) have no local
  version yet: choosing one with the local backend is an error that names DIXIE_MODELS_BACKEND=worker.

`internal/localocr` is `import --ocr local`: Tesseract 5.5.4 with Leptonica 1.87.0 (`scripts/build_tesseract.sh`:
static, no image libraries, 8 MB; `tessdata_best` eng.traineddata, 15 MB, sha256 pinned). The Go side decodes the
page, converts it to greyscale PGM on stdin, and reads it twice, as it is and with a 1 px Gaussian blur, keeping
the reading with more words recognised at confidence ≥ 70 (the blur rescues hollow, grainy typewriter strokes and
spoils clean print). `clijobs.LocalOCR` is set by cmd/dixie with the local backend; without it (tests,
`DIXIE_MODELS_BACKEND=worker`) the worker's `/ocr` (RapidOCR) is used. `--ocr hosted` is unchanged.

Agreement (`internal/localmodels/agreement_test.go`, phases run one model at a time against the real library,
read-only; `scripts/localmodels_reference.py` runs the worker's fastembed code for the reference; OCR:
`internal/clijobs/ocr_compare_test.go`), on 2026-11-29, a 4-core box shared with other jobs:
- bge-m3, 183 stored chunks stratified over all 12 collections (the planned 3,000 did not fit: bge-m3 ran at
  30-80 tokens/s on the shared CPU, fastembed no faster): cosine to the stored vectors mean 0.999985, p1 0.999902,
  min 0.999790 (a 412-character chunk); against fastembed on the same text (64 chunks) mean 0.999988, min
  0.999976; fastembed against stored 1.000000. 50 queries (`scripts/rag_parity_queries.txt`): cosine to
  fastembed's mean 0.999991, min 0.999982; the vector search's top 10 is the same set for all 50, nDCG@10 0.99993;
  the 20 fused candidates overlap 99.5%. **No re-embedding is needed.**
- Reranker on the current search's 20 candidates per query: |score difference| mean 0.00045 (median 0.00002),
  Spearman per query mean 0.9995 (min 0.976), top-10 the same for all 50, top-5 99.6%, nDCG@10 0.9983. The whole
  search, current (fastembed + worker reranker) against new (llama.cpp both): top-10 overlap 100%, nDCG@10
  0.9983, same first hit 48 of 50 (two near-ties swapped). Without the segment-id patch (pooler added, all
  segments 0): Spearman 0.56, top-5 54%, same first hit 20%: the patch is required.
- OCR, 10 scanned pages (NARA RG 341/342/38, FBI 62-HQ-83894 and 100-DE-26505, DOW-UAP D17/D63/D174/D180), word
  error rate against the vision model's transcription (Claude Sonnet 5.5, which reads these far better than
  either local engine): stored text (RapidOCR at import) 0.52 mean, recall of the vision model's words 0.55;
  Tesseract plain 0.64/0.46, blurred 0.61/0.51, both readings with the confidence pick 0.55/0.56. Per page they
  trade places (Tesseract better on the hollow-typed Air Force report, 0.14 against 0.35; worse on the NARA
  incident card and the personnel record); both fail the landscape weather-observation form. An ONNX model in pure
  Go or WASM is not practical: there is no pure-Go runtime that runs PP-OCR's detector and recogniser at a usable
  speed, onnxruntime-web needs a JavaScript host, and RapidOCR's pre/post-processing (DB contours, unclip, CTC)
  would have to be ported too. A local vision-language OCR model through the same llama-server (ggml-org's
  GLM-OCR or LightOnOCR-1B GGUFs, 1.2-1.4 GB with the projector) is the likely way to get near the hosted quality
  offline; not tried here (disk).
- Memory: llama-server with bge-m3 F16 1.30 GB resident while embedding (VmHWM 1.31 GB, `-c/-ub 8192`), the
  reranker 97 MB; both stop when idle (0 MB). The worker's fastembed bge-m3 peaked at 2.83 GB in the reference run;
  the worker container was at 3.03 GiB with its models loaded, 105 MiB idle. Tesseract ~50-250 MB per page, only
  while it reads.

## Sources, import from a link, the drop desk (Go-only)

- **Default feeds on start.** `serve` gives an existing area whose profile has a default pack (`internal/feedpack`,
  today only invisible-college) the pack once, when it has no news feeds and no page watches and the person has
  not dismissed it (the dashboard's "Get started" feeds item or the whole card, the wizard's news step put off):
  `feedpack.AutoSubscribe`, logged as "added the default UAP feeds: 11 feeds, 2 watches". The outcome is kept in
  `settings.feedpack_auto:<pack id>` (added / dismissed / had its own feeds / applied before), so it never runs
  twice: an area that had feeds when first looked at, or deleted them later, is left alone.
- **Sources tab** (News → Sources, `internal/web/pages_sources.go`): the page watches of `dixie watch` (table
  `feeds`), with add/edit/enable/remove, "Check now" (queues the cli job `watch check NAME`) and each source's
  history from `feed_checks` (migration 0011), which `checkFeed` (clijobs/process.go) fills on every check:
  links, new, downloaded, failed, imported and the new document ids. File types are stored as the watch's `match`
  pattern (`linkimport.TypesMatch`). A new source's first check is a baseline unless "also import the files the
  page has now". The area's default pack is offered on both tabs (`POST /news/pack {part}`).
- **Import from a link** (Add page, `pages_add_url.go`): `POST /add/url/list` says whether a link is a file or a
  page and lists a page's document links (`clijobs.ListURL`: fetch's User-Agent, public addresses only on every
  connection, robots.txt read before a page is listed; a single file is fetched as a browser would). The import
  is the cli job `urlimport URL [--pick LINK ...] -c COLL [-t TAG ...]` (clijobs/urlimport.go: download with a
  size cap, unzip with `safeUnzip`, `importDrop`) with `process -c COLL` behind it, followed in /add/status like
  an upload. "Also watch this page" adds a source whose first check is a baseline. `internal/linkimport` holds what
  web and clijobs share (web can't import clijobs: clijobs' tests import web); clijobs installs `linkimport.List`.
- **Event `drop` and the drop desk.** A check that imported files is the trigger event `drop` (triggers.go; the
  job gets `check_ids`). The UAP profile's agent `drop-desk` (profile.toml) has a trigger seeded once and switched
  on (`web.SeedDropTrigger`, by `serve`; `settings.drop_trigger_seeded`). Its run (`AgentRunJob`, dropdesk.go)
  creates the chat-only dossier "Drop: <source>, <date>", tells the agent what arrived, lets its
  `add_to_dossier` through without approval (only that tool), and files the agent's answer itself when the agent
  did not. With no chat model ready (the chat's rule: neither the model nor the offline fallback can run) no
  model is called: the dossier gets the plain file list and the run and the trigger record "drop report skipped:
  no chat model ready".

## Report families

`families` is Go (`internal/clijobs/stats_families.go` for the fit, marks and placing, `stats_families_cmd.go` for
the command): `--rebuild` fits, marks, names the families and their kinds with the model (`NAME_PROMPT`,
`GROUP_PROMPT` verbatim, `Env.complete`/`retry`), stores the run and writes the Go model file
(`<workspace>/models/families-<db>-run<N>.json.gz`, older runs' files of the database removed); `--assign` and the
import chain place new reports from that file; the listing is `families.families`. The reader's "Report family"
panel reads the Go file whenever the run has one (`DIXIE_FAMILIES_GO=0` forces the worker, `=1` forces Go), so a Go
rebuild needs no conversion. A run built by Python has only its joblib: convert it once with
`scripts/families_model_to_go.py` (docs/families-comparison.md) or rebuild. Parity: `TestFamiliesNameStoreParity`
(Python fits and marks; both sides name and store that result: prompts, `llm_usage` and every row identical),
`TestFamiliesGoRebuild` (end to end; Python lists what Go stored, identical), `TestFamiliesParity` (placing).

## The last commands: research, catalogues, news, restore

- `research` (`research.go`, also the `deep_research` tool): plan, gather (library search, web search through
  `clijobs.WebSearch`, which webtools sets to web_search's DuckDuckGo search; pages imported with
  `ingestTarget`), read (quotes located and saved as highlights), write, the gap round for `--depth deep`, the
  citation links, `verify_report` on `internal/sourcecheck`, the report file and library document, the graph from
  the highlights, the board task. `TestResearchParity` (canned search results and model replies, an httptest site,
  a fake worker): lines, report file, library, highlights, task, graph, `llm_usage` identical; the failure when
  nothing is quotable too. Python's citation links (`[[n]](url)`) are not markdown links the source checker reads,
  so its verification finds no linked citations; kept as is.
- `geipan`, `catalog` (`geipan.go`, `catalog.go`, `catalog_nuforc.go`, `bluebook_verdicts.go`): `catalog_test.go`
  (httptest range servers for archive.org and GitHub). Known differences: the Blue Book card images are made by
  Go's image packages (Catmull-Rom resampling, Go's JPEG encoder; JPEG 2000 cards are rendered through a one-page
  PDF by PDFium), so the cached `.jpg` files and what the vision model sees differ in their bytes; zip member names
  not flagged UTF-8 are not decoded as cp437.
- `news add|refresh|save|import-opml|score|sightings` (`newsshell.go`): the inline versions of the news pipeline,
  as Python's shell runs them. `TestNewsShellParity` (a feed site on httptest, canned replies): lines, feeds,
  items, entity links, watchlist hits, saved documents, `llm_usage` identical. Transport error texts are Go's (a
  feed whose host doesn't resolve).
- `backup --restore` (`backup.go`): `TestBackupRestoreParity` (the restored tables, sequences, news watch, the
  rebuilt news links, lines and result).
- `feeds.check`: `TestFeedsAndFetchImportParity` compares the job's result with `jobs_runner.run_feeds_check`.

## Research areas (profiles) and feature modules

One Go process serves every profile of the install (`profiles/` and `~/.config/dixie/profiles/`, plus the stock
`flatline` on DATABASE_URL's database). Each profile is a research area with its own `*web.Server`, pgx pool
(connecting on first use), title and caches; `web.Site` (`internal/web/areas.go`) picks the area of each request:
the `X-Dixie-Profile` header or `_profile` parameter the app shell adds to a page's own fetches and form posts,
then the `dixie_profile` cookie (set by `?profile=NAME`, the switcher in the menu header), then the default
(`dixie -p NAME serve`). `serve` creates a missing profile database and migrates every one at start;
`--read-only` skips that and opens read-only sessions (previews), `--profiles a,b` serves a subset.

One web token serves the install: the default profile's `settings.web_token` (`Server.TokenSource`); the other
databases' tokens open nothing. The worker's tool routes check the same one (its DIXIE_PROFILE is the default).

Feature modules (`features = [...]` in profile.toml; core always on): `internal/profile/modules.go` is the one map
of routes, menu entries, shell commands, job kinds, schedules, tools and presets to modules, copied to
`dixie/modules.json` for Python (`go test ./internal/profile -run TestModulesJSONIsCurrent -update`). A new
route must be added there (`TestEveryRouteHasAModule`). A module that is off: menu entries hidden, routes 404
("not enabled for this research area"), its job kinds and schedules not run for that database, its commands
refused (`dixie job`, the Go executor, the Python runner and `python -m dixie`), its tools and presets dropped
from the catalog. Jobs run once per database: one set of executors and schedules per profile pool (the first
profile on a shared database), so the `runner: go` claim split stays per database. The worker takes `profile`
in `/tools/call` and `?profile=` on `/tools` and `/agent-defaults`, and opens that profile's database on first
use; the Python runners take `--profiles a,b,c` (one loop per database, `--parallel` jobs at once in all).

The install chooses an area's modules on System → Research areas (`/system/areas`, `internal/web/areas_admin.go`,
a page of the whole install like Backups): they are kept in `<config>/areas.json`
(`{"areas": {"NAME": {"features": [...]}}}`, `profile.SetFeatures`), which `profile.Load` lets win over the
profile's `features`; the shipped profile.toml is never edited, and a broken file is ignored (the page says why).
`profile.Requires` holds the dependencies (uap-stats and sky need sightings); the page greys out a switch whose
module is missing and the server refuses it. Applying reopens the served areas (`areaControl.Reload`, the
wizard's `applyAreas`): every area's server, job lanes and schedules are built again from the new features, so
nothing needs a restart, but running jobs are stopped (the page warns and offers "Save for the next start").
Turning a module off only hides it; no data is deleted. The same page creates an area that a profile defines but the
install doesn't serve yet (`setup.CreateAreas`, the wizard's step), marking profiles with `[app] offer_in_setup =
false` experimental. `dixie/profile.py` reads the same file. Tests: `internal/profile/overrides_test.go`,
`cmd/dixie/settings_areas_test.go` (throwaway databases), `internal/web/settings_pages_test.go`.

The `creatures` module (the Bestiary, `profiles/cryptozoology`) is Go-only: the creature register
(`internal/creatures`, migration 0007, seeded by `serve` from `seed_creatures.json`), `/creatures` pages, the
creature-report variant of the sighting extraction (`Env.Creatures`; the UAP prompt is untouched) and the tools in
`internal/tools/creatures` with their preset in `agent.GoPresets`. See `docs/cryptozoology.md`. Its phase 2 (also Go-only): the commands `knownanimals`,
`habitat` and `creature-graph`, `internal/gbif`, `internal/geo` (a pure-Go GeoTIFF reader, no GDAL), migration
0009. The `uap-stats` module (report families, resemblance, flaps) is split from `sightings`: only Invisible
College has it.

The `osint` module (off in every shipped profile) holds the reconnaissance tools (`profile.Tools`: subdomains,
ip_info, reverse_ip, web_fingerprint, js_secrets, leak_check, email_headers, username_search, dns_lookup,
rdap_lookup), the `osint` preset and, through `profile.Agents` (stock agents that belong to a module), the stock
`osint` agent. Where it is off, `Registry.Keep` drops the tools from the catalog and from the presets that remain
(`recon` keeps web_search and http_get), so the loop never offers them; agents' saved tool lists are not touched,
the agent editor keeps such grants as hidden inputs under "needs the OSINT module" (`internal/web/agent_modules.go`),
and the `osint` agent is left out of System → Agents, the chat's agent list, `list_agents` and `delegate`.
Switching the module on gives everything back. `run_shell`, `run_python` and `write_file` are core and ask before
running (approval_default), and an installed app's shipped agents don't have them (`agent.Tidy`).

The Source builder (`source-builder` in `profiles/invisible-college/profile.toml`) helps add a source the app
doesn't support. Its tools are Go-only, in `internal/tools/sources` (preset `sources` in `agent.GoPresets`, core):
`source_probe` (`clijobs.ProbeSource`: robots.txt first with fetch's honest User-Agent, then one read; feed, page
with its feeds and document links, file, API answer; a dry run of a page watch with `types`), the approval-gated
`source_subscribe` (news subscribe after a robots check), `source_watch` (a `feeds` row as News → Sources adds
it, baseline unless `import_existing`) and `integration_add` (a checked TOML written to
`<config>/integrations/<name>.toml` with `<name>.md` docs, registered in `integrations`; refuses keys and tokens,
unknown fields, bad names and reserved variables; keys are set on System → Models → Keys for integrations,
`internal/web/integration_keys.go`), and `source_record` (the library note "Sources added"). News → Sources and
Add documents offer "Ask the Source builder" (`internal/web/sourcebuilder.go`), which opens
`/chat?c=new&agent=source-builder&ask=…&url=…`. Tests: `internal/tools/sources` (an end-to-end run with a scripted
model and local sites: RSS, PDF links, a CSV, a robots-disallowed site).

## Agents and model roles in an install

One source of truth: an install's agents are its profiles' `[[agents]]` (`profile.toml`), and its models are the
model roles (`internal/modelroles`, a small Go table: chat, small, vision, extraction, offline, decision) filled
from what the install can use. `internal/agent/seed_defaults.json` (Python's `DEFAULT_AGENTS`/`DEFAULT_ALIASES`,
`scripts/gen_seed_defaults.py`) only migrates older databases and seeds the development harness:

- In an installed app (`paths.AppLayout`), `agent.SeedDefaults` writes none of its aliases (no `env:*_API_BASE`
  Docker endpoints, no Hugging Face-only defaults) and `agent.Tidy` hides its generic agents (`dixie`,
  `researcher`, `coder`, `grunt`, `osint`, `analyst`, `admin`: `agents.archived`, migration 0012; nothing deleted).
- Roles are stored where the code always looked: `model_aliases` (`llm.RoleAliases`: chat → `chat`, `big`;
  small → `small`, `phi`; vision → `vision`; extraction → `extraction`; offline → `offline`, `local`; decision →
  `jev`, `decider`), and `role:<name>` resolves to them (`llm.Resolve`). The profiles' `models.default` and the
  `default_model` setting are `role:chat` / `chat`; agents without a model of their own use `role:chat`.
- A role is Automatic (`modelroles.Pick`, documented in `policy.go`) or Pinned (System → Models, the key
  suggestions). `cmd/dixie` applies the Automatic roles at start, after a key is saved or a local model is
  installed or removed, and when what is available changes (checked every two minutes). The hosted models it
  knows are the reviewed list in `internal/modelroles/catalog.go`.
- The shipped profiles' agents get no `run_shell`, `run_python`, `write_file`, `delete_document` or `graph_admin`
  tools by default (the curators also lost `integrations`, `jobs`, `models`); in an installed app, `agent.Tidy`
  removes them from existing agents whose tool list is still the seeded one. They can be granted under System →
  Agents. The development box keeps its agents' tools and its configured aliases (only missing aliases are
  filled; `default_model` set by hand becomes the pinned chat role, and extraction stays on the `small` model);
  only its current agent follows the profile's default.

## Porting a tool

A tool moves to Go by registering a Go executor for its name in the agent registry (`internal/agent`), which
replaces the bridged version (`Native(...)` wraps a Go function with Python's error and length conventions).
Keep the catalog entry (description, parameters, approval) identical, so the model sees the same tool. Test it
against the Python tool's own tests: same arguments, same output text, on a throwaway database
(`internal/testdb` in Go, the `dsn` fixture in pytest).

The library, graph and analysis tools are `internal/tools/library` (blank-imported from `cmd/dixie`): the
catalog entries are `specs.json` (`scripts/gen_tool_specs.py`), arguments are bound as `handler(ctx, **args)`
binds them (`args.go`: the same TypeError texts, Python truthiness for flags), and an output is truncated only
where the Python tool calls `truncate()`. They reuse the Go ports in `internal/clijobs` (ingest, graph extraction,
graph audit and clean, sky check, news) and `internal/web` (timelines, graph split) through `tools_export.go` in
each. `remote.go` has the ones that reach outside services: `news_subscribe`, `news_refresh` (on `newsshell.go`),
`book_lookup` (Open Library), `enrich_entity` (Wikidata, `WikidataAPI`/`WikidataEntityData` for tests) and
`sighting_reprocess`. No tool is bridged any more.
Tests: `*_test.go` there run every call through `tool_bridge.call_tool` in a guarded Python subprocess and through
`agent.Execute` in Go on the same seed (one database for reads, two for writes, rows compared), with a fake worker
for embeddings and reranking and a fake model; `TestCatalogUnchanged` checks the model-visible catalog is
byte-identical before and after `UseNatives`.

### The other tools: web, verify, models, board, integrations, jobs, MCP, plugins

`internal/agent/native.go` is the hook both tool packages use: `AddNative(NativeTool{Spec, New})` from `init()`,
`Registry.UseNatives(ctx, env)` (called in `internal/web/pages_chat.go` right after `LoadRegistry`, before the
feature-module filter), `AddDynamic` for tools known only at run time (MCP), `PyArgs` (Python's keyword checks and
TypeError texts), `NativeExact` (Python's error naming without a length cut: `tools.execute` never truncates),
`Presets` (`tools.PRESETS`), `NativeRegistry` (the Go tools alone) and `GoCatalog`: the catalog the chat, the
trigger turns and System → Tools use, built in Go for each research area (every Go tool, the MCP servers' tools,
the presets, the operator's overrides from `tool_settings`, the area's feature modules), in the Python catalog's
order. `internal/tools/catalogtest` checks it is byte-identical to what the chat used while the catalog came from
the worker (the Python catalog, `tool_bridge.tool_catalog`, with the Go tools installed over it), for the stock
profile with and without every module, invisible-college and esoteric, with overrides; the only Go-only entry is
`gematria` where Python has no plugin for it (the stock profile with the texts module). `Call.Approve` carries the turn's approval callback (delegate).

`internal/tools/webtools` (blank-imported from `cmd/dixie/tools_native.go`) has `recon` (web_search on DuckDuckGo's
HTML endpoint, the only search backend, no key; http_get; dns_lookup with dnspython's resolver behaviour and
`to_text` formats over `golang.org/x/net/dns/dnsmessage`; rdap_lookup), `osint` and `archives`, `verify`
(`internal/sourcecheck`), `case_dossier` and `claim_lineage` (`internal/clijobs/agenttools.go`), `models`
(`llm.Decide` for the logprob route), `board` and `delegate` (the Go agent loop, one level deeper, with the turn's
approvals), `integrations` (keys from the environment, which holds `secrets.env`; `call_api`'s approval is
asked by the loop with the same rule and re-checked in the tool), `jobs` (`import_folder`, `fetch_files` on the
Go import pipeline; `deep_research` on the Go research command), and `write_file`, `run_shell`,
`system_info`, `run_python` with the workspace confinement, secrets-file refusal and approval flags unchanged.
`run_python` runs `DIXIE_PYTHON`, else the checkout's `.venv` python, else `python3`/`python` on PATH; with none
the tool is left out of the catalog. Tests: `*_test.go` there run each call through `tool_bridge.call_tool`
(guarded subprocess; httpx requests rewritten to httptest servers, dnspython pointed at a fake DNS server, a fake
OpenAI-compatible model) and through `agent.Execute`, outputs compared; `TestCatalogMatchesPython` regenerates the
catalog entries from Python. Known differences: transport error texts are Go's (the httpx class names are kept:
ConnectError, ReadTimeout, TooManyRedirects); `decide` records an llm_usage row for a failed logprob request
(Python records none); dns_lookup prints record types other than A, AAAA, CNAME, MX, NS, TXT, SOA, PTR, SRV, CAA
as `error: UnknownRdatatype`.

`internal/tools/texts` is the `texts` module's `gematria` (was Scriptorium's plugin `profiles/esoteric/plugins/
gematria.py`, same entry except source `built-in`): Python's NFD mark stripping and `str.lower` incl. final sigma.
**Plugins without Python:** a plugin tool is Go code in the module it belongs to (a package under
`internal/tools/`, registered with `AddNative` and listed in `profile.Tools`). Declarative tools (TOML) or WASM
modules were considered: most plugin ideas need real logic (gematria) or call an HTTP API, which an integration
plus `call_api` already covers declaratively, and an MCP server covers third-party code; a WASM host would add a
sandbox ABI to maintain for no current plugin.

`internal/mcp` runs `~/.config/dixie/mcp.json` (same format as the Python client: stdio with `env`/`cwd`/`args`,
streamable HTTP, SSE, `headers` with `${NAME}`, `approval` auto|ask|never, `enabled`, `auth: "oauth"`, `scope`) on
`github.com/mark3labs/mcp-go`, one process-wide `mcp.Default`. Servers are connected when the registry is built
(waiting up to 10 s, failures retried after 30 s), their tools registered as `mcp__<server>__<tool>`, source
`mcp:<server>`, approval as in Python (auto asks unless the tool's readOnlyHint), results formatted as
`format_result`. Chat now offers them (`WebAgent` drops only bridged MCP tools). OAuth 2.1 with PKCE and dynamic
client registration: System → MCP (`/system/mcp`) "Log in" redirects to the authorization server; the redirect
lands on `/mcp/oauth/callback`, served by `web.MCPCallback` in front of the site (checked by its one-time state,
never by the web token, which must not travel to a third party). The redirect URI is DIXIE_PUBLIC_URL +
`/mcp/oauth/callback`, else the address the page was opened on (http only on localhost: use ssh -L). Tokens and
the client registration are kept in `~/.config/dixie/mcp_auth/<server>.json` (0600; the Python file format,
Go-only fields under `dixie_go`), never logged or shown. Tests: `internal/mcp/mcp_test.go` (the test binary as a
stdio server, a streamable HTTP server behind a fake authorization server, the full login through the callback).

System → MCP also edits mcp.json (`internal/mcp/edit.go`, `internal/web/mcp_edit.go`): add, edit, rename and remove a
server (name, transport, URL or command and arguments, headers or env as rows, OAuth and scope, approval,
enabled). The file is rewritten atomically (0600) through raw JSON, so fields and top-level keys the form doesn't
know are kept; it must read back as `LoadConfig` reads it. Secret values never go back to a page: a literal header
or env value shows as "set" with an empty field to replace it, a `${NAME}` reference as itself. "Keep in .env"
stores a typed (or already stored) value in the app's `.env` as `MCP_<SERVER>_<KEY>` (`setup.SaveKeys`; "Bearer
xyz" keeps "Bearer ${NAME}" in mcp.json) and sets it in the process. A new URL drops the server's OAuth login (a
token never goes to another address); a rename keeps it. "Test connection" connects with the unsaved form,
lists the tools and disconnects (`mcp.Test`). A stdio server runs a program: the form says so and needs a
confirmation, nothing is suggested or pre-filled, and in the app only a request from this computer may save or test
one. Tests: `internal/mcp/edit_test.go`, `internal/web/settings_pages_test.go`.

## Porting a job kind

A job kind moves when the Go job executor (`internal/jobs`, `q.Execute` in `cmd/dixie/main.go`) handles it and
the Python runner stops claiming it (`jobs_runner.KINDS` / `NOT_DEFAULT`). Results must keep the same JSON shape:
the pages read them.

## Porting a shell command (kind cli)

The headless commands of `dixie/cli.py` run as jobs of kind `cli` (`{"argv": [...]}`). Ported ones live in
`internal/clijobs`, one file per command, registered in `init()` with the options exactly as `cli.build_parser`
declares them (`args.go` parses like argparse: unique prefixes, `--x=v`, `-cVALUE`, the same error messages).
A command could keep some modes in Python (`Command.Python`); none does any more.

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
        serve --port <goport> --worker http://127.0.0.1:<workerport> --no-jobs --no-schedule --read-only

Build your own binary path (not `bin/dixie-go`, which the live server uses). `--no-jobs --no-schedule` keeps a
preview from running or queueing jobs on the live databases, and `--read-only` from migrating or creating them
(every profile's database is opened). Another research area: `/?profile=esoteric` (shot.sh takes it as a path). Stop servers by PID from `ss -ltnp | grep :<port>`,
never `pkill -f`. Screenshots: `PORT=<goport> OUT=… ~/dixie-workspace/tools/shot.sh /path`.

## Rules

- Read-only on the real database (the previews open it). Never print the web token or `.env`.
- Don't touch port 8766, `bin/dixie-go`, or the docker containers. Don't commit.
- Don't edit files other agents own (your brief lists yours). Shared files you may add one line to:
  `internal/web/server.go` (the `registerX()` call in `New`), `webassets/embed.go` (an embed pattern).
- Tests: `go vet ./... && go test ./...` and the pytest files for your modules
  (`cd ~/dixie && .venv/bin/python -m pytest -q tests/…`).
