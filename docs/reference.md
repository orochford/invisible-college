> **Developer reference (older).** This was the project's README when it was a terminal app called Dixie
> Flatline. Much of it still describes how things work underneath, but the terminal screens, slash commands and
> keyboard sections are out of date. For using the app, see the [user guide](guide/README.md); for building it,
> see [packaging](packaging.md) and [porting](porting.md).

# DIXIE FLATLINE

> "How you doing, Dixie?" "I'm dead, Case."

Dixie is a terminal harness for research, OSINT, information gathering and enumeration, data
analysis and red teaming. Tool-using LLM agents do the work. You talk to them, put work on a
kanban board, give them a library to read from, and decide what they may touch.

It is also a research workbench. You import articles, PDFs and EPUBs, read them in the terminal,
highlight and annotate passages, discuss them with agents, check that cited sources say what
they're claimed to say, and build a graph of the people, organisations, events and claims involved.
Every link in that graph points back to the passage it came from.

It is a web app: one Go binary (`dixie serve`) serves every page, and a Python worker runs what needs
Python (local embeddings and reranking, PDF pages, the agents' tools, imports and the other long jobs). Everything is stored in Postgres: agents, tasks,
conversation, knowledge base and settings. Any model LiteLLM supports works, from hosted APIs to
small models running locally. The same code can run as separate, reskinned instances called
profiles. Two ship with it: INVISIBLE COLLEGE for UAP research, and SCRIPTORIUM for esoteric and
mystical studies.

## Contents

- [Quick start](#quick-start)
- [The screen](#the-screen)
- [Agents](#agents)
- [Tools](#tools)
- [OSINT tools](#osint-tools)
- [Safety model](#safety-model)
- [Library, reader and annotations](#library-reader-and-annotations)
- [Source checks](#source-checks)
- [Research graph](#research-graph)
- [Graph cleanup](#graph-cleanup)
- [Sightings table](#sightings-table)
- [News (RSS reader)](#news-rss-reader)
- [Collections](#collections)
- [Document drops and research reports](#document-drops-and-research-reports)
- [Models](#models)
- [API keys and integrations](#api-keys-and-integrations)
- [MCP servers](#mcp-servers)
- [Reply suggestions](#reply-suggestions)
- [Profiles](#profiles)
- [Extending Dixie](#extending-dixie)
- [Configuration reference](#configuration-reference)
- [Slash commands](#slash-commands)
- [Keyboard](#keyboard)
- [Architecture](#architecture)
- [Development](#development)
- [Troubleshooting](#troubleshooting)

## Quick start

> The packaged desktop app for Windows and macOS (Invisible College: bundled Postgres, tray, setup page, no
> Docker) is described in [docs/packaging.md](docs/packaging.md). What follows is the developer setup.

```bash
cd ~/dixie
cp .env.example .env                       # then set HF_TOKEN (or another provider key)
docker compose build worker                # the Python image: worker, job runners
docker compose up -d db worker jobs jobs-heavy   # Postgres + pgvector, the worker (:8770), the job runners
PATH=$HOME/.local/go-sdk/go/bin:$PATH go build -o bin/dixie-go ./cmd/dixie
bin/dixie-go -p invisible-college serve    # the web UI on http://127.0.0.1:8766/?t=<token>; --lan for the network
```

`dixie serve` prints the link with the first characters of its token; the token is `settings.web_token` in
the profile's database. The local model containers (`decider`, `phi`, `offline`) start with
`docker compose up -d decider phi offline` when you want them. Long commands (imports, sightings, events, graph
work…) run as jobs: `dixie -p invisible-college job import ~/drop -c "UAP 2026"` queues one for the
`jobs-heavy` runner and follows its output (`dixie job …` in this README means that, with the profile from `-p`
or `DIXIE_PROFILE`). For development, `.venv/bin/pip install -e ".[dev]"` gives the Python
package and its tests; `.venv/bin/python -m dixie import …` runs a command in the foreground.

The first boot creates the schema, seeds the agents and model aliases, and creates
`~/dixie-workspace`. A HuggingFace token is enough for everything by default: chat runs on GLM
and embeddings use bge-m3, both through HuggingFace Inference Providers.

The local model containers expect their GGUF files in `./models/`:

| file | model | used by |
|---|---|---|
| `models/minicpm5-2b.gguf` | `openbmb/MiniCPM5-2B-GGUF`, `MiniCPM5-2B-Q4_K_M.gguf` | `jev` and `local` aliases |
| `models/phi-4-mini.gguf` | `bartowski/microsoft_Phi-4-mini-instruct-GGUF`, `…-Q4_K_M.gguf` | `phi` alias, `admin` agent |

`dixie serve` serves every profile (research area) of the install at once: switch between them in the menu
header, or with `?profile=NAME`. `-p NAME` picks the one a browser sees first, whose web token opens them all.
Each profile lists its feature modules in profile.toml (`features = ["core", "sightings", "sky"]`; core is always
on, the others are sightings, uap-stats, sky, texts, creatures and osint); pages, commands, jobs and tools of a
module a profile doesn't have are hidden or refused there, and System → Research areas switches modules per
install (`config/areas.json`). The `osint` module (off in every shipped profile) holds the reconnaissance tools
`subdomains`, `ip_info`, `reverse_ip`, `web_fingerprint`, `js_secrets`, `leak_check`, `email_headers`,
`username_search`, `dns_lookup` and `rdap_lookup`, the `osint` preset and the stock `osint` agent; `web_search`,
`http_get`, the archive, Reddit and social lookups and the source checks stay in core. Where it is off those tools
are not offered to any agent, the agent editor shows an agent's grants of them as "needs the OSINT module" and
keeps them, and the `osint` agent is hidden like an archived one; switching it on gives them back. The job containers run every profile in `DIXIE_PROFILES` (default
`invisible-college,esoteric,flatline`); `DIXIE_PROFILE` is the worker's default profile.

## The screen

> The terminal app (Textual) described in this section, [Slash commands](#slash-commands) and
> [Keyboard](#keyboard) has been removed. Its panes live on as web pages: Library, Graph, Sightings (Review,
> Trends, Atlas), News, Chat, and System › Agents, Models, Tools, RAG, Jobs and Usage.

The chat pane sits on the left. Tabs on the right, in order: models, library, tools, graph, sightings, usage, board
and agents. The app opens on the library. Each has a function key: `F4` models, `F5` library, `F6` tools,
`F8` graph, `F9` sightings, `F7` usage, `F2` board, `F3` agents (`F1` is chat). The reader opens full screen over everything.

| pane | what it does |
|---|---|
| **Chat** | Streams the current agent's replies, including each tool call and its result. Slash commands live here. Retrieved knowledge is added to every turn when RAG is on. |
| **Models** | The default model, model aliases, configured providers and HuggingFace Hub search. |
| **Library** | Collections on the left, their documents on the right. Import PDFs (scans OCR'd), EPUBs, images, video, audio, Office files and web pages into the selected collection; catalogue, tag, move and read them; manage collections; test retrieval. |
| **Tools** | Grant tools to agents, set approval per tool, switch tools off, and manage integrations, API keys and MCP servers. |
| **Graph** | Explore entities and their links, follow them, open the source passage behind any link, extract from documents, enrich from Wikidata. |
| **Usage** | Tokens, latency, errors and estimated cost for every model call, by period, model, agent and kind, with a per-day chart and a log of recent calls. |
| **Board** | Kanban with Backlog, In Progress, Review and Done. Press `r` to send a task to its agent. The result lands on the card and the card moves to Review. |
| **Agents** | Create, edit and delete agents: name, model, system prompt, temperature, RAG on or off, tools. Shows whether each is idle, running or failed. |

The status line under the chat shows the current agent, model, RAG state, tool count, approval
mode, whether an engagement scope is set, and this session's token count and cost.

## Agents

An agent is a configuration: a system prompt, an optional model override, a temperature, RAG on or
off, and a list of tools. Seven agents are seeded in the stock instance.

| agent | model | role | notable tools |
|---|---|---|---|
| **dixie** | default | Orchestrator. Plans, delegates and synthesises. Offloads cheap work to `small` or grunt. | everything below except shell and Python |
| **osint** | default | Passive reconnaissance first. Active enumeration only inside the engagement scope. Logs sources and timestamps. | `web_search`, `dns_lookup`, `rdap_lookup`, `call_api`, `run_shell` ⚠ |
| **analyst** | default | Data analysis. Computes with Python instead of guessing numbers. | `run_python` ⚠ (pandas, matplotlib), `write_file` ⚠ |
| **researcher** | default | Literature and synthesis. Cites every claim. | `web_search`, `ingest_url`, `decide` |
| **coder** | default | Writes and runs code in the workspace. | `write_file` ⚠, `run_shell` ⚠, `run_python` ⚠ |
| **grunt** | `small` | Cheap bulk work: summarise, extract, reformat. | `search_knowledge`, `read_file`, `http_get` |
| **admin** | `phi` (local) | Administers this Linux host. Checks facts before answering. | `system_info`, `run_shell` ⚠ |

⚠ means the tool asks for approval by default.

**Working with agents.**
- `/agent osint` switches the chat to another agent. `s` in the Agents tab does the same.
- Agents hand work to each other with `delegate`, up to two levels deep. The other agent sees only
  the prompt it is given, not your conversation.
- `/task <title> :: <description>` puts work on the board for the current agent. `r` on a card
  runs it. The result and a log of tool calls are written to the card.
- Board events, such as an agent picking up a task, each tool call and completion, are echoed in
  the chat.

## Tools

Each agent runs a loop. It streams a reply, executes any tool calls, feeds the results back, and
repeats until it answers. The default budget is twelve steps, after which it must answer.

| group | tools |
|---|---|
| **Library** | `search_knowledge`, `list_documents`, `list_tags`, `read_document`, `read_pages`, `save_note`, `ingest_url`, `ingest_file`, `update_document`, `delete_document` ⚠ |
| **Annotations** | `annotate`, `list_annotations`, `search_annotations`, `update_annotation`, `delete_annotation` ⚠ |
| **Source checks** | `check_sources`, `check_text`, `check_page` |
| **Graph** | `graph_add`, `graph_link`, `graph_entity`, `graph_search`, `graph_neighbors`, `graph_path`, `graph_timeline`, `graph_crossref`, `graph_extract`, `enrich_entity`, `graph_merge` ⚠, `graph_delete` ⚠, `graph_unlink` ⚠ |
| **MCP** | every tool of every connected MCP server, as `mcp__<server>__<tool>` |
| **Board** | `list_tasks`, `get_task`, `create_task`, `update_task` |
| **Agents and models** | `list_agents`, `delegate`, `list_models`, `ask_model`, `decide` |
| **Recon and web** | `web_search` (DuckDuckGo, no key), `http_get`, `dns_lookup`, `rdap_lookup` (modern WHOIS for domains, IPs and ASNs) |
| **OSINT** | `username_search`, `subdomains`, `ip_info`, `reverse_ip`, `web_fingerprint`, `js_secrets` ⚠, `leak_check`, `email_headers`, `reddit_user`, `reddit_search`, `social_lookup`, `archive_lookup`, `archive_snapshots`, `archive_save` ⚠. See [OSINT tools](#osint-tools) |
| **Integrations** | `list_integrations`, `read_integration_docs`, `call_api` (approval set per API) |
| **Workspace** | `list_dir`, `read_file`, `write_file` ⚠, `run_shell` ⚠, `run_python` ⚠ |
| **Host** | `system_info`: read-only overview, disk, memory, processes, services, network, Docker and error logs |
| **Plugins** | for example `gematria` in the esoteric profile |

`decide` makes a calibrated choice between explicit options and returns a probability for each
one. It follows the OpenJev protocol from openjev.com. The options are lettered, the model answers
with one token constrained by a grammar, and the option-letter logprobs are softmaxed across only
the supplied options. When an endpoint exposes no logprobs, the model writes a JSON probability per
option instead. `decide` tries the `jev` alias, then `decider`, then `small`.

```
decision by jev→openai/minicpm5-2b via option logprobs
C. Phishing: 0.999
B. Spam: 0.001
A. Legitimate: 0.000
```

## OSINT tools

Ported from [SkyFall](https://github.com/Nighty3098/SkyFall) (MIT): only the parts that work without
paid keys and fit a console. They live in `dixie/osint_tools.py`; credits in `dixie/data/CREDITS.md`.
The `osint` and `dixie` agents have all of them, `researcher` has the archive, Reddit search and
social tools. Preset names for profiles: `osint`, `archives`.

| tool | what it does | sources |
|---|---|---|
| `username_search` | accounts with a username on ~480 sites. Also checks a random control name and drops sites that "find" any name, which removes most false positives | Sherlock site rules |
| `subdomains` | passive subdomain list, nothing sent to the target | crt.sh, Cert Spotter, HackerTarget, AlienVault OTX (`OTX_API_KEY`) |
| `ip_info` | open ports, CPEs, known CVEs, hostnames, owner and ASN, reverse DNS; flags CDN and hosting IPs | Shodan InternetDB, ipinfo.io (`IPINFO_TOKEN` optional) |
| `reverse_ip` | other domains on the same IP | HackerTarget, InternetDB |
| `web_fingerprint` | one ordinary visit: redirects, server headers, CDN or WAF, missing security headers, cookie flags, robots.txt, security.txt | the target |
| `js_secrets` ⚠ | keys, tokens, database URIs and API paths in a site's JavaScript, shown masked | the target |
| `leak_check` | infostealer infections for an email, username or domain, and breaches for an email. Counts, dates, families and login URLs, never passwords | Hudson Rock (free), Have I Been Pwned (`HIBP_API_KEY`) |
| `email_headers` | Received chain with delays and originating IP, SPF/DKIM/DMARC, From/Reply-To/Return-Path mismatches, a verdict. Takes text or a `.eml` in the workspace | local |
| `reddit_user` | a Reddit account from the archive, removed posts included: span, subreddits, posting hours, timezone guess, identifiers in their text | Arctic Shift |
| `reddit_search` | a subreddit over a date range, optional keywords. Keep ranges narrow for big subreddits; whole-site keyword search times out on the archive | Arctic Shift |
| `social_lookup` | Bluesky and Mastodon profiles for a handle, plus similar Bluesky handles | public APIs |
| `archive_lookup` · `archive_snapshots` · `archive_save` ⚠ | is a page archived, how it changed over time, capture it now | Wayback Machine, archive.today |

Agents with these tools also get SkyFall's evidence rules in their prompt: every claim is marked
`[FACT]`, `[INFERRED]` or `[HYPOTHESIS] (basis: …)`. A username on several sites is not the same
person without cross-evidence, CDN and hosting IP locations say nothing about a person, and "not
found" means not found in that source at that time.

Left out on purpose: Telegram collection (needs an MTProto session), phone reverse lookups (paid),
face search, MAC geolocation, steganography and blockchain tracing. SkyFall's own MCP server can
still be added with `/mcp add` if you want those.

## Safety model

Dixie runs real commands on your machine, so the limits are explicit.

- **Approvals.** `run_shell`, `run_python`, `write_file`, the delete tools and graph merges open a
  modal before they run, as do MCP tools that don't declare themselves read-only. The modal shows
  the exact command, code, file content or arguments. Press `y` to allow, `n` to deny, or
  `a` to allow everything from then on. `/approve auto` and `/approve ask` switch modes, and the
  Tools tab can set any tool to always ask or never ask.
- **Workspace.** File, shell and Python tools start in `DIXIE_WORKSPACE`, which defaults to
  `~/dixie-workspace`. File tools cannot leave it. Paths that look like secrets are refused even
  inside it: `.env`, `*.pem`, `*.key`, `id_rsa*`, `.ssh/`, `.aws/`, `credentials*`, `*secret*`.
- **Shell is not sandboxed.** `run_shell` starts in the workspace but can reach anything your user
  can. The approval modal is the control, so read each command.
- **Engagement scope.** `/scope <targets and rules>` stores the authorised scope. It is injected
  into every agent that has active tools, with the rule that active scanning, probing and testing
  are allowed only against in-scope targets. With no scope set, agents are told to stay passive
  and ask you to set one. `/scope clear` removes it.
- **API keys.** Keys live in a file only you can read and are never shown to agents. See
  [API keys and integrations](#api-keys-and-integrations).

## Library, reader and annotations

**Importing.** Each source becomes a document with its pages kept: PDF pages, EPUB chapters, or one
page for an article or text file. Title, author and date come from the file or the page, so search
results and citations can say "UAP Briefing Notes, p. 12".

| way in | how |
|---|---|
| a path or URL | type, paste or drag it into the Library tab's import box, or `/ingest <path or URL> #tag …`. Quoted paths, `back\ slash` escapes, `file://` URLs and several dropped files at once all work |
| the upload page | `/upload` (or `U` in the Library tab) serves a page where you drop files from your own computer's browser. They are imported as they arrive |
| the file picker | `i` in the Library tab browses folders and shows readable files only |
| the inbox | copy files into `<workspace>/inbox/`, then `u` in the Library tab or `/inbox import` |
| agents | `ingest_url`, `ingest_file` (from the workspace) and `save_note` |

Web pages go through trafilatura, which keeps the article text and drops navigation, adverts and
comments. A folder is imported recursively.

**Over SSH.** The picker and paths refer to the machine Dixie runs on, not your laptop. Dragging
a file into the terminal pastes your laptop's path, which the server cannot open; Dixie says so.
Two ways to get files across:

The upload page. `/upload` prints a URL with a one-off token. The page listens on the server's
localhost only, so forward the port from your laptop and open the URL there:

```bash
ssh -L 8765:localhost:8765 me@server      # then open http://localhost:8765/?t=… on the laptop
```

`/upload lan` listens on every interface instead and prints the server's LAN address, so any
machine on your home network can open it. It is plain HTTP protected by the token: use it on a
network you trust. `/upload stop` (or `U` again) turns it off; quitting Dixie does too. Files up
to 4 GB, any type the importer reads (PDF, images, video, audio, Office, EPUB, text). `DIXIE_UPLOAD_PORT` changes the port.

Or copy files into the inbox, then import them:

```bash
scp ~/Downloads/*.pdf me@server:~/dixie-workspace/inbox/                         # stock instance
rsync -av papers/     me@server:~/dixie-workspace/esoteric/inbox/hermetica/     # a profile, tagged #hermetica
```

Subfolders of the inbox become tags. Imported files move to `<workspace>/library/`. The Library
tab shows how many files are waiting. URLs need no copying at all.

**Reading.** `enter` or `o` on a document opens the reader, as does `/read <id or title words>
[page]`.

| key | action |
|---|---|
| `]` `[` · `g` · `/` | next and previous page · go to a page or chapter · find text across the document |
| select text | shift+arrows or drag with the mouse |
| `h` · `n` · `q` | highlight · note · question on the selection (notes and questions take `#tags`) |
| `c` | send the selection to chat: it rides along with your next message, with doc id and page |
| `x` | ask the current agent to explain the passage in context |
| `tab` · `enter` · `e` · `d` | move to the marks list · jump to a mark · edit its note · delete it |
| `esc` | back to the main screen |

Highlights, notes and questions are painted in the text in different colours. The marks list shows
every mark with its page, note, tags and who made it, because agents annotate too.

**Annotations.** Marks are embedded, so `search_annotations` finds what you marked as important by
meaning. Agents add marks with `annotate`, giving a quote copied from `read_pages`. The quote is
located in the document automatically, tolerating whitespace and case differences.

**Search and tags.**

```
/search login portal #acme       semantic search inside documents tagged acme
/docs #acme                      list documents with a tag
/tags                            every tag with its document count
```

Tags are normalised to lowercase, a leading `#` is dropped, and spaces become dashes. Re-importing
the same source replaces its content but keeps its tags. The knowledge base is pgvector with an
HNSW index. Chunks are about 1200 characters with 150 of overlap and never cross a page boundary.
Every chat turn retrieves the top five chunks for agents with RAG on.

## Source checks

Dixie vendors the `sourcecheck` library (`dixie/sourcecheck/`, spec in `docs/sourcecheck/`). It
answers one question by text matching, with no model in any verdict: does the page a sentence
cites say what the sentence claims?

| verdict | means |
|---|---|
| verified | the quoted passage is in the article body as written |
| partial | no quote given, but every figure, name and date is in the body |
| unsupported | a figure, date or the quote is not in the page, or the title belongs to another article |
| unreachable | no usable page text from any route |
| unchecked | a check could not run, which is never a pass |

It also says whether each page is live, dead, moved, paywalled, blocked or a soft 404.

**Using it.**
- `/autocheck` is on by default. Every reply that cites sources as markdown links is checked
  afterwards, and the verdicts appear under it. `/autocheck off` stops that.
- `/check` checks the last reply, and `/check <url>` checks a single page.
- Agents with `check_text` are told to cite with links, quote verbatim where it matters, and check
  their drafts before answering. `check_sources` takes explicit citations, and `check_page` checks
  one URL.
- `check_sources` with `paraphrase: true` also asks the local `jev` model whether the page states
  the claim in other words. That reading is shown beside the verdict and never changes it.

**Things to know.** Only a quote earns `verified`. Bare years and small counts are deliberately not
checked as figures, so a claim with wrong years but correct names can come back `partial`. Pages
already in your library are checked against the stored text without a fetch. Runs, captures and
checks are written to append-only tables in each instance's database, and a trigger refuses
updates and deletes. Fetching goes direct, behind the library's private-address guard. A paid
Bright Data route is available with `DIXIE_SOURCECHECK_BRIGHTDATA=1`, `BRIGHTDATA_API_KEY` and
`BRIGHTDATA_ZONE`. Policies are `open_web_research`, the default, `interactive_advisory` and
`customer_report_strict`.

## Research graph

The graph holds entities and typed, directed relations between them.

- **Entity types:** person, org, place, event, program, claim, concept, artifact, document, date.
- **Relations:** for example `works_for`, `testified_to`, `funded`, `supports` or `contradicts`,
  with optional dates and a confidence.
- **Evidence:** both entities and relations carry evidence, meaning a document, page and verbatim
  quote, an annotation, or an external URL.
- **De-duplication:** names are matched case-insensitively against names and aliases, so repeated
  extraction converges on one node.

**Building it.**
- `graph_extract` has the cheap `small` model read a document's marks, the default, or its pages.
  It returns entities and relations, each relation backed by a quote that is then located in the
  source. Running it again adds nothing already known.
- `graph_link` and `graph_add` let agents, or you through them, record what they read, with the
  quote.
- `enrich_entity` pulls description, aliases, dates, website, Wikipedia link and relations such as
  employer, membership, party, positions and citizenship from Wikidata. Wikimedia requires contact
  details in requests, so set `DIXIE_CONTACT` to an email address or URL first.
- `graph_crossref` lists every page in the library that mentions an entity, with context.

**Exploring it.** The Graph tab (`F8`) is a neighbourhood explorer, which works better in a
terminal than a drawn graph.

| key | action |
|---|---|
| `/` · `enter` | search · focus an entity, or follow the selected link |
| `backspace` | back along the trail |
| `o` | open the reader at the passage behind the selected link, with the quote selected |
| `x` | extract from a document: `3` (its marks) or `3 pages 1 10` |
| `w` · `c` · `t` · `p` | enrich from Wikidata · cross-reference · timeline · shortest path to another entity |
| `e` · `m` · `d` | edit the description · merge a duplicate in · delete |

Agents get the same views as text: `graph_entity` for a card with links and evidence,
`graph_neighbors`, `graph_path`, `graph_timeline` and `graph_search`. A visual graph belongs in a
web view, which can be built later on the same tables.

## Graph cleanup

Extraction from scans leaves junk and duplicates: FOIA exemption codes ("1.4(a)"), classification
markings, archive stamps ("NND 917033"), and the same thing under several spellings ("Case #16814" /
"Case 16814", "Wright Patterson AFB" / "Wright-Patterson Air Force Base", OCR misreadings of names).

```bash
dixie graph-clean            # dry run: what would be deleted and merged (the model review still runs)
dixie graph-clean --apply    # do it; the graph tables are saved first
```

Three passes: **junk** names are deleted with their links; **exact** duplicates (same letters and
digits, any case or punctuation) are merged; **review** candidates (shared rare words, similar
spelling, acronyms) are shown to the `small` model in batches and merged only when it confirms them.
The merge keeps the best-connected entity; the others' names become its aliases, and their links and
evidence move over (a link that becomes a duplicate keeps its quotes). Redacted or illegible names are
never merged, because each stands for something different. Everything is logged to
`<workspace>/graph/cleanup-<time>.jsonl`, with a backup in `backup-<time>.json.gz`. Run it while no
graph extraction is running. Agents have it as `graph_cleanup` (dry run unless `apply`, approval needed).

Extraction now skips junk names, and new entities match existing ones on the same letters and digits,
so the graph stays cleaner as it grows.

## Undoing bad merges

Extraction sometimes folds different things into one entity, and a cleanup merge can't be undone by
another merge. `dixie job graph-audit` (the `graph_audit` tool for agents) lists suspect
entities, the most-linked first:
- **People whose names clash:** two surnames ("Bob White" holding James Lacatski and Jim Lovell), or one
  surname with different first names ("Neil Armstrong" holding Mary Lou Armstrong). Different spellings
  of one name (Vallée, Vallee, Valle) don't count, and neither does a given name the other version also
  has (Allen Hynek, J. Allen Hynek).
- **Descriptions carried as aliases:** "ten-year old boy", "the witness", "he".
- **Catch-alls:** a generic name ("the committee", "Subject…") holding several different proper names, or
  a person, event, object or document with 40 or more aliases spanning 10 or more unrelated names.

`graph_split` fixes one. It moves the chosen aliases into an entity of their own, or into an existing
entity with that name. Links and evidence go with them when their quotes name only the moved aliases; the
rest stays put and is counted, so nothing is reassigned on a guess. It asks for approval first.


To fix the worst ones in bulk:

```bash
dixie job graph-audit --fix top --limit 15     # or --fix 28,5,4; writes a plan, changes nothing
dixie job graph-audit --apply-plan ~/dixie-workspace/graph/fix-plan-<time>.json
```

`--fix` asks GLM-5.3-Flash (`small`; the full GLM-5.3 thinks until it runs out of tokens on this task) to sort each entity's names into three groups:
- **keep:** this entity, including pen names, birth names and spelling variants (John Keel was Alva John
  Kiehl);
- **groups:** other people or things, each split off into its own entity, or into the existing entity of that
  name;
- **drop:** pronouns and descriptions such as "the pilot", kept in `attrs.dropped_aliases`.

Read or edit the plan file, then apply it. The graph is backed up first. A link or quote moves only when it
names the split-off group and nothing that stays; quotes that name nobody stay where they were.

Most quotes don't name who they are about ("I noticed an object between sorties"), so after a split most links
stay on the original entity. `graph-audit --reassign <plan file>` moves the ones whose quote names exactly one
split-off entity and none of the original's own names. Even that can misfire when a quote names the other side
of the link ("Allen Hynek and I left the Blue Book office" is Vallée's, not Hynek's), which is why page context
is not used.

For the rest, a model reads each link: `graph-audit --assign 28,5 [--sample 50]` gives GLM-5.3-Flash the quote,
the page around it and the book's title and author, and asks who the `[X]` side of the link really is: the
entity itself, an entity split off from it, another named person or thing, or "unclear". It writes a decisions
file and changes nothing. `graph-audit --apply-assign <file>` then moves only the links the model was sure of
and whose answer matches exactly one existing entity (backup first). Names not in the graph are left for you;
nothing new is created. Use `--sample` first and read the answers.

### Communities and brokers

```bash
dixie job graph-communities              # the latest run (computes one if there is none)
dixie job graph-communities --rebuild    # a new run; --types person,org,program,event,document
```

People, organisations and programmes (by default) become an analysis graph, with each tie weighted by the
number of relations plus the number of distinct documents behind them. Catch-alls, descriptions ("the
committee", "Subject (interrogated pilot)") and single short names ("Al", "Jose") are left out because they
would glue unrelated groups together; the page lists them. Louvain finds the communities (fixed seed), and four
more seeds measure how stable each community's membership is (best-match overlap, 1 = identical). The small
model names the 40 largest from their top members and the documents that tie them; the names are labels to
check, not findings. Brokers are entities with high betweenness (sampled from 500 sources) whose ties spread
across communities (participation ≥ 0.3); each bridge keeps the strongest tie to the other community and a quote
behind it. The latest three runs are kept (tables `graph_community_runs`, `graph_communities`,
`entity_community`); nothing else in the graph changes. A run takes about a minute and a half.

### Graph backups

`dixie backup` saves the graph (entities, relations, evidence) to `<workspace>/graph/backups/` and keeps the
newest 14. The app takes one by itself once a day while it runs (`backup_schedule` setting, on by default). To
take them when the app is closed, add a cron line yourself, e.g.:

    15 3 * * * cd ~/dixie && bin/dixie-go -p invisible-college job backup >> ~/dixie-workspace/graph/backups/backup.log 2>&1

`dixie backup --list` lists them, together with the ones taken before every cleanup, fix and reassign.
`dixie backup --restore FILE --yes` puts a backup back in one transaction. The current graph is saved first,
watch terms keep their entity, and news links are rebuilt.

### Timelines

Who was where, and when: a timeline of a person, organisation or programme, built from its links.

```bash
dixie job timeline "Hynek" --with "Vallee,Project Blue Book"
```

Roles (works for, member of, leads, affiliated with, founded) become spans where the link gives one; cases it
investigated, witnessed, took part in or testified about, its publications, its statements and its places become
dated marks. Each fact says where its date came from, in order of trust:

- **explicit**: the link's own date (for a case link this is usually the case's date);
- **case**: the date of the case it links to (a year in the case's name, else the commonest year on its links);
- **quote**: a single year written in the quote behind the link, no later than the source;
- **source**: only the date of the document it was read in (publication year, or an official record's own date).
  This dates the telling, not the act.

The active range is the middle 90% of the firmly dated acts that need the entity present (roles, places, cases
witnessed or taken part in). Warnings point at impossible timelines, usually a bad merge or a misattributed link:

- **out of era** (people and programmes): acts more than 40 years outside the bulk of the others, e.g. "Hynek works
  for Magdalen College, 1660", from an Oxford case on the same page;
- **before birth / after death**, when the graph knows the dates (Wikidata or a description such as "(1910–1986)");
- **implausible span**: a person's firmly dated acts spanning more than 80 years.

On the 400 most-linked people, organisations and programmes it flags 38 out-of-era timelines, 38 implausible spans
and 1 act after death: a review list for bad links and merges, not proof of one.

The web page `/timelines?e=<id>&e=<id>` puts several on one axis (lanes per entity, colour by kind, solid marks for
explicit or case dates, hollow for quote or source dates, a toggle for firmly dated facts only), lists the warnings
with their facts and links every mark to its page. Each graph entity page links to its timeline. The Curator's
`entity_timeline` tool gives the same as text.

### Claim lineage

Where does a claim come from, and who repeats it? The graph holds about 27,000 claims, many of them the same
assertion worded differently. `dixie job claims --threads` groups those into claim threads: claims that
share uncommon words become candidate pairs, and the `small` model confirms which pairs are the same claim (the
graph itself is not changed; threads live in `claim_threads` / `claim_thread_members`). The first run made 793
threads from 1,107 confirmed pairs of 2,012 candidates in about two minutes. A few merges are wrong (two different
speeds or sizes counted as one claim), so read a thread's wordings before relying on it.

For one thread (`claims --claim "swamp gas"`, the `claim_lineage` agent tool, or `/claims` in the web UI):
- every source that asserts, disputes or mentions it, oldest first, with who said it and the quote;
- the earliest attestation;
- citation links between those sources, only where the evidence shows one: a `cites` link in the graph between
  entities standing for the two sources, a reference such as "Jessup, 1955" on the citing page, or the cited
  title named there. Similar wording alone never counts as copying;
- circular sourcing (cycles) and sources that cite a later-dated one;
- independent attestations: sources that cite no other source of the claim, as far as the evidence shows.

Dates are approximate: a book's publication year; for official records, whose publication field is the release
date, the most common earlier year on their first pages ("the record's own date", shown with the release year).
An edition date can make an old book look young. Citations are rarely explicit in the evidence, so most threads
show every source as independent: read that as "no citation found", not as proof of independence.

The web pages: `/claims` lists the most attested and most disputed threads and searches claim wording;
`/claims/<thread>` shows the sources in time, a who-cites-whom diagram placed by year, and links to each page and
graph entity.

### Retellings

Many documents about one incident are often one account, copied or retold: a book quotes another book, a file
copies a memo, two writers quote the same witness statement word for word.

```bash
dixie job retellings                 # compare every incident told in 2+ documents (about 1.5 minutes)
dixie job retellings --event 132305  # just one incident
```

For each incident (events table) told in two or more documents, the page text around each report's quote is compared
between documents:

- **Shared wording:** a run of at least 12 consecutive words in common, after removing case, accents, punctuation,
  hyphenation and common OCR noise; or 9–11 words when at least 4% of the passages' 5-word sequences match, since
  scanned copies of one file break into shorter runs. Calibrated on the library: in a hand-checked sample of 20
  passing pairs, all 20 were real copies or quotations of a common text; runs of 6–8 words were often stock
  phrases ("the object appeared to be a") and don't count. Topic or vocabulary alone never counts.
- **Cites:** the later text names the earlier one: a reference such as "(Keyhoe, 1953)", its title, or a 'cites'
  link in the graph (the same detection as claim lineage).

Shared wording means one document copied, quoted or retold the other, *or both quote a common source*; the arrow
only follows the dates (records by their own date, books by publication year). Documents joined by either kind of
link count as one account; the rest are **independent accounts**, which means no shared wording or citation was
found, not proven independence.

On the current library: 482 incidents compared, 235 shared-wording and 28 citation links; in 180 incidents some
documents repeat each other, and their 561 documents amount to 336 independent accounts.

`/retellings` ranks incidents by how many of their documents repeat one another; `/retellings/<incident>` shows
the independent accounts, a year-by-year diagram of who repeats whom, and each shared passage side by side with
links to both pages. Other code can call `retelling.independence(repo, event_ids)` for the counts. Results are
stored in `retell_edges` and `incident_independence`; they're dropped when the incidents are rebuilt
(`dixie job events`), so run `retellings` again after that.

### Disputes

```bash
dixie job disputes --rebuild        # find them, measure each side, write checked summaries
dixie job disputes [--q WORDS]      # list, most active first
dixie job disputes --show ID        # one dispute in full
```

A dispute is one of three things:
- **contested claim**: a claim (a claim thread, or a claim outside any thread) that some sources assert
  (reported, supports, claimed, testified_to…) and others contradict (contradicts, denied, refuted, disputes);
- **rival claims**: two claims of which one contradicts the other in the graph. A rival of a contested claim is
  shown as a third position beside it rather than as a separate dispute;
- **verdicts disagree**: an incident whose reports carry different official outcomes (explained, insufficient data,
  unexplained) in different collections, for example a Blue Book verdict against a book that calls the case
  unexplained.

For each side: the sources and the people or organisations taking it, with their quotes and pages; the first and
latest year (publication or record year, as in claim lineage); and how many of its sources are independent, meaning
they cite no other source of the same side. Only citations the evidence shows are counted, so this is an upper
bound. A dispute is "still live" when a side was asserted in the last ten years. The topic is the graph community
most of its people and organisations belong to (from `graph-communities`).

Disputes with two or more sources get a neutral summary of each side, written by the small model from that side's
numbered quotes only. Every sentence is checked against those quotes and their pages (the dossier's checker), and a
sentence that adds something not there is left out and listed. Nothing says which side is right. Most contested
claims come from a single book that reports a claim and its rebuttal, so they have no summary; read the quotes.

`/disputes` lists them (filter by kind, topic, still live, words); `/disputes/<id>` puts the sides in columns,
with a combined timeline and links to the claim lineage, the graph and each page. The Curator has a `disputes`
tool (list, search, or one dispute in full). Tables: `disputes`, `dispute_positions`, `dispute_assertions`; the
graph itself is never changed.

## Sightings table

One row per reported sighting or incident, pulled from a collection's pages: date and year, time of
day, location, region, country, duration, number of objects, shape, colour, witnesses and witness kind
(military pilot, police, civilian…), sensors (visual, radar, FLIR, infrared, camera, video, satellite…),
behaviour, outcome (unresolved, resolved, insufficient data, under analysis, hoax) and explanation
(balloon, birds, satellite, starlink…), a one-line summary and a quote located on the page, so every
row links back to its source.

```bash
dixie sightings -c "PURSUE releases"                  # extract (2 pages per call; resumes where it stopped)
dixie sightings -c "PURSUE releases" --redo           # re-extract finished documents
dixie sightings --stats decade                        # counts: year, decade, country, region, shape, color,
dixie sightings -c "AARO imagery" --stats outcome     #   witness_kind, sensor, outcome, explanation, …
dixie sightings --export ~/sightings.csv              # spreadsheet of everything (or -c one collection)
```

**The Sightings tab** (`F9`) lists the table with a detail panel for the selected row. Type a filter
after `/`: `country=iraq sensor=flir 2020-2024 unresolved c="PURSUE releases"` (keys: c/collection,
country, region, place, shape, colour, sensor, witness, outcome, explanation, doc; a year, a range or a
decade such as `1950s`; outcome words; any other words search the text). `o` or enter opens the
source page in the reader with the quote selected, `s` cycles counts for the current filter (by decade,
country, sensor, outcome, explanation, shape, witness kind, collection), `e` exports the filtered rows
to `<workspace>/exports/`.

The same commands work in chat as `/sightings …`. Agents query it with `sighting_search` (filters on
any field: collection, years, country, region, place, shape, colour, sensor, witness kind, outcome,
explanation, free text) and `sighting_stats` (counts grouped by any of those), so questions such as
"Middle East sensor cases 2020-2024, by outcome" are answered from the table rather than from
retrieval. Within a document, mentions with the same date and place, or the same case number, become one
row; across documents rows are kept separate, so the same incident told by an FBI file and a book shows
up twice (linking them is the job of a corroboration pass).


**Fixing a wrong sighting.** A row can be wrong because the model misread the page, or because the page
text is garbled OCR. Press `R` on it in the Sightings tab and choose:

- **Re-extract:** GLM reads the row's page, and the pages either side, again. New and better-located rows
  replace the old ones. Any earlier row the new pass doesn't find again (same page and place, or a
  closely similar summary) is kept, so a reprocess never loses a sighting. Rows from other pages are
  left alone.
- **Re-read page, then re-extract:** the vision model first transcribes the page image again from the
  source PDF, which reads poor scans better than the local OCR used at import. The old page text is
  kept in the document's `page_history`, the page's search chunks are rebuilt, and highlights on the
  page are moved to where their quote now is.

In bulk:
- `dixie sightings --reprocess 12,40`: row ids, shown in the detail box.
- `--reprocess unlocated`: every row whose quote wasn't found on its page (add `-c` to limit it to one
  collection).
- `--reprocess unpaged`: documents with such rows that have no page recorded, re-extracted whole.
- `--reprocess doc:123`: one whole document.

Add `--reread` to re-read the pages first. It only applies to pages that were OCR'd or described at
import; a PDF's own text layer is kept. Agents have the same as the
`sighting_reprocess` tool, which asks for approval. Each reprocess is logged in the document's
`meta.sightings.reprocessed`.


### Places, sky checks and events

```bash
dixie job geocode              # place names -> coordinates
dixie job skycheck             # what was in the sky for each dated, placed sighting
dixie job events               # group reports of the same incident
dixie job events --show 20 --cross    # the incidents found in the most documents and collections
```

**Geocoding.** Military grid references (MGRS) and coordinates written in the text are converted locally.
Everything else is looked up on OpenStreetMap's Nominatim, trying "place, region, country", then the
region, then the country. Nominatim allows one lookup a second, and every query is cached. Each row
records where it was placed (`geo_label`) and how precisely (`grid`, `coordinates`, `place`, `region`,
`country`, or `none` for "in orbit" and places that can't be found).

A match is accepted only if it passes these checks; otherwise the next, less specific query is tried:
- **Country.** The match is in the report's country, when the report gives one.
- **State.** A US report that names its state, as its region or as part of its place ("Boise, Idaho"), is
  placed only in that state. The place text is tried in shorter and shorter pieces, and without this check a
  leftover piece could match anywhere in the country: "Great Falls, Montana, baseball stadium" was placed at
  a stadium in Tampa.
- **States are looked up as states.** A US state is looked up with Nominatim's structured search
  (`state=` and `country=`), cached under `state:<name>`. As free text, "Washington, United States" finds the
  capital and "New York" the city.
- **Washington DC** is accepted only when the report's text says DC ("D.C.", "District").
- **Businesses and roads.** A match that OpenStreetMap files as a business, building, office, road or similar
  (`addressOnly` in `internal/clijobs/geocode.go`) is turned down for a place name, unless the place text is an
  address or spells out the match's name in full, in two or more words. "Rendlesham Forest" and "Adler
  Planetarium" are kept although they are filed as a park and an amenity; "Sixty Café" for "sixty-five
  miles from Rome" and "His Atrium" for "his home" are not.

`dixie job geocode --recheck` corrects rows placed before these checks existed. It:
1. looks up again, a few hundred at a time (`--refresh-kinds N`, 300 by default), the cached matches saved
   before the kind of place was recorded, and records it; a query that now finds a different match has its
   old match dropped from the cache;
2. resets the rows placed in another country, in another state than the one they name, on a business or road
   that fails the check above, on Washington DC without saying so, or on a match no longer in the cache;
3. places the reset rows again. Their sky checks are deleted and redone by the next `skycheck`.

**By hand.** The **Fix the place…** dialog (Atlas card, incident page) sets a report's place from an
OpenStreetMap search (`GET /sighting/place/search?q=`, up to six matches) or from typed coordinates
(`POST /sighting/<id>/place {lat, lon, label}`; `{none: true}` takes it off the map; `{undo: true}` puts back the
place before the last fix by hand). The row gets `geo_source = 'researcher'`, which neither `geocode` nor
`--recheck` touches; the old values go into `review_prev`, so Review's undo works on it too. The report's sky
check is deleted for the next `skycheck`, and its incident is moved to its new centre straight away.

The **Places** analysis (System → Analyses, and nightly) runs `geocode --recheck`, so an older library is
corrected over a few nights. Run **Incidents** afterwards so the incidents follow.

**Sky check.** For each sighting with a full date and coordinates, computed offline with skyfield and the
JPL DE421 ephemeris (1900–2052):
- the Sun's altitude (day, twilight or night);
- the Moon's position and how much of it is lit;
- bright planets and the six brightest stars above the horizon, with bearing, altitude and magnitude;
- active meteor showers;
- rocket launches from 24 hours before to 2 hours after, with the distance to the launch site
  (Jonathan McDowell's GCAT launch log).

The time used is always stated:
- the record's own time, converted from local time with the historical time zone for the place;
- an approximate time for "evening" or "dusk", say 30 minutes after sunset;
- 22:00 local when only the date is known.

The ephemeris and launch log live in `~/.cache/dixie/sky`.

**Fireballs, weather balloons and weather.** `skycheck` then adds three context checks to each sky check
(`skycheck --only fireball,balloon,weather [--redo]` runs just these on reports already checked). The hour-sensitive
parts need a clock time in the report; date-only and approximate times are recorded as "no clock time". A source that
couldn't be read is recorded as "not checked", never as nothing found.
- **Fireballs:** NASA/JPL CNEOS fireball database (public; large bolides seen by US government sensors since
  15 April 1988). Fireballs within 24 h and 1,500 km are listed; a match is within 60 minutes and inside the fireball's
  horizon distance (√(2·R·h) for its altitude, 30 km when unknown: about 620 km). Only the largest bolides are in it,
  so "no match" means no large recorded fireball, not no meteor. Earlier reports are "not covered".
- **Weather balloons:** NOAA IGRA v2 station list (public domain): stations within 200 km active that year. Actual
  release times are only in 100–170 MB files per station, so times come from the standard synoptic schedule,
  releases about an hour before 00 and 12 UTC (00/06/12/18 UTC at stations averaging three or more a day), from 1957.
  A balloon climbs 90–120 minutes, bursts at 25–35 km and its remains fall for about 40 more, while stratospheric
  winds carry it 100–250 km, so a report from 1 h before to 2 h after a nominal hour within 200 km is flagged as a
  *scheduled* launch in the window, not a confirmed one. Earlier, or at stations with fewer launches, the hour is
  unknown and nothing is flagged. The window covers about a quarter of the day, so the Trends page shows that
  chance rate beside the result.
- **Weather:** NOAA ISD-Lite hourly surface observations (public domain, NOAA Open Data on AWS): the nearest station
  within 100 km with an observation within 2 hours. Cloud cover, sky obscured, temperature and dew point (a spread
  of 1 °C or less: fog or mist likely), precipitation and wind. ISD-Lite has no visibility field, and coverage before
  the 1970s is thin. Station-year files are cached in `~/.cache/dixie/sky/isd-lite` (missing ones are remembered).

**Events.** Sightings are joined when they have the same date and places within 75 km, or the same date
and the same specific place name when they couldn't be placed precisely ("New Mexico" alone doesn't
count). A case reference joins reports too, but only one that looks like a real case id: numbering local
to one document ("Incident 4") is ignored, and a file number covering many incidents ("4AF-1208-I") only
joins reports that share a date. Undated rows join only by case reference. An event can be one incident
or a local wave on one day, such as Portland on 4 July 1947. The rules are conservative: an incident reported
with different dates stays split rather than two incidents being merged. Each event records its rule
(`match_basis`), how many reports, documents and collections it has, and whether one of them is a
primary record rather than a book.

**An incident's position** is where most of its reports agree: the report with the most others within 75 km,
and the average of it and those others. Reports placed only at their state or country count only when no
report has a precise place. (It used to be the average of all of them, so one badly placed report could move
an incident hundreds of kilometres: Kenneth Arnold's 1947 sighting near Mount Rainier was shown in South
Dakota.)

**Incident numbers change** every time `events` runs, because the table is rebuilt. Links that must keep
working point at one of the incident's sightings instead: `/incident?s=<sighting id>` opens the incident that
sighting belongs to now. `/incident/<id>` also works, until the next rebuild.

`dixie job events --review` catches what the rules miss. It finds same-day pairs that are close
(within 150 km) or share a distinctive place word ("Rainier"), and GLM decides whether each pair is one
incident. Confirmed pairs join as "model-confirmed same incident". Every decision is stored against the
sightings, so rebuilds keep it and no pair is asked about twice.

In the Sightings tab:
- **Order:** newest first; `d` flips it.
- **Filters:** `seen=2` lists sightings whose event is in two or more documents, and `event=N` lists one
  event's reports.
- **Details:** the detail box shows the coordinates, the sky check and the event.
- **Counts:** `s` now also counts by light conditions and GEIPAN class.

Agents get `event_search`, `event_get` and `sky_check`.

### Feeds: checking sources for new files

A feed is a source page that keeps getting new files: a release page, a case list. Checking it lists what
the page links to and downloads only the links it hasn't seen before. New files go into the feed's
collection and through the whole chain: import, graph, sightings, places, sky checks, events and the
near-miss review. The feed remembers every link it has seen, so release ZIPs deleted after unpacking
aren't fetched again.

```bash
dixie job watch                                  # list feeds: last check, next check, what came in
dixie job watch check                            # check every enabled feed now
dixie job watch check pursue                     # or just one
dixie job watch add aaro https://www.aaro.mil/UAP-Cases/Official-UAP-Imagery/ -c "AARO imagery" \
    --every 24 --baseline                                # --baseline: what's there now counts as seen
dixie job watch disable pursue · enable · remove
```

In chat it's the same with `/watch`.

**Schedules.** While the app runs, it checks feeds that are due every 10 minutes. It only says something
in the chat when files arrived or a check failed. To check without the app, add a cron line:

```
0 * * * *  cd ~/dixie && bin/dixie-go -p invisible-college job watch check --due >> ~/dixie-workspace/imports/watch.log 2>&1
```

`--due` only checks feeds whose interval has passed, so running it hourly is cheap. Only one checker runs
at a time per database: the app's and cron's checks don't collide, because a database lock makes the
second one skip.

### Exporting the library

```bash
dixie job export                 # into ~/dixie-workspace/exports/export-<time>/
dixie job export --chat          # also chat history and model usage
```

It writes:
- `dixie.pgdump`: the whole database, for an exact restore with `pg_restore`.
- `library.sqlite`: the research tables in one file: documents and page text, sightings, sky checks, events,
  the graph and its evidence, highlights and feeds. It opens in Datasette, DB Browser, pandas or R.
- `csv/<table>.csv.gz`: one CSV per table.
- `schema.json` and `README.md`: the columns, and what each table holds.

Search vectors are only in the dump. `/export` does the same from chat.

### Books you add yourself

Drop PDFs or EPUBs into `~/dixie/uploads/` (or use `/upload`), import them into a collection, then run the
processing chain on what's new:

```bash
dixie job import ~/dixie/uploads -c "UFO books" --kind books
dixie job process -c "UFO books"     # graph, sightings, places, sky checks, events
```

### Web UI

The analysis pages open in your browser, built from the library as it is at that moment.

```bash
bin/dixie-go -p invisible-college serve --lan   # on your home network; without --lan, this machine only
```

Over SSH: `ssh -L 8766:localhost:8766 <server>`. The link carries a token (`settings.web_token`), kept between
restarts, so bookmark it. It's plain HTTP, so use `--lan` only on a network you trust.

Pages:
- **Atlas** (`/atlas`): sightings on a world map with a year timeline. Filter by outcome, corroboration
  (incidents in 2+ documents), sky conditions, collection and text. Each sighting has a case card with
  its source page, sky check and event. `?s=<id>` opens one sighting, and `w` in the Sightings tab copies
  that link for the highlighted row. The page is rebuilt at most once a minute.

  **Play** runs the reports forward a year at a time: a big year label and count on the map, the newest
  year's dots popping in and older ones in the window fading. Choose a window of 1, 5 or 10 years, or "all so
  far" to let them accumulate, and a speed. ◀ / ▶ (or the arrow keys) step a year, space plays and pauses,
  dragging on the timeline picks where to start. A fresh play starts at the first year with at least 2% of
  the busiest year's reports (1897, the airship wave); the filters above apply while it plays.
- **Library** (`/library`): every document, searchable by title or author and filterable by collection.
  Each opens in the page view.
- **Page view** (`/doc/<id>`): the page image on the left, the text stored for that page on the right.
  This is the place to check OCR, vision descriptions and re-reads against the source:
  - PDFs are rendered page by page, cached in `~/.cache/dixie/pages`.
  - Photos are shown as they are.
  - Videos play from the start of the section's time range, with their keyframes below (click to enlarge).
  - EPUB chapters, web articles and notes have no page image, so their text shows alone, with a link to
    the original web page where there is one.

  Above the text it says where the text came from: the PDF's text layer, OCR, a vision description, or a
  re-read, with earlier versions kept. Sightings taken from the page and your marks on it are listed below
  the text. "On this page" lists the graph entities whose evidence cites the page, most-cited first: each
  name opens its graph page, and "show" highlights the quote that cites it.

  Keys: `←` `→` change page, `+` `−` `0` zoom, `/` searches the whole document. Search words are
  highlighted in the text and, on PDFs with a text layer, boxed on the image. Drag the divider to resize.

  Ways in:
  - in the reader, `w` copies a link to the current page;
  - in the Sightings tab, `W` copies a link to the sighting's page with its quote highlighted;
  - in the atlas, the case card's "open the page" link.

  Fixing text in the page view:
  - Edit text (`e`) corrects a page's stored text by hand.
  - Re-read with vision transcribes a PDF or image page again (30–90 s).
  - Revert puts back the previous text.

  Each change rebuilds the page's search index, keeps the old text, and re-checks highlights and sighting
  quotes on the page.
- **Review** (`/review`): the doubtful sightings, one at a time beside their source page. The queue holds
  sightings whose quote wasn't found on their page, PURSUE first; switch to "not placed on the map" or
  "either" at the top.
  - Keep (`k`) marks a row as checked.
  - Edit any field and Save fix (`f`, or ctrl+enter). The old values are kept, and Undo fix (`u`) puts them
    back.
  - Drop (`d`) keeps the row in the table but leaves it out of searches, stats, exports, the atlas and events.
  - Skip with `s` or `→`. Select a passage in the page text and press `q` to make it the quote.
  - If no page is recorded, the page is found by searching for the quote. `[` `]` step through pages, and the
    page you settle on is saved with the fix.
  - After fixing a place or date, run `geocode`, `skycheck` and `events` to update the map, sky check and
    incidents.
- **Trends** (`/trends`), titled "Patterns in reported UFO sightings": a scope line, a folded methodology,
  how complete each field is, then five sections.
  - **When were reports dated?** Reports per decade by collection, then **which source covers which years**: one
    band per collection over the years it has dated reports, darker where it has more (relative to its busiest
    year), labelled with its range, the years holding its middle 90% and its total, plus a short note on the
    source (Blue Book closed in December 1969, the Condon study ran 1966–68, AARO from 2022, NUFORC self-reported
    and not investigated). A caption worked out from the data explains a fall in the counts that the sources
    account for, e.g. "The drop after 1969 reflects the sources: Project Blue Book index ends in 1969…"; it is
    recomputed as collections are added, and says nothing when there is no such drop. The same table is under
    "How far can the counts be trusted?". Waves (one bar per year since 1900 against
    a running baseline: a year at least three robust deviations above the median of the ten years around it,
    with 20+ reports and twice that median, listed with its reports, incidents, top countries and collections;
    click a year for the atlas). If a `reference_counts` table holds cited yearly totals (AARO and ODNI annual
    reports and the like), they appear on the waves chart as hollow diamonds on their own right-hand axis, with
    a tooltip and a table giving the figure, what it counts, its scope and a link; they are reported totals, not
    rows in the library, and nothing is drawn when the table is missing or empty. Then month of the year (with the share of July that is the 1947 wave); hour of the
    day for reports with a clock time; and two null checks, day of the week and phase of the Moon, against an
    even spread with a χ² figure.
  - **What was described?** Top countries, how long it lasted (free text read as a length of time, in bins
    that grow about fivefold; how many couldn't be read is stated) and the number of objects.
  - **What changed over time?** Each decade's share by collection (which sources make up each decade), shape,
    sensors, kind of witness and explanation given, with n under each column and sparse columns faded.
  - **How do outcomes vary?** First **How reports flow**, a Sankey chart: 2–4 stages chosen from collection,
    decade, sensors, kind of witness, shape, outcome and explanation (default collection → sensors → outcome,
    kept in the URL as `sk=` and `sm=0`). Band width is the number of reports (or incidents) sharing both values;
    with outcome among the stages every band is split and coloured by outcome, otherwise bands take their source
    box's colour. "Include not stated" (on by default) adds grey boxes so each stage sums to the total; off, it
    says how many were left out. Beyond the 8 largest values per stage the rest are grouped as "other" (decades
    are never grouped). Hover for count, share of the total and share of the source box; click (or Enter on) a
    band or box for exactly those reports on the atlas; the flows are also listed as a table. In incident mode an
    incident takes the values of its first report that states each field, and its own outcome when it has one.
    Then each decade's share by outcome, the explanations given (grouped into families,
    with how many were marked resolved or hoax), and "How unresolved rates vary": the share unresolved by
    collection, number and kind of witnesses, sensors, documents reporting the incident, sky at the time and
    number of objects, each with a 95% interval. *Compare: within each collection* repeats each panel per
    collection, because a pooled gap can just reflect which collection the reports come from. Groups under 30
    reports are greyed and marked "small sample". Then **what was in the sky** at the time, from the sky checks:
    a bright planet up, Venus up, a Moon over half lit, a meteor-shower peak, a rocket launch within 1,500 km
    in the 3 hours before; split by outcome and by decade. Facts that depend on the hour use only reports with
    a clock time (date-only checks were computed at an assumed 22:00). Coincidence is not cause. Beside it,
    **fireballs, weather balloons and the weather**: a large CNEOS fireball within 60 minutes, a *scheduled*
    weather-balloon launch within 200 km (with the share expected by chance, about a quarter), mostly cloudy or
    overcast, fog or mist likely or sky obscured, and precipitation. Each share is over the reports its source
    could check (clock time, inside the source's years and range), and the caption says how many were left out
    and why. Sources and windows are under "Sky checks" above.
  - **How do sources compare?** Project Blue Book, GEIPAN, the documents and books, and NUFORC side by side, one
    bar per source (this section ignores the filters). One vocabulary for all: GEIPAN A/B, Blue Book's named
    explanations and the documents' "resolved"/"hoax" are *explained*; GEIPAN C and "Insufficient Data" are
    *insufficient data*; GEIPAN D and "Unidentified" are *unexplained*; the rest is *not stated* and counted
    beside the bars. Panels: verdicts by source (95% intervals; Blue Book shows how many verdicts have been read
    so far); what the explained cases turned out to be (GEIPAN's French explanation texts are sorted into the
    same families by keyword — ballon, Vénus, ISS, rentrée… — and anything naming no cause stays "other");
    unexplained share by decade (only decades with 30+ verdicts); the same incident in two sources and whether
    their verdicts agree, with the disagreements linked to the atlas (fills in once the events grouping has
    been re-run after an import); and what people describe — shape, sensors, time of day — including NUFORC,
    which is self-reported and never adjudicated so it has no verdict bar. Bars and points open those records on
    the atlas (`?g=<source>&o=<verdict>`). Sources differ in era, country, intake and standards, so this compares
    the records, not the phenomenon.
  - **How far can the counts be trusted?** How many reports and documents tell each incident, the most retold
    incidents (each links to the atlas with all its reports), and data quality per collection: the share whose
    quote was found on its page, hand-review counts (reviewed, fixed, dropped) and how often each field is
    stated. This table ignores the filters and is the only place dropped reports are counted.

  Every chart says what it shows and what it leaves out, e.g. "7,789 dated reports shown · 4,537 undated
  excluded"; the outcome-by-decade chart explains why it uses fewer reports than the headline Unresolved figure
  (it needs a year). *Count: Incidents* counts each incident once instead of each report: reports grouped by
  date and place in the events table, since several documents often retell one account rather than add
  independent witnesses. Categories keep the same colour under every filter. Axes end just above the largest
  value. Filter by collection and years; every chart has a table underneath, and every bar has a tooltip with
  its count, share and denominator and can be reached with the keyboard. Shapes, sensors, witness counts,
  times, countries and explanations are grouped from the extracted free text, so read small differences with
  care.

  Click a decade column or an "unresolved" row, or use the "1940s: 2,005 reports — view in atlas" links in the
  tables, to open the Atlas with only those reports, under the same collection, year and count filters (an
  incident brings all its reports). A row shows only the reports with a stated outcome, matching its count. A
  "Filtered:" strip above the map names the selection and has links to clear it or go back to Trends. Reports
  dropped in review are left out of both pages.
- **Graph** (`/graph`): search the research graph by name or alias. With no search it lists the most
  connected entities of each type. An entity's page shows:
  - its aliases;
  - its relations grouped by type, the first 12 of each, with "show more";
  - the quotes behind them, each linking to its page in the page view with the passage highlighted;
  - a neighbourhood map of its 40 most tied entities (click one to open it);
  - a "possible bad merge" panel, where the graph audit finds names that don't belong together;
  - news items that mention it, under "In the news";
  - "Split this entity": choose, for each name, whether it stays, goes to a group (another person or thing,
    which becomes its own entity or joins an existing one of that name and type) or is dropped as a
    description. "Ask the model" fills the choices in for you to check. "Preview" shows which entities would
    be created or joined and how many links and quotes would move, without changing anything; "Split" backs
    up the graph to `<workspace>/graph/backup-before-websplit-*.json.gz` and applies it. Same rules as
    `graph-audit --apply-plan`.

  `W` in the Graph tab copies the highlighted entity's link.
- **Communities** (`/graph/communities`): the research graph's communities and the entities that bridge them
  (see Communities and brokers). Each entity page also shows its community and role.
- **Report families** (`/families`): reports grouped by what they describe. Built with
  `dixie job families --rebuild` (about two minutes, plus the model naming each family); `families` alone
  lists them.
  - **How:** each summary's words (TF-IDF, 1–2 grams) are reduced to 100 dimensions (truncated SVD). The report's
    shape, part of day, duration, number of objects and sensors are then added as a light one-hot nudge (weight
    0.3), and k-means groups the unit vectors. k is chosen by silhouette on an 8,000-report sample (24–64 tried;
    silhouettes around 0.1 are normal for short free text, so families overlap). The model only names each family,
    from its top terms and ten most typical reports.
  - **Kept out on purpose:** outcome, explanation and verdict sentences (GEIPAN's "le GEIPAN classe…"), so a family
    says what was seen, not how it was judged. Project Blue Book rows aren't placed: its index lines hold only case
    number, place and verdict. Reports with fewer than 4 descriptive words aren't placed either.
  - **NUFORC:** the centres are fitted on every other report plus a random 25,000 of NUFORC's self-reports, then
    every report is assigned, so NUFORC doesn't set every centre.
  - **French:** GEIPAN summaries are mapped onto English terms with a fixed lexicon; other French words are dropped.
  - **Two review lists** (prompts, never verdicts): "resembles explained reports" (unexplained, nearer the centre
    than half the family, in a family where 60%+ of 30+ adjudicated reports were explained) and "fits no family"
    (beyond the family's median distance + 3 median deviations).
  - **Pages:** the families with a map (similar families close together, circle area = reports), sources and
    verdicts per family; each family's composition and reports, most typical first; the two lists. Every report
    links to its case card and source page. The atlas takes `?fam=<id>` and `&fl=outliers|resembles`.
  - **Stored in** `report_family_runs`, `report_families` and `sighting_family`; a rebuild replaces them.
- **Resembles explained** (`/resemblance`): unexplained and insufficient-data reports ranked by how much they
  resemble reports a source explained, and the reverse: explained reports that look unlike their stated
  explanation. A review list; it decides nothing. Built with `dixie job resemblance --train` (about five
  minutes); `resemblance --score` scores reports added since with the saved model; `resemblance` alone lists the
  counts.
  - **Training data:** every report with an adjudicated outcome and enough description: GEIPAN (A/B with its
    identification text mapped to an explanation family, D unexplained), and documents with a stated outcome and
    explanation. Project Blue Book can't take part yet: its index rows hold no description. Families with fewer
    than 25 reports join "other".
  - **Model:** multinomial logistic regression (no class weighting, so p keeps the real proportions) over the
    description's words (TF-IDF 1–2 grams, the report families' French lexicon) plus shape, part of day, duration,
    objects, sensors, the sky and context checks, country, decade and source. Words that name a cause ("balloon",
    "Venus", "meteor", "hoax", …) are left out, because explained reports often state their own explanation: the
    model has to work from what was described.
  - **Evaluation:** 5-fold cross-validation grouped by incident (retellings never sit on both sides) and
    leave-one-source-out, per source, with a calibration plot and the strongest weights per class. Within a
    source it separates explained from unexplained reasonably (AUC ≈ 0.88 documents, 0.81 GEIPAN); trained on the
    other source it barely does (≈ 0.53, 0.69), and the page says so: read scores within a source.
  - **Lists:** each scored report shows the family it most resembles, p, the features that pushed it there, and
    its three most similar explained reports, with links to its case card, page and the review queue
    (`/review?s=`). Unexplained reports that were in the training set are scored out of fold. Possible mislabels:
    out-of-fold p of the stated family under 0.15 while another class is over 0.5.
  - **Stored in** `resemblance_runs` and `resemblance_scores` (the newest three runs are kept); the fitted model is
    saved in `<workspace>/models/`.
- **Flaps** (`/flaps`): bursts of reports close in place and time, each tested against the same place's usual
  rate. Built with `dixie job flaps --rebuild [--eps-km 50 --eps-days 3]` (a few minutes, plus the model
  naming each flap); `flaps` alone lists them.
  - **Which reports:** those with a full date and a place precise to a town, site, grid square or coordinates
    (about 102,000, 94% of them NUFORC self-reports, so most flaps are American).
  - **How:** reports go into grid cells about 50 km across and into days. For every occupied cell-day, the local
    count is the 3×3 block of cells within ±3 days. The expected count is that block's rate over ±3 years, leaving
    out ±30 days, counting only the sources present and only the days they cover: each place is compared with
    itself, which accounts for population and each source's intake there. A cell-day counts with 5+ reports, 4×+
    the expected count and a Poisson tail probability under 1e-5; touching cell-days form one flap. The page shows
    the number of flaps at 25 km/1 day and 100 km/7 days too.
  - **Kinds:** multi-source (two or more collections); single source (one catalogue of separate reports such as
    NUFORC or GEIPAN); one document (one book's or file's account or list). "Source-wide ×N" means the source's
    whole intake jumped those days, which usually points to something seen from far away or to how the source took
    reports in. "Incidents" counts retellings of one incident (incident table) once.
  - **Coincides with** (listed, never claimed as explanations): orbital launches within 1,500 km from the day
    before, Starlink launches up to three days before, CNEOS fireballs within 1,000 km (from April 1988),
    meteor-shower peaks within two days, 4 July and New Year in the US.
  - **Pages:** a map and a timeline of the flaps, the table, and each flap with its baseline, sources, places,
    shapes, outcomes, coincidences and reports (ten most typical marked). The atlas takes `?flap=<id>`; press play
    there to watch it unfold.
  - **Stored in** `flap_runs`, `flaps` and `flap_reports`; the newest three runs are kept.
- **Chat** (`/chat`): see Web chat below.
- **Add documents** (`/add`): see below.
- **News feeds** (`/news`): see below.

#### Add documents (`/add`)

Drop files on the page, or choose them, to put them in the library from the computer you're browsing on. Pick an
existing collection or type a new name, and add tags if you like.
- **Takes:** PDF (scans are OCR'd), EPUB, images, Word/Excel/PowerPoint, text, Markdown, CSV, JSON and HTML,
  up to 200 MB a file (`DIXIE_WEB_UPLOAD_MB` changes the limit).
- **Checked before it's kept:** a file over the limit is refused before it is read. What a file really is
  comes from its first bytes, not its name: an `.exe` renamed `.pdf`, a zip that isn't an EPUB or Office file,
  or a "text" file holding binary data is refused. Names lose any folder parts.
- **Already there:** the content is hashed as it arrives; a file whose content is already in the library is
  reported as a duplicate with a link to it (and joins the collection if it had none), and isn't imported again.
- **Importing:** new files are saved in `<workspace>/uploads/web/` and imported one at a time on the server
  through the normal importer, with the collection's settings. The page shows each file's progress: uploading,
  queued, importing, done (with a link to the document), already there, or failed with the reason. Leaving the
  page doesn't stop the imports.
- **Process after import** (off by default, needs a collection): once the queue is empty, runs the same chain as
  `process -c <collection>` (graph, sightings, places, sky checks, incidents). It uses the model and can take a
  long time; model usage is recorded as usual.

#### News feeds (`/news`)

The RSS reader's subscriptions in the browser:
- **Subscribe** by pasting a feed address or a site's home page (the feed it advertises is found and shown),
  with a folder, how often to check it (5 minutes at least) and, optionally, a collection that keeps a copy of
  every new article.
- **Edit in place:** folder, interval, on/off and collection save as you change them. **Remove** asks first;
  articles already saved to the library stay. **Refresh** one feed or all enabled feeds.
- **OPML:** export the subscriptions, or import a file of them (up to 2 MB).
- **Latest items** with their relevance score (0–3), filtered by feed and score.

Feed addresses must be `http://` or `https://` and may not point at this machine or a link-local address, since
the server fetches them. Every request needs the link's token, and every change also has to come from the page
itself (same origin).

#### Web chat

`/chat` talks to the same agent as the terminal chat: the profile's current agent, model, tools, library
scope, engagement scope and tool-step allowance. It reads these from the settings at each message, so a change
made in the terminal applies to the next web message. Conversations are the same ones the terminal keeps. The
list on the left shows all of them, the terminal's console conversation included, and **New conversation**
starts another. A turn in either place is saved as it happens and shows up in the other.

- Replies stream in. Tool calls appear as one line each, which you click to see the result. The model's
  thinking is folded away under "Thinking".
- **Approvals:** every tool that needs approval in the terminal asks in the browser with **Allow once** /
  **Deny**, even when the terminal is set to `/approve auto`. Requests that go unanswered for 10 minutes are
  denied. There is no "always" button.
- MCP server tools only run in the terminal, so the web leaves them out and says so.
- If you close or reload the page, the reply keeps going and is saved. Reopening the conversation picks up the
  rest. Only one reply runs at a time in each conversation.
- Messages are rendered as a safe subset of Markdown (paragraphs, lists, tables, code, links). HTML in model
  output is shown as text.
- Security: same token as every page. Posts must be JSON from the page's own address, so another site can't
  post into your chat. With `serve --lan` anyone on your network who has the link can use the agent and its
  tools, approvals included, so share the link only with people you'd let type in your terminal.

### GEIPAN

GEIPAN, the French space agency CNES's UAP office, publishes its case base, about 3,300 cases each graded:
- **A** identified;
- **B** probably identified;
- **C** not identified, for lack of data;
- **D** not identified after investigation.

Its site doesn't accept automated downloads. Instead, download the "All cases" CSV from the case search
on cnes-geipan.fr in a browser, put it in `uploads/`, then:

```bash
dixie job geipan ~/dixie/uploads/cases.csv           # preview: how the columns were read
dixie job geipan ~/dixie/uploads/cases.csv --apply   # import
```

Each case becomes a document in the GEIPAN collection and one sightings row, read straight from the file
with no model. GEIPAN's grade goes in `source_class`; the outcome is A/B resolved, C insufficient data,
D unresolved. Re-importing the file updates the cases rather than duplicating them.
`dixie job catalog geipan FILE.csv [--dry-run]` does the same as `geipan FILE.csv [--apply]`.

### Project Blue Book index

`dixie job catalog bluebook [--dry-run]` imports an index of the Air Force's Blue Book case files
(1947–69) from the Internet Archive item `bluebook` ("Project Blue Book, 10,000+ case files", US Air Force
records, public-domain mark). It reads the table of contents of the item's four zips (1940s, 1950s, 1960s,
19XXs) with a few ranged requests, without downloading the 22 GB of PDFs, and saves the lists under
`<workspace>/catalogs/bluebook/` so a re-run doesn't fetch them again.

Each case file is named year-month-case number-place (`1947-06-9668874-Boise-Idaho.pdf`), which gives:
- the month (`1947-06`), or only the year when the month is `xx`;
- the place and US state (abbreviations such as `N-M` or `Ariz` expanded), or the country outside the US;
- `case_ref` `BB <case number>` and a link to the case's PDF.

The rows go into the "Project Blue Book index" collection: one document per year, with a page per month
listing that month's cases, which is what each row's quote points at. `source_class` is "Blue Book case
file".

**Verdicts and full dates.** The index has neither; `outcome` stays empty ("unstated") until read.
`catalog bluebook --verdicts [--limit N [--in-order]] [--concurrency 6] [--redo]` reads them from the case's
first pages:
- **Fetching:** only the scans needed are fetched, with ranged requests into the stored zips: the start of the
  PDF, its cross-reference table and one page image. That is about 170 KB per page, against 1.5–3 MB for the
  whole PDF.
- **Which page:** the vision model (`vision` alias) names the form: the Project 10073 record card (with a
  Conclusion box), the Temporary ATIC Form 329 incident card (used about 1947–52, with no Conclusion box), or
  another page. If page 1 has no marked Conclusion box, page 2 is read as well.
- **Verdicts:** a ticked or typed Conclusion box is used as written. Otherwise a handwritten evaluation note
  (common on ATIC 329 cards: "Balloon", "Insuff Info", "Prob Meteor") is used only if a second read of an
  enlarged view of the page agrees, meaning the same outcome and explanation family. Faint handwriting is
  where the model both misses and invents. Notes that don't pass are kept in the cache as `unconfirmed_note`
  and the row stays unstated.
- **Dates:** the same call reads the printed date and time (DATE, DATE-TIME GROUP, DATE OF INFO). They
  replace the index's year-month only when they agree with it (date `YYYY-MM-DD`, time as printed, e.g.
  "0355Z", "2130 local"). A disagreeing date is noted in the cache and the index value kept.
  `catalog bluebook --dates` does this for cards cached before dates were read (model calls only).
- **Saved:** the verdict as written goes into the row's summary with its method, page and confidence, e.g.
  `Air Force verdict: "Insuff Info" (handwritten note on Temporary ATIC Form 329, read by vision OCR;
  confirmed by a second, zoomed read, page 1, high confidence)`. Page images and answers are cached in
  `<workspace>/catalogs/bluebook/verdicts/`. A re-run skips done cases and retries failed ones.
- **Spread:** `--limit` spreads cases over all years for a representative sample; `--in-order` takes the
  first N by date.

How verdicts map to the outcome:

| Verdict on the card | Outcome | Explanation |
|---|---|---|
| Unknown / Unidentified | unresolved | |
| Insufficient Data / Insuff Info | insufficient data | |
| Hoax | hoax | |
| Named explanation (A/C, Radiosonde, Prob Meteor…) | resolved | family: balloon, aircraft, astronomical, satellite, light phenomenon, birds, other… |
| "No case", "Case Missing", stamps, initials alone, long typed remarks, nothing legible | left empty | |

"Possibly" and "Probably" are kept with the explanation, e.g. "balloon (probable)".

Checks:
- **Pilot** (100 cases spread over 1947–69, page 1 only, before ATIC cards were handled): 78 read. In a
  spot-check of 20, none was wrong.
- **First 200 cases by date (1945–48, mostly ATIC 329 cards):** 94 verdicts (34 from a Conclusion box,
  60 from confirmed handwritten notes) and 106 unstated (71 with no verdict found, 35 notes not confirmed).
  Dates were read and agree for 158.
- **Spot-check of 20 early cards:** the 10 verdicts kept were all correct. Without the confirming read, 2
  invented "Balloon"s and a typed remark had got through.
- **Expect more unstated in the early years:** many ATIC cards have no evaluation written on them.

Cost: about 0.2 MB and 6–15 s per case at 6 at a time. archive.org serves these zips slowly (about 10 KB/s
per request), so the whole run takes about a day.

Re-running replaces the earlier import. After importing, run `geocode -c "Project Blue Book index"` and then
`events`, so Blue Book cases group with reports of the same incident from the books and releases.

### NUFORC reports

    dixie job catalog nuforc [FOLDER] [--dry-run] [--no-embed]

Imports the National UFO Reporting Center's public reports (1925–2023, about 96,400, 91% from the US) as
cleaned for TidyTuesday 2023-06-20 ("UFO Sightings Redux": `ufo_sightings.csv` and `places.csv` from
github.com/rfordatascience/tidytuesday). It fills the decades after 1970 that the other sources barely cover.

- **Licence:** the TidyTuesday repository is CC0 1.0. The reports come from NUFORC (cleaned by Jon Harmon). NUFORC's
  own terms couldn't be read, because its site answers automated clients with a Cloudflare challenge, and the site
  itself is never accessed. The files come from GitHub. Personal research use, credited to NUFORC.
- **Stored as:** the collection "NUFORC reports (TidyTuesday 2023)", one document per year with a page per month,
  and one report per row. Each row has date, time (00:00 is read as "not given"), city, state, country, shape,
  duration and summary, with coordinates from places.csv (geonames), so no geocoding is needed.
- **No outcome:** these are self-reported and NUFORC doesn't judge them, so outcome stays empty. Keep them apart from
  the official sources when comparing.
- **Re-running** replaces the earlier import. Sky checks and `events` can run on the new rows afterwards. Both take
  a while over 96,000 rows; try a sample first.

### National Archives UAP Records Collection

    dixie job catalog nara-uap [FOLDER] [--dry-run]

Imports Record Group 615, the US National Archives' Unidentified Anomalous Phenomena Records Collection (2024
NDAA), from the National Archives Catalog dataset on the AWS Registry of Open Data (bucket
`nara-national-archives-catalog`, `descriptions/record-groups/rg_615/`, about 340 JSON Lines files, 13 MB).

- **Licence:** US Government work. The bulk dataset is the route NARA publishes for downloads; the Catalog API
  (which needs a key and asks clients not to store its answers) is not used.
- **Stored as:** the collection "NARA UAP Records Collection (RG 615)", one document per item (source
  `nara:<naId>`, linked to catalog.archives.gov): a first page with NARA's description, series, creating agency
  and UAP record identifier, then one page per digital file with NARA's extracted text. `meta.nara` keeps the
  bucket file, the files' URLs and the use restriction. Items marked as possibly under copyright keep the
  description only.
- **Updates:** a re-run lists the bucket and downloads only files whose ETag changed (kept with a manifest in
  `<workspace>/catalogs/nara-uap/`); only items whose record changed are replaced; items no longer listed are
  kept and counted. FOLDER reads saved files without fetching.
- **Afterwards:** the documents wait for graph extraction (`graph`, or System → Analyses → Graph of waiting
  documents); `process -c "NARA UAP Records Collection (RG 615)"` finds the sightings.

### Sky reference files

    dixie job skydata [--dry-run]

Downloads again the files the sky checks read into the shared sky cache: NASA/JPL CNEOS fireballs (US Government
work) and the GCAT launch log and sites (J. McDowell, CC BY 4.0). The checks fetch the launch log only when it is
missing, so without this they never see launches after the first check. Each file is checked before it replaces
the old copy.

Both are on System → Data sets, with a weekly "Keep up to date" switch (run by the hourly `analyses.nightly`
job, at night, when no import is running).

### Reference counts

    dixie job refcounts [--list]

Official and survey report totals as reference points: counts, not report rows. Each figure is in
`internal/clijobs/data/reference_counts.json` with the URL it was read from, its period, and the date it was read, so it can
be reviewed in git. The command loads them into the `reference_counts` table, replacing what was there.

- **Canadian UFO Survey (Ufology Research):** cases per year, 1989–2024, about 25,200 in all. Counted from the
  survey's openly published "Total Data (1989-2024)" spreadsheet. The survey also gathers reports from online
  databases, NUFORC among them, so it overlaps NUFORC for Canada.
- **AARO:** 650 cases tracked as of 19 April 2023, a cumulative figure. Stated by Dr. Sean Kirkpatrick to the
  Senate Armed Services subcommittee; the hearing transcript is on govinfo.gov.
- **Not included, with the reason in the file:**
  - the ODNI 2021 and 2022 reports and the FY2023 and FY2024 consolidated annual reports: dni.gov, aaro.mil and
    defense.gov refuse automated clients, and congress.gov's robots.txt shuts out AI agents;
  - GEIPAN's yearly totals.

  To add the official report figures, download the PDFs yourself and enter each one in the file with its page and
  period.

## Case dossiers

One cited document per incident, gathering everything the library holds on it:

```bash
dixie job dossier "Socorro 1964"      # words: lists the matching incidents and graph entities to pick from
dixie job dossier e:132305            # an incident (events table); e:1,2,3 combines several
dixie job dossier s:4281              # the incident a sighting belongs to
dixie job dossier entity:84209        # a graph event entity: the reports on the pages that cite it
```

Also at `/dossier` in the web UI (pick, build, read; a "Dossier on this incident" link sits on every atlas
case card) and as the Curator's `case_dossier` tool. Sections:

1. **Summary**, written by the model (`small`, temperature 0) from the numbered reports only. Each sentence
   cites the reports it rests on and is then checked: its names, numbers and dates must appear in the cited
   reports (verified), or at least on their pages (partly verified, marked); a sentence with no citation or
   with a detail found nowhere cited is left out and listed, struck through, with the reason. The check uses
   the source checker's text matcher on the stored page text, since the citations are library pages rather
   than web addresses.
2. **Reports**: every report across books, government files and catalogues, with date, time, place,
   witnesses, description, verdict and links to its page (quote highlighted) and the atlas.
3. **Official verdicts** side by side, with how each was obtained (Blue Book record card read by the vision
   model, GEIPAN grade, the document's own statement); NUFORC reports are marked as never adjudicated.
4. **Sky, weather and other context** from the sky checks, reports with the same reading grouped. When some
   reports state a clock time, the ones checked at an assumed hour are left out (and counted).
5. **People, organisations and programmes** cited on the same pages, with links to the graph.
6. **Where the sources disagree**: dates, number of objects, country, places more than 50 km apart, verdicts.
   Computed, not written.
7. **Open questions**, labelled as the model's suggestions.
8. **Sources**.

A graph entity is mapped to reports through the pages that cite it: reports on those pages are kept when they
contain one of its proper names (e.g. "Antonio", "Trinity"), and held to its most common year. Dossiers are
saved as `<workspace>/dossiers/<slug>.md` and `.html` and as a library document in the "Dossiers" collection,
so they can be searched and cited; building one again replaces it.

## News (RSS reader)

The News tab (`F10` in Dixie; `F5` in Invisible College) reads RSS and Atom feeds. Feeds sit on the left
with unread counts, grouped by folder. The middle column lists the items, newest first. The text the feed
carries shows below.

Subscribe with `a` in the tab, `/news add <URL> [--folder F]` in chat, or `dixie news add <URL>`. A site's
own address is enough: the feed it advertises is found (The Black Vault's document archive, Liberation Times
and most blogs work this way). `dixie news import-opml feeds.opml` brings a subscription list from another
reader; `export-opml` writes yours.

| key | action |
|---|---|
| `r` · `a` · `/` · `u` | refresh all feeds · add a feed · search titles and text · unread only |
| `enter` · `m` · `s` · `A` | read the item (marks it read) · read/unread · star · mark everything in view read |
| `i` · `v` · `c` | save the full article to the library · save and open it in the reader · save and attach it to your next chat message |
| `o` · `y` · `e` · `x` | open in the browser · copy the link · edit the feed (title, folder, interval, auto-save collection) · unsubscribe |

Saving fetches the full article page (not just the feed's summary) into the library, tagged `news` and with
the feed's folder name. Search, the reader, annotations, the graph and source checks then work on it. Item
markers: `•` unread, `★` starred, `▪` saved to the library.

Each feed is checked on its own interval (default 60 minutes) while the app runs. Conditional requests keep
unchanged feeds cheap. `/news schedule off` stops the schedule (`on` restarts it). From cron: `dixie news refresh --due`.
A feed set to auto-save (`--auto "<collection>"`, or `e` in the tab) puts every new item into that collection
by itself. That suits a narrow, high-value feed; for a busy news site, save items by hand.

Agents have `news_search` and `news_feeds` (read-only), plus `news_subscribe`, `news_refresh` and `news_save`
(with the library-edit tools). Ask the Curator "what's new on the feeds this week about AARO?" and it searches
the items, then saves the ones worth citing.

**Triage.** Every new item is scored for UAP relevance by the `small` model (0–3, with a one-line reason):
- 3: central (cases, AARO, disclosure, hearings)
- 2: relevant
- 1: tangential (space, drones, defence)
- 0: unrelated

The News tab opens on **Relevant** (2 and 3); `h` hides off-topic items in any other view. Items are also
linked to the graph entities they name, by exact match on proper names and acronyms, so an entity's web page
lists its news. `news score` scores anything not yet scored; `news score links` rebuilds the links after the
graph changes.

**Watchlist.** `w` in the tab, `/news watch add <term>` or the `news_watch` tool adds a term: a word, phrase
or name. Items mentioning it, or linked to the graph entity of that name, appear under **Watchlist**, and new
matches are announced in chat after each refresh.

**Sightings from the news.** After each refresh, relevant items (scored 2 or 3) are asked, in cheap batches,
whether they report a specific sighting: a **new** one, a **retelling** of an older case, or **none** (policy,
hearings, opinion, books). Each sighting item is saved as a library document in the **News reports** collection:
the full article when the site lets us fetch it (honest User-Agent, robots.txt respected), otherwise the text
the feed carried, marked "feed text". The usual sightings extraction then runs over it (same model and rules,
quote located on the page), with `source_class` "news report" or "news report (retelling)", followed by
geocoding and the sky and context checks. A news report's outcome is whatever the article says, usually none.
Several outlets covering one incident give several rows; `events` joins them into one incident.

At most 5 items are processed per refresh and the rest wait for the next one; each item is done once
(`--redo` replaces its rows). New sightings are announced in chat with links, the News tab preview and the
`/news` page show "→ N sighting(s) extracted", and they appear on the atlas and Trends like any collection.

```bash
dixie job news sightings --backfill     # every relevant item not processed yet
dixie job news sightings 412 --redo     # one item again
dixie job news sightings off            # stop doing it after refreshes (on to resume)
```

This is separate from `watch` (Feeds, above), which watches a release page for new files to download.

## Collections

A collection is a dataset: a records release, a shelf of books, a site's texts, research sources.
Every document is in at most one collection; tags cut across them (`#nimitz` can sit on a memo, a
video and a book). Kinds: `records`, `books`, `research`, `web`, `mixed`.

**The Library tab** lists collections on the left (All documents, each collection, No collection)
and the selected one's documents on the right. Imports typed into the box, picked with Browse or
dropped on the upload page go into the selected collection. A books collection shows author,
title, year and publisher, sorted with `s` (recent, author, year, title).

| focus | keys |
|---|---|
| collections | `n` new · `e` edit (name, kind, description, source, import defaults) · `space` use for search · `d` delete (keep or delete its documents) · `R` retry failed imports · `g` build the graph · `x` export · `b` look up every book |
| documents | `o`/`enter` read · `e` catalogue (title, author, year, publisher, ISBN, series…) · `b` look the book up · `m` move to a collection · `t` tags · `r` rename · `d` delete · `a` marks |

**In chat:** `/collections`, `/collection <name>` (a card: contents by type, pages, size, video
hours, highlights, graph entities, failed and unsupported files), `/collection new <name> --kind
books`, and `/collection <name> rename|kind|describe|source|set|use|retry|graph|enrich|export|delete`.
`set` takes import defaults: `graph=on copy=on enrich=off ocr=hosted vision=off transcribe=off`.

**Using collections for search.** `/use UAP books` (or `space` on a collection) limits chat
retrieval, agents' `search_knowledge` and research to those collections, and the status line shows
`using: …`. `/use all` undoes it. `/research … --collection "UAP books"` scopes one report. Agents
have `list_collections`, `collection_info`, `move_to_collection` and `book_lookup`, and
`search_knowledge` / `list_documents` take a collection.

**Imports and collections.** `--collection NAME` creates the collection if needed (`--kind books`
for a new one) and uses its import defaults unless a flag overrides them. With `copy` on (or
`--copy`), files are kept under `<workspace>/collections/<slug>/`; `fetch` downloads there. A file
already in the library is not imported again: if it had no collection it moves into this one, if it
is in another, the import says so. Inbox subfolders named after a collection
(`inbox/uap-books/…`) import into it; other subfolder names become tags. Research reports and the web
sources they pull in go to the `Research` collection.

**Books.** PDFs keep their printed page numbers (`xii`, `45`) when the file has them, so citations
read "J. Allen Hynek, The Hynek UFO Report (1977), p. 45". ISBNs (checksum-validated) and the
copyright year are read from the front matter; the copyright year replaces the file date, which for
a scan is the scan date. EPUBs add publisher, language, subjects, ISBN and calibre series. In a
books collection each import is looked up in Open Library (free, no key) and only fills empty
fields; differences are reported, never applied, unless you `enrich --overwrite`. The graph for
books is built from your highlights and notes, not whole books.

**HTML books** (an index page linking a page per chapter, as on sacred-texts.com and in the
Internet Sacred Text Archive offline edition):

```bash
dixie books ~/ista/eso --section --collection "Sacred Texts"      # every book under a section folder
dixie books ~/ista/eso/kyb --collection "Sacred Texts"            # one book
dixie books https://example.org/texts/book/index.htm -c "Texts"   # a site that allows it
```

Each book becomes one document with a page per chapter. Over HTTP it obeys robots.txt and its
crawl delay, waits `--delay` seconds between pages (default 1.5), caches pages so a re-run fetches
nothing twice, and stops when the site refuses. sacred-texts.com is behind Cloudflare and refuses
this machine (HTTP 403), so use the offline edition or pages saved from your browser.

**Export** (`x`, `/collection <name> export`): `catalog.csv` (one row per document with file, hash,
ISBN), `marks.md` (highlights and notes with citations) and `graph.json` (entities and relations
with their evidence) under `<workspace>/exports/<slug>-<time>/`.

**Delete** asks whether to keep the documents (they lose their collection) or delete them with
their pages, highlights and graph evidence.

Existing libraries upgrade on start: documents imported with `--collection` before collections
existed move into real collections and lose the duplicate tag; research reports and their sources
move into `Research`.

## Document drops and research reports

### Importing a drop

A records release mixes scanned PDFs, photos, video, audio and Office files. Dixie reads each kind
into pages that search, the reader, highlights, citations and the graph all use:

| file | what happens | page labels |
|---|---|---|
| PDF | text layer; pages with almost no text are OCR'd locally (RapidOCR on the CPU, about 4 s a page) | `12` |
| image (jpg, png, tif, gif, webp, bmp) | the `vision` model (Qwen3-VL) transcribes all text and describes the image; EXIF date, camera and GPS are kept | `image` |
| video (mp4, mov, webm, mkv, avi, …) | speech transcribed with Whisper (30 s at a time, silence skipped); up to 24 keyframes described by the vision model, on-screen text and readouts included; keyframes saved under `<workspace>/media/` | `00:01:00-00:02:00` |
| audio (mp3, wav, m4a, ogg, flac, …) | transcribed | time windows |
| Word, PowerPoint, Excel | paragraphs and tables, slides with notes, sheets | `part 2`, `slide 3`, `sheet cases` |
| EPUB, text, Markdown, HTML, CSV, JSON | as before | |

Old `.doc`, `.xls` and `.ppt` files are listed as unsupported; save them in the new format.
ffmpeg comes bundled (imageio-ffmpeg), so nothing needs installing system-wide.

Every file is hashed: the same content is never imported twice, so an interrupted import can be
run again and carries on. Each run writes a log to `<workspace>/imports/<collection>-<time>.jsonl`.
The collection name and the subfolder names become tags.

For a big drop, run it headless in tmux or with nohup, so it survives closing the SSH session:

```bash
dixie fetch https://www.aaro.mil/UAP-Cases/Official-UAP-Imagery/ --collection "AARO imagery" --dry-run
dixie fetch https://www.aaro.mil/UAP-Cases/Official-UAP-Imagery/ --collection "AARO imagery" --import --graph
dixie import ~/dixie-workspace/inbox/uap-2026 --collection "UAP release 2026" --graph
dixie -p esoteric import ~/scans --ocr hosted        # another profile; OCR with the vision model instead
```

`fetch` reads the release page, keeps links to documents and media (also on other hosts, such as
a CloudFront media server), skips site logos and scripts, and downloads with a size cap
(`--max-mb`, default 2048). `--follow REGEX` also reads matching listing pages, for paginated
releases. URLs that serve a file rather than a page (a PDF link, say) are downloaded and read
the same way wherever you import a URL.

From inside the app: `/import <folder> --collection NAME --graph`, `/import stop`, `/fetch <url>
--import`, a folder typed into the Library import box, the inbox (`u`) or the upload page. Agents
have `import_folder` and `fetch_files` (both ask first).

For big drops, import the text first and build the graph afterwards, several documents at a time:

```bash
dixie import ~/drop -c "PURSUE releases"                 # text, pages and search: fast
dixie graph -c "PURSUE releases" --concurrency 5          # then the graph; resumable, finished docs skipped
```

ZIP bundles are unpacked (by `fetch`, or `dixie import bundle.zip`) into a folder named after the
archive; paths that would escape it are refused and macOS junk is skipped. `fetch --match REGEX`
downloads only the links you want, e.g. some releases from a page that lists many.

Options: `--graph` extracts entities and relations from up to `--graph-pages` pages per document
(default 40) with the `small` model. `--ocr local|hosted|off`. `--no-vision`, `--no-transcribe`,
`--max-frames N`.

Cost and time, measured on this machine: a 34-second video took about 40 s (transcript plus 17
described frames, about 8k vision tokens). A 9-file mixed drop with graph extraction took under 3
minutes. Local OCR is free; Whisper and the vision model are billed by your Hugging Face account.

### Research reports

`/research <topic>` (or `dixie research "<topic>"`, or ask an agent to use `deep_research`) runs:

1. **Plan:** the `big` model writes research questions and web queries.
2. **Gather:** library passages and web results. Web pages and PDFs it picks are imported into the
   library under `#research-<topic>`, preferring government, academic and established sources and
   skipping social media and video sites.
3. **Read:** the `small` model takes claims with verbatim quotes from each source. Each quote is
   found in the stored text or dropped, and saved as a highlight tagged with its question (`q1`, …).
4. **Write:** the `big` model writes the report from those notes only, citing `[n]` and marking
   `[FACT]`, `[INFERRED]` or `[HYPOTHESIS] (basis: …)`, with sections for disagreements, a
   timeline and gaps.
5. **Verify:** the cited sentences are checked against their pages; the verdicts and the weak
   citations are appended.
6. **Keep:** the report is saved to `<workspace>/reports/` and to the library (kind `report`), a
   board card moves to Review, and the graph is built from the highlights, so entities point at
   the primary sources.

| flag | |
|---|---|
| `--depth quick\|standard\|deep` | 3 questions and 6 sources, 5 and 12 (default), or 7 and 20 plus a second round that searches for the gaps the first draft names |
| `--library-only` | no web. With `#tag` (or `--tag`), research one collection, e.g. `/research "what the release says about Nimitz" --library-only #uap-release-2026` |
| `--no-graph` | skip graph extraction |

A quick report took 3 to 5 minutes and about 50k tokens. Reports say plainly what their sources do
not cover; read the Gaps section before relying on one.

## Models

Anything LiteLLM accepts works as a model string: `huggingface/<org>/<repo>`,
`claude-fable-5-1`, `gpt-4o`, `gemini/…`, `ollama/…`, `openai/<id>` with an `api_base`, and so on.
The default is `huggingface/zai-org/GLM-5.3`.

**Aliases** give models short names. Agents, `ask_model`, `decide` and `/ask` all accept them.

| alias | model | purpose |
|---|---|---|
| `big` | `huggingface/zai-org/GLM-5.3` | hard reasoning and synthesis |
| `small` | `huggingface/zai-org/GLM-5.3-Flash` | cheap, fast offloading |
| `decider` | `huggingface/novita/meta-llama/Llama-3.1-8B-Instruct` | hosted logprob fallback for `decide` |
| `jev` | `openai/minicpm5-2b` @ `env:JEV_API_BASE` | decisions on the local CPU model |
| `local` | `openai/minicpm5-2b` @ `env:JEV_API_BASE` | free, offline, slow small tasks |
| `phi` | `openai/phi-4-mini` @ `env:PHI_API_BASE`, JSON tool mode | the `admin` agent |

```
/aliases
/alias fast groq/llama-3.3-70b-versatile :: quick drafts
/alias lab openai/qwen3-8b http://10.0.0.20:1234/v1 --json :: LM Studio box
/ask small summarise this in one line: …
/model big                           set and save the default model
```

**Local models.** `docker-compose.yml` runs two llama.cpp servers on CPU, both bound to localhost.

| service | port | model | notes |
|---|---|---|---|
| `decider` | 8081 | MiniCPM5-2B Q4_K_M | OpenJev's default model. A decision takes about 5 to 10 seconds. |
| `phi` | 8082 | Phi-4-mini-instruct Q4_K_M | An admin answer takes about a minute on a 4-core CPU. |

**JSON tool mode.** Small local models often cannot call tools natively. An alias with
`tool_mode = json`, set with `--json` in `/alias`, makes each step a single JSON action that
llama.cpp constrains to a schema. Each tool's own parameters are part of that schema, so the
model cannot invent arguments.

**Moving decisions to LM Studio.** Load a model in LM Studio, enable serving on the local network,
then change one line and one alias:

```bash
# .env
JEV_API_BASE=http://<lmstudio-host>:1234/v1
```

```
/alias jev openai/<model-id-shown-in-lmstudio> env:JEV_API_BASE
```

The real `autotrust/JEV-9B` has no GGUF release. `~/jev-build/build_jev_gguf.sh` downloads it and
builds Q4_K_M and IQ4_XS GGUFs, about 5 GB, for a 6 GB card. It has not been run.

**Embeddings** are set with `DIXIE_EMBEDDING_MODEL` and `DIXIE_EMBEDDING_DIM`. HuggingFace
embedding models are called through `huggingface_hub` directly, because LiteLLM's HuggingFace
embedding route is broken. pgvector's HNSW index supports at most 2000 dimensions. An empty chunks
table is rebuilt automatically when the dimension changes. A full one stops startup with
instructions.

**Local models.** `DIXIE_EMBEDDING_MODEL=fastembed/BAAI/bge-m3` and the rerankers run in llama.cpp's
`llama-server`, which the Go server starts on demand on a free 127.0.0.1 port and stops after ten idle
minutes (`internal/localmodels`). Build it with `scripts/build_llama.sh` and fetch the models with
`dixie models fetch` (`dixie models status` checks them); the vectors match the stored ones, so a library
embedded by the worker or the Hugging Face API needs no re-embedding. `import --ocr local` runs Tesseract
(`scripts/build_tesseract.sh`). `DIXIE_MODELS_BACKEND=worker` sends all three back to the Python worker.

**Usage and cost.** Every model call is recorded: chat steps, task runs, delegations, `ask_model`,
`decide`, `/ask` and embeddings. Each record holds the agent, model, input, output and reasoning
tokens, latency and success. Embedding token counts are estimates, marked `~`. Providers report
tokens but often not prices, so cost appears once you price an alias:

```
/price big 0.6 2.2          USD per 1M input tokens, per 1M output tokens
```

In the Usage tab, `1`, `7`, `3` and `a` switch between today, 7 days, 30 days and all time.
`r` refreshes, and the tab also refreshes every five seconds while it is open.

## API keys and integrations

**API keys** are stored in `~/.config/dixie/secrets.env` with mode 600, never in Postgres or chat
history. They are loaded into the environment at startup, and values in `.env` take precedence.

```
/key BRIGHTDATA_API_KEY          opens a masked prompt
/keys                            names with masked values
/key BRIGHTDATA_API_KEY delete
```

Pasting a key straight after `/key NAME` is refused, so it never sits in the chat input.

**Integrations** let agents use any HTTP API without code. An integration has:

- a name and a description, which agents read
- a base URL
- an auth header and template, for example `Authorization` and `Bearer {secret}`
- the name of the key in the secrets file
- an approval policy: `always`, `writes` (non-GET only) or `never`
- markdown docs, filed in the knowledge base tagged `#integration`

Agents call `list_integrations`, read the docs with `read_integration_docs`, then use `call_api`.
`call_api` adds the auth header itself, refuses any path that leaves the base URL, and replaces
the key with `[redacted]` if a response echoes it.

**Bright Data** ships as a template:

```
/integrate brightdata        installs it, files its docs, then prompts for BRIGHTDATA_API_KEY
```

Then give an agent your Web Unlocker zone name. Every Bright Data call asks first, because each
one is billed. Requests go to `POST /request` with `zone`, `url` and `format`.

**Semantic Scholar** ships as a template too, and is installed in the main instance:

```
/integrate semanticscholar   papers, authors, citations, references, open-access PDFs, recommendations
```

It works without a key, but then requests share a public pool and often get HTTP 429. A free key
(https://www.semanticscholar.org/product/api#api-key-form) set with `/key SEMANTIC_SCHOLAR_API_KEY`
is sent as `x-api-key`. Calls are free reads, so they never ask for approval. The docs it files tell
agents to search, follow citations and references, cite by DOI, and import open-access PDFs.
A template marks an optional key with `key_optional = true`; the Tools tab then shows the key as
"optional" instead of "missing".

**Your own integrations.** Press `n` in the Tools tab and fill the form, optionally starting from
a template. Or add a template file in `~/.config/dixie/integrations/`:

```toml
# ~/.config/dixie/integrations/virustotal.toml
name = "virustotal"
description = "VirusTotal v3: reputation for files, URLs, domains and IPs"
base_url = "https://www.virustotal.com/api/v3"
auth_header = "x-apikey"
auth_template = "{secret}"
secret_name = "VIRUSTOTAL_API_KEY"
approval = "writes"
docs = "virustotal.md"                 # markdown next to this file
```

Some APIs, such as Shodan, take the key as a query parameter instead of a header. For those, write
a plugin tool.

## MCP servers

Any MCP server can add tools: local ones over stdio, and remote ones over streamable HTTP or SSE,
with OAuth where the server requires it.

```
/mcp add files npx -y @modelcontextprotocol/server-filesystem /data
/mcp add notion https://mcp.notion.com/mcp --oauth
/mcp grant notion                  give the current agent every notion tool
/mcp                               list servers, status and tool counts
```

The Tools tab has the same controls: `n` add, `e` edit, `c` reconnect, `l` log in again, `x`
enable or disable, `g` grant a server's tools to the current agent, `d` remove.

**Configuration** lives in `~/.config/dixie/mcp.json`, shared by every profile, in the common
`mcpServers` format, so configs from other MCP clients can be pasted in:

```json
{"mcpServers": {
  "files":  {"command": "npx", "args": ["-y", "@modelcontextprotocol/server-filesystem", "/data"]},
  "notion": {"url": "https://mcp.notion.com/mcp", "auth": "oauth"},
  "intel":  {"url": "https://intel.example/mcp", "headers": {"Authorization": "Bearer ${INTEL_KEY}"},
             "approval": "ask"}
}}
```

`${NAME}` in headers and env is filled from your API keys. Other keys are `transport` (`http` or
`sse`), `env`, `cwd`, `scope`, `approval` (`auto`, `ask` or `never`), `enabled` and
`callback_port`.

**Tools** appear as `mcp__<server>__<tool>`. Grant single tools in the Tools tab, or a whole server
with `mcp:<server>` in an agent's tool list, which also covers tools the server adds later. With
`approval: auto`, a tool runs freely only if the server marks it read-only.

**OAuth.** Dixie discovers the server's authorization server, registers itself as a client and runs
the code flow with PKCE. When a login is needed, a dialog shows the authorization URL. `c` copies
it to your clipboard through your terminal, and it opens in a browser automatically on a desktop
session. After you sign in, the browser is sent to `http://localhost:33418/callback`.

- **Locally, or with the port forwarded** (`ssh -L 33418:localhost:33418 server`), Dixie catches
  the redirect and the dialog closes by itself.
- **Over plain SSH,** the browser shows a page that fails to load. Copy the full address from the
  address bar and paste it into the dialog.

Tokens and the client registration are kept in `~/.config/dixie/mcp_auth/<server>.json`, mode
600, and refreshed automatically, so later starts need no login. `/mcp login <name>` forces a fresh
login and `/mcp logout <name>` forgets it. Logs from stdio servers go to
`~/.config/dixie/mcp-<name>.log`.

## Reply suggestions

After each answer, up to three likely next messages appear under the chat input. Press `alt+1`
to `alt+3` to send one, or `tab` to put one in the input and edit it (`tab` again cycles).

- **Offers** come from the answer itself. "If you want, I can pull X, or trace Y" becomes "Pull X"
  and "Trace Y". This is a pattern match, with no model call.
- **Follow-ups** are written by GLM-5.3-Flash through the fast baseten provider: two or three
  specific next questions in your voice. Change the model with `/suggest model <alias>`.
- **Ranking** is done by `jev`, the local decision model, which scores how likely you are to send
  each one next (option-letter probabilities, as the `decide` tool does). If jev is down, the
  suggestions appear unranked.

Suggestions start after the answer is shown, so they never delay it. If the generator fails, the
offers still appear. Turn them off with `/suggest off`, or for a whole profile with
`suggestions = false`.

## Profiles

A profile is a reskinned, isolated instance running on the same code. Each profile has its own:

- title, subtitle, welcome text, input placeholder and console name
- Textual theme and an optional `theme.tcss`
- Postgres database, holding its agents, board, conversation, knowledge base and settings
- workspace folder
- agents and model aliases
- plugins

API keys and plugins in `~/.config/dixie/` are shared by every profile.

```bash
cp -r profiles/esoteric ~/.config/dixie/profiles/alchemy   # then set database = "dixie_alchemy" in its profile.toml
bin/dixie-go -p alchemy serve
```

Profiles are found in `~/.config/dixie/profiles/<name>/` first, then in `profiles/<name>/` in this
repo. A profile's database is created on first launch.

**INVISIBLE COLLEGE, the UAP research profile.** Run it with `dixie -p invisible-college serve`; its commands
run as jobs, e.g. `dixie -p invisible-college job sightings --stats decade`.
It uses the database `dixie` and the workspace `~/dixie-workspace`, which hold
the PURSUE releases, AARO imagery, the UFO book shelf, the graph and the sightings table. Dixie itself
is the OSINT workbench, on `dixie_osint` and `~/dixie-osint-workspace` (set in `.env`). Its tabs come in research order: F2 Library, F3 Sightings, F4 Graph, F5 Usage and F6
Models. Tools, Agents and Board are hidden, but F7 to F9 still open them.

| agent | role |
|---|---|
| **curator** | Lead. Provenance first; grades each claim by evidence tier (primary record, first-hand testimony, investigation, secondary, lore); gives prosaic explanations their full weight; says "the record doesn't show" when it doesn't. |
| **archivist** | Documents as artefacts: agency, author, dates, markings, FOIA exemptions, serials, redactions, missing pages; traces a claim back to its earliest document. |
| **statistician** | The sightings table and graph: counts, rates and distributions, always with the denominator and the table's blind spots. |
| **skeptic** | The strongest honest prosaic case (balloons, Starlink, planets, birds, sensor artefacts, parallax, hoax), tested against the record. |
| **copyist** | Cheap summaries and excerpts on `small`. |

**SCRIPTORIUM, the esoteric profile.** It is built for esotericism, mysticism and comparative
religion. It uses the gruvbox theme, the `dixie_esoteric` database and
`~/dixie-workspace/esoteric`.

| agent | role |
|---|---|
| **scribe** | Orchestrator and librarian. Keeps primary sources, scholarship and practitioner interpretation apart, cites the library and keeps tags consistent. |
| **philologist** | Original scripts, transliteration, literal gloss, translation comparison, gematria. |
| **historian** | Lineages, manuscripts, editions and dates, separated from foundation legends. |
| **symbolist** | Correspondences and iconography, naming which system each attribution belongs to. |
| **mystagogue** | Contemplative practices as their traditions teach them, with sources and cautions. |
| **copyist** | Cheap summaries and excerpts on `small`. |

Its `gematria` plugin computes Hebrew gematria (standard, gadol and katan), Greek isopsephy, and
English ordinal and reduction values with a letter-by-letter breakdown. For example, Ἀβρασάξ is 365.

**The profile file**, abridged:

```toml
default_agent = "scribe"
plugins = ["plugins"]

[app]
title = "SCRIPTORIUM"
subtitle = "esoteric & mystical studies"
console_title = "reading room"
welcome = "The lamps are lit and the stacks are open. What are we reading tonight?"
placeholder = "Ask the scriptorium."
theme = "gruvbox"          # nord, dracula, rose-pine, tokyo-night, catppuccin-mocha, solarized-dark, …

[storage]
database = "dixie_esoteric"
workspace = "~/dixie-workspace/esoteric"

[models]
default = "huggingface/zai-org/GLM-5.3"

[[agents]]
name = "scribe"
temperature = 0.6
tools = ["read_only", "kb_write", "board", "web_search", "delegate", "gematria"]
system_prompt = """…"""

[[aliases]]                # optional extra aliases for this profile
alias = "lab"
model = "openai/qwen3-8b"
api_base = "http://10.0.0.20:1234/v1"
```

More `[app]` keys:

```toml
tabs = ["knowledge", "sightings", "graph"]   # these first, then the rest; F2–F9 follow this order
hide_tabs = ["board", "agents"]              # not shown, but their F-keys still open them
conversation = "college"                     # own chat and current agent when sharing a database
suggestions = true                           # ranked reply suggestions under the input
```

Tab ids are `knowledge` (Library), `sightings`, `graph`, `usage`, `models`, `tools`, `agents` and `board`.

Tools can be named individually or with presets: `read_only`, `kb_write`, `board`, `recon`,
`models`, `integrations`, `verify`, `graph`, `graph_admin`, `analysis`, `archives`, `osint` and `jobs`. Each of a
profile's agents is added once, on its first launch or when the profile first opens a database
that already has other agents. After that, manage them in the Agents tab; deleted agents stay deleted.

## Extending Dixie

**New tools.** Put a Python file in `~/.config/dixie/plugins/` to make it available to every
instance, or in a profile's `plugins/` folder for that profile only. Decorate an async function
with `@tool`. It is loaded at startup, appears in the Tools tab with its source, and is granted to
agents there or in a profile's agent list.

```python
# ~/.config/dixie/plugins/crtsh.py
import httpx

from dixie.tools import ToolContext, ToolError, tool, truncate


@tool("crtsh", "Certificate-transparency subdomains for a domain via crt.sh.",
      {"domain": {"type": "string"}}, ["domain"], summary_keys=("domain",))
async def crtsh(ctx: ToolContext, domain: str) -> str:
    async with httpx.AsyncClient(timeout=60) as client:   # crt.sh is often slow
        r = await client.get("https://crt.sh/", params={"q": f"%.{domain}", "output": "json"})
    if r.status_code != 200:
        raise ToolError(f"crt.sh returned HTTP {r.status_code}")
    names = sorted({n for row in r.json() for n in row["name_value"].split("\n")})
    return truncate("\n".join(names))
```

- Return a string for the model. Raise `ToolError` for expected failures, and the model sees the
  message.
- Pass `approval=True` for anything that changes state, costs money or touches third parties.
- `ctx` gives you `repo` (database), `rag` (knowledge base), `workspace`, `agent` and `scope`.
- `profiles/esoteric/plugins/gematria.py` is a complete example.

**HTTP APIs** need no code. Register them as integrations.

**Python libraries.** Run `.venv/bin/pip install <library>`. It becomes available to plugins and
to `run_python`. pandas and matplotlib are already installed for the analyst.

**Models.** Add aliases with `/alias`, local or remote. Use `--json` for small models without
native tool calling.

**Charts.** The analyst already writes matplotlib PNGs into the workspace. Showing images inside
the terminal is not built. It would need an image widget, and only some terminals support one.

**A web view.** The graph, library and annotations are plain Postgres tables, so a web front end
can sit on the same data later, with a drawn, interactive graph.

## Configuration reference

Settings come from the environment. They are read from `~/.config/dixie/.env`, then `./.env`,
with the latter winning, and API keys come from `~/.config/dixie/secrets.env`.

| variable | default | meaning |
|---|---|---|
| `DATABASE_URL` | `postgresql://dixie:dixie@127.0.0.1:5433/dixie` | Postgres for the stock instance. Profiles use other databases on the same server. |
| `DIXIE_DEFAULT_MODEL` | `huggingface/zai-org/GLM-5.3` | default chat model, which `/model` overrides per database |
| `DIXIE_EMBEDDING_MODEL` | `huggingface/BAAI/bge-m3` | embedding model |
| `DIXIE_EMBEDDING_DIM` | `1024` | must match the embedding model |
| `DIXIE_WORKSPACE` | `~/dixie-workspace` | root for file, shell and Python tools |
| `DIXIE_TOOL_APPROVAL` | `ask` | `ask` or `auto` on first boot, after which `/approve` takes over |
| `DIXIE_MAX_TOOL_STEPS` | `12` | tool-call budget per agent turn |
| `DIXIE_RAG_TOP_K` | `5` | chunks retrieved per turn |
| `DIXIE_CHUNK_SIZE` / `DIXIE_CHUNK_OVERLAP` | `1200` / `150` | chunking, in characters |
| `JEV_API_BASE` | `http://127.0.0.1:8081/v1` | endpoint for the `jev` and `local` aliases |
| `JEV_API_KEY` | unset | key for that endpoint, if needed |
| `PHI_API_BASE` | `http://127.0.0.1:8082/v1` | endpoint for the `phi` alias |
| `DIXIE_ASR_MODEL` | `openai/whisper-large-v3` | speech-to-text model on the HF router |
| `DIXIE_MODELS_BACKEND` | `local` | `local`: `fastembed/` embeddings, reranking and `--ocr local` run without Python (llama.cpp's `llama-server`, Tesseract); `worker`: the Python worker's `/embed`, `/rerank`, `/ocr` (kept for one release) |
| `DIXIE_LLAMA_SERVER`, `DIXIE_GGUF_DIR` | `~/.local/share/dixie/bin/llama-server`, `~/.cache/dixie/gguf` | the binary (`scripts/build_llama.sh`) and the GGUF models (`dixie models fetch`) |
| `DIXIE_MODEL_IDLE`, `DIXIE_LOCAL_THREADS` | `600`, half the CPUs | seconds before an unused model server stops; its threads |
| `DIXIE_TESSERACT`, `DIXIE_TESSDATA`, `DIXIE_OCR_LANG` | `~/.local/share/dixie/bin/tesseract`, `~/.cache/dixie/tessdata`, `eng` | local OCR (`scripts/build_tesseract.sh`) |
| `DIXIE_CONTACT` | unset | email address or URL sent to Wikidata, which requires it, for `enrich_entity` |
| `DIXIE_COLORS` | `auto` | colour depth: `auto`, `truecolor`, `256` or `16`, the same as `--colors` |
| `DIXIE_SOURCECHECK_BRIGHTDATA` | `0` | let source checks fetch blocked pages through Bright Data (paid) |
| `BRIGHTDATA_ZONE` | unset | your Web Unlocker zone, for that route |
| `HF_TOKEN`, `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `GROQ_API_KEY`, `MISTRAL_API_KEY`, `OLLAMA_API_BASE` | unset | provider credentials, read by LiteLLM |

**Files and folders.**

| path | contents |
|---|---|
| `~/.config/dixie/secrets.env` | API keys, mode 600 |
| `~/.config/dixie/plugins/` | plugins loaded by every instance |
| `~/.config/dixie/profiles/` | your profiles |
| `~/.config/dixie/integrations/` | your integration templates |
| `~/.config/dixie/mcp.json` · `mcp_auth/` | MCP servers · their OAuth tokens, mode 600 |
| `<workspace>/inbox/` · `<workspace>/library/` | files waiting to be imported · files already imported |
| `~/dixie-workspace/` | agent workspace, with one subfolder per profile |
| `./models/` | GGUF files for the local llama.cpp services |

## Slash commands

| command | effect |
|---|---|
| `/help` | command and key reference |
| `/agent <name>` · `/agents` | switch the chat agent · list agents |
| `/model <alias or model>` | set and save the default model |
| `/aliases` | list model aliases |
| `/alias <name> <model> [api_base or env:VAR] [--json] [:: description]` | add or change an alias |
| `/ask <alias> <prompt>` | one-shot prompt to another model, without tools |
| `/price <alias> <in> <out>` | USD per 1M tokens for an alias, for cost estimates |
| `/tools` | the current agent's tools, workspace and approval mode |
| `/approve ask` · `/approve auto` | approval prompts on or off |
| `/scope <targets…>` · `/scope` · `/scope clear` | set, show or clear the engagement scope |
| `/rag on` · `/rag off` | retrieval for chat |
| `/task <title> [:: description]` | add a task to Backlog for the current agent |
| `/ingest <path or URL …> [#tag …]` | import into the library (quoted or dragged-in paths work) |
| `/collections` · `/collection <name> [verb]` · `/collection new <name> --kind books` | list, inspect and manage collections |
| `/use <collection …>` · `/use all` | limit retrieval, agents and research to collections |
| `/import <folder> [--collection NAME] [--graph] [#tag]` · `/import stop` | bulk import a drop (OCR, vision, transcription, Office) |
| `/books <index URL or folder> [--section] [--collection NAME]` | HTML books, one document per book |
| `/fetch <release page> [--collection NAME] [--import] [--graph]` | download the files a page links to |
| `/sightings -c <collection>` · `/sightings --stats <field>` · `/sightings --export FILE.csv` | the sightings table |
| `/graph-clean [--apply]` | delete junk graph entities, merge duplicates |
| `/research <topic> [--depth …] [--library-only] [#tag]` | cited research report |
| `/upload` · `/upload lan` · `/upload stop` | browser upload page on localhost or the LAN · stop it |
| `/inbox` · `/inbox import` | files waiting in the inbox · import them, with subfolders as tags |
| `/read <doc id or title> [page]` | open a document in the reader |
| `/check` · `/check <url>` · `/autocheck on\|off` | check the last reply's citations · check a page · automatic checks |
| `/search <query> [#tag …]` | show what retrieval returns |
| `/docs [#tag]` · `/tags` | list documents · list tags |
| `/keys` · `/key NAME` · `/key NAME delete` | list, set or delete API keys |
| `/integrations` · `/integrate <template>` | list integrations · install one from a template |
| `/mcp` · `/mcp add <name> <url or command> [--oauth]` | list MCP servers · add one |
| `/mcp connect\|login\|logout\|remove\|tools <name>` · `/mcp grant <name> [agent]` | manage a server · give an agent its tools |
| `/clear` | wipe this conversation |

## Keyboard

| where | key | action |
|---|---|---|
| anywhere | `F1` to `F10` | Chat, Board, Agents, Models, Library, Tools, Usage, Graph, Sightings, News (a profile can reorder them; the footer shows its keys) |
| News | see [the news keys](#news-rss-reader) | |
| Chat | `1`–`3` + `enter`, a click, or `alt+1`–`alt+3` · `tab` · `ctrl+t` | send a suggested reply · put the next suggestion in the input to edit · show or hide the activity panel |
| anywhere | `ctrl+q` · `ctrl+p` | quit · command palette |
| Board | `n` `e` `d` `r` | new, edit, delete, run task with its agent |
| Board | `←` `→` · `[` `]` or `shift+←` `shift+→` · `enter` | change column · move the task · open details |
| Task details | `r` `e` `d` | run, edit, mark done |
| Agents | `n` `e` `d` · `s` or `enter` | new, edit, delete · chat with this agent |
| Agent form | `space` | toggle a tool in the list |
| Models | `ctrl+s` · `enter` on an alias or HF result | set the typed model as default · copy it into the box |
| Library | `enter` or `o` · `i` · `u` · `U` | read · import with the file picker · import the inbox · upload page on/off |
| Library | `n` · `e` · `m` · `b` · `s` | new collection · edit collection or catalogue · move document · look up book · sort |
| Library (collections) | `space` · `d` · `R` · `g` · `x` | use for search · delete · retry failed · build graph · export |
| Library (documents) | `t` `r` `d` · `a` | edit tags, rename, delete document · list marks |
| Reader | see [the reader keys](#library-reader-and-annotations) | |
| Graph | see [the graph keys](#research-graph) | |
| Tools | `space` `a` `x` | grant or revoke for the current agent, cycle approval, on or off |
| Tools, integrations | `n` `e` `k` `d` | new, edit, set key, delete |
| Tools, MCP servers | `n` `e` `c` `l` `x` `g` `d` | add, edit, reconnect, log in again, enable or disable, grant to agent, remove |
| Usage | `1` `7` `3` `a` · `r` | today, 7 days, 30 days, all time · refresh |
| Approval modal | `y` `n` `a` | allow, deny, allow everything from now on |

## Architecture

```
dixie/
cmd/dixie/         the Go binary: serve (web UI, scheduler, Go jobs), migrate, job
internal/          Go packages: web (every page and route), agent (agent loop, tool bridge), llm, rag, jobs, news
webassets/         page templates, CSS and scripts the Go server embeds
dixie/
  __main__.py      `python -m dixie <command>`: the headless commands (cli.py) in the foreground
  cli.py           the headless commands, run as jobs of kind cli by jobs_runner.py
  worker_api.py    the worker: embeddings, reranking, PDF pages, family neighbours, the tool bridge
  tool_bridge.py   the tool catalog and tool calls the Go agent loop uses (through the worker)
  jobs_runner.py   runs queued Python jobs (feeds, news scoring, imports and other commands)
  profile.py       profile loading, plugin loader, per-profile database creation
  config.py        settings and .env / secrets loading
  db.py            asyncpg pool, schema (pgvector), embedding-dimension check
  repo.py          data access, seeding and versioned upgrades
  models.py        dataclasses: Agent, Task, Document, Chunk, ModelAlias, Integration, …
  llm.py           LiteLLM calls, ModelRef and alias resolution, embeddings, endpoint mapping
  agent_loop.py    stream, tool calls, results, repeat; native or JSON tool mode
  tools.py         tool registry, built-in tools, overrides, presets, per-agent defaults
  runner.py        prompt assembly, scope injection, kanban task execution
  rag.py           page-anchored ingestion, tag-aware search, context formatting
  sources.py       PDF, EPUB, web article and text readers with metadata
  graph.py         entities, relations, evidence: store, paths, mentions, timeline
  graph_tools.py   graph tools for agents, extraction, Wikidata enrichment
  sourcecheck/     vendored source-check library (see VENDORED.md)
  sourcecheck_host.py  Dixie's host for it, citation extraction, rendering
  mcp_client.py    MCP servers: transports, OAuth, token storage, tool registration
  integrations.py  integration templates and installation
  secrets.py       the 0600 key store
  usage.py         token, latency and cost records for every model call
  hf.py            HuggingFace Hub search
profiles/esoteric/ SCRIPTORIUM profile, theme and gematria plugin
integrations/      shipped integration templates (Bright Data)
tests/             offline tool and loop tests, plus app tests on throwaway databases
```

**Data.** All of these tables live in Postgres: agents, tasks, conversations, messages, documents,
pages, chunks and annotations (both with `vector(N)` and an HNSW index), entities, relations,
evidence, model aliases, integrations, tool settings, LLM usage records, the source-check tables and
a key-value settings table. Schema changes are additive, and `settings.seed_version` drives one-time
upgrades. Upgrades add newly introduced default tools to existing agents but never re-create
agents you deleted.

**Requests.** A chat turn or task run builds the system prompt from the agent's prompt, its tool
list, the workspace, the scope rules if it has active tools, and retrieved chunks. The agent loop
then streams through LiteLLM. HuggingFace logprobs for `decide` go to `router.huggingface.co`
directly, because LiteLLM drops them.

## Development

```bash
.venv/bin/python -m pytest -q
```

The tests need the docker Postgres. App tests create and drop a throwaway database each, so they
never touch real data. They cover:

- the chunker
- the agent loop with a scripted fake model
- workspace and secret-file guards, approvals and tool overrides
- knowledge-base CRUD
- secrets file permissions and masking
- `call_api` auth, base-URL lock, redaction and approval
- headless UI navigation and slash commands
- PDF and EPUB import, the reader, highlights, tagged notes and passages sent to chat
- the graph store, its tools, extraction with a scripted model and the Graph tab
- source checks on stored pages, the citation extractor and the append-only tables, plus the
  vendored library's own tests
- MCP over stdio and HTTP, and OAuth end to end through the login dialog against a local OAuth server

## Troubleshooting

| symptom | cause and fix |
|---|---|
| `No module named 'mcp'` on any tool call | LiteLLM imports `mcp` whenever tools are passed. Run `.venv/bin/pip install mcp`. |
| `model alias 'jev' needs JEV_API_BASE` | Set it in `.env`, or start the service with `docker-compose up -d decider`. |
| `decide` falls back to `decider` | The local decider is down. It recovers once `docker-compose up -d decider` finishes. |
| HTTP 402 "pay-as-you-go is not enabled" from HuggingFace | That provider isn't enabled on your HF account. Pin another one: `huggingface/novita/<org>/<repo>`. |
| GLM-Flash returns nothing in `decide` | It reasons before answering, so a one-token answer comes back empty. `decide` falls back on its own. |
| `chunks.embedding is vector(X) but DIXIE_EMBEDDING_DIM=Y` | You changed embedding models. Delete the documents, or drop the chunks table, and re-ingest. |
| `KeyError: 'ContainerConfig'` from docker-compose | A docker-compose v1 bug. Run `docker-compose stop X && docker-compose rm -f X && docker-compose up -d X`. |
| Colours look washed out, grey on black or grey on grey, often over SSH | The session advertised 16 colours (`TERM=xterm` without `COLORTERM`). Dixie now picks truecolor by default. If your terminal really is limited, use `--colors 256` or `--colors 16`. Restart instances started before this fix. |
| `enrich_entity` says Wikidata needs contact details | Set `DIXIE_CONTACT=<email or URL>` in `.env` and restart. |
| An MCP server shows `error` | `/mcp` shows the message. For stdio servers see `~/.config/dixie/mcp-<name>.log`. `c` in the Tools tab reconnects. |
| An import fails with "not on this machine" | You dragged a file from your laptop into an SSH terminal. Use `/upload`, or scp it into the inbox. |
| The Usage tab shows few or no calls | Usage is per instance and starts counting from the first call after it was added. Imports show as `embed`; chats as `chat`. Failed calls show as errors. |
| An integration's key shows "missing" | The key was never saved. Select the integration in the Tools tab and press `k`, or `/key NAME` in chat. Keys live in `~/.config/dixie/secrets.env`. |
| The OAuth dialog never closes by itself over SSH | Expected without port forwarding. Paste the address the browser landed on. |
| Machine gets slow | The local models use about 3.5 GB of RAM. Stop the ones you don't need, for example `docker-compose stop phi`. |
