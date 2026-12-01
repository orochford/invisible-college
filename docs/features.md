# Invisible College: features

A research workbench that runs on your own computer, for Windows and macOS. It builds a library of documents,
reports and news, and answers questions from that library with citations.

## Your library

- **Imports almost anything:** PDF (scans are read with OCR), EPUB, Word, Excel, PowerPoint, images, text,
  Markdown, CSV, JSON and HTML, up to 200 MB a file.
- **Audio and video:** transcribed to searchable text, on your computer.
- **Import from a link:** paste a web address to save the page or file.
- **Whole folders and batches:** the **Drop desk** agent sorts and imports a batch of files or links.
- **Collections** group documents by source. The same file is never imported twice.
- **Reader:** the text beside the original page, with highlights, notes and the sightings found on each page.
- **Research notes:** one page lists everything you wrote or added (reader highlights and notes, saved notes,
  dossier notes, sightings entered by hand, and what you filed in dossiers), newest first. Filter by kind, tag,
  dossier or document, search the text, and export as Markdown (manual sightings also as CSV). Write new notes
  in a Markdown editor, or speak them: the app transcribes voice notes on your computer.
- **Starter pack:** public disclosure records (PURSUE, AARO, Project Blue Book) to begin with.

## Search and chat

- **Answers from your sources,** citing the document and page. Click a citation to open it.
- **Search by meaning as well as by words.** It runs on your computer and needs no online service.
- **Agents with their own jobs:**
  - **Curator**: general questions (the default);
  - **Archivist**: finding documents and sources;
  - **Statistician**: counts, trends and figures;
  - **Skeptic**: tests claims and looks for ordinary explanations;
  - **Copyist**: transcripts and careful quotes;
  - **Drop desk**: imports;
  - **Source builder**: adds a source the app doesn't support yet (a site with no feed, an archive, an API or a
    dataset). It checks robots.txt and the terms, proposes a way in (a feed, a page watch, an import or an API
    integration), sets it up once you agree, tests it, and records it in the note "Sources added". Ask it from
    News → Sources or Add documents.

  Edit them or add your own.
- **Over 100 tools** the agents can use: library search, the research graph, sighting statistics, sky checks,
  web search, source checking, web archives, Reddit, Bluesky and Mastodon lookups, and more.
- **OSINT tools, optional:** reconnaissance tools (subdomains, IP and DNS lookups, web fingerprints, leak checks,
  username search, email headers) are a module of their own, off in every area. Switch it on in
  **System → Research areas** to give them back to the agents that had them.
- **Your approval first:** tools that act outside the library, such as fetching a web page, ask before they
  run.
- **Deep research:** an agent works through a question over many steps and writes a report.
- **Source checking:** checks a draft's citations against the pages they cite.
- **Connects to other tools** through MCP servers.

## UAP research

- **Sightings, pulled out of every document and news item:** date, time, place, shape, colour, duration,
  witnesses and outcome. Over 120,000 on the developer's machine.
- **Review:** check doubtful sightings one at a time beside their page: keep, fix or drop.
- **Atlas:** sightings on a world map with a year timeline you can play. Filter by sky (night, twilight, day),
  by collection, or to reports from two or more documents.
- **Sky checks:** what was in the sky at the time and place of a report: Sun, Moon and planets.
- **Incidents:** reports of the same event across books, files and catalogues, grouped into one.
- **Case dossiers:** one document per incident, with:
  - every report about it, and the official verdicts side by side;
  - sky and weather checks;
  - the people named, and where the sources disagree;
  - what you add: notes, news items, reader passages, sightings, links and files, each marked with who added it
    and when, and editable with a history;
  - chat answers, with their citations checked.
- **Add to dossier** from the news reader, the reader, the Atlas, Review and the chat, into a dossier or a new one.
- **Sightings entered by hand:** a sighting from a witness or a source you read, with the date (as exact as you
  know it), place, coordinates, witnesses, source and your confidence. It shows in the Atlas, search and the
  statistics, always marked as entered by hand and counted as one source, "Researcher".
- **Trends:** how reports rise and fall over time.
- **Flaps:** bursts of reports close together in place and time, tested against that place's usual rate.
- **Report families:** reports grouped by what they describe, and the ones that fit no group.
- **Resembles explained:** unexplained reports that look like ones that were explained.
- **Claims:** where a claim comes from, who asserts or disputes it, and who cites whom, back to its earliest
  source.
- **Disputes:** claims that some source contradicts.
- **Retellings:** how many "independent" accounts are one account retold.
- **Research graph:** the people, organisations, programmes, places and cases in your documents, with the
  quote behind every link.
- **Graph explorer and embedding map:** grow a network from any entity, community, search or document, with
  filters and the quotes behind each link; and a 3-D (or flat) map of every passage placed by meaning, with
  query placement and box select.
- **Timelines:** who was where and when, side by side on one time axis.
- **Chronicle:** a dated record of what happened, written each night from the news, new documents and new
  reports (releases, report and news spikes, new flaps, up to four developments a day), each entry linked to its
  sources, with weekly and monthly summaries, a zoomable timeline, your own scopes (a dossier, an entity such as
  AARO, or keywords), the past years built from the library, and a chat tool for "what happened on X this month".
- **What's new:** what arrived in the last day, week, month or year.
- **Case catalogues:** GEIPAN (France), the Project Blue Book index and NUFORC reports.
- **Data sets page:** download and import third-party data (the case catalogues, the US National Archives
  UAP records, fireball and launch data) with its licence shown, and keep it up to date automatically.

## News

- **A UAP news reader** with a ready-made list of sources. Add any RSS or Atom feed.
- **The recommended list updates itself:** new feeds and government release pages arrive from GitHub, signed,
  without an app update. Feeds you removed stay removed.
- **Scoring:** every item is scored for relevance, and items that report a sighting are flagged and added to
  your sightings.
- **Pictures** for every card: the article's photo, or the publication's logo. All stored on your computer.
- **Watches official sources,** such as AARO and the PURSUE releases, for new files.
- **One click** saves an article into your library.

## AI models: your choice

- **One table** says which model does each job: chat, quick jobs, reading images, extraction, backup and
  decisions.
- **Online services** with your own key: Hugging Face, OpenAI, Anthropic, and OpenRouter or Google Gemini.
  Their current model lists are shown.
- **Models on your computer:**
  - download from a catalogue that says what fits your graphics card;
  - use what you already have in **LM Studio** or **Ollama**;
  - or add any `.gguf` file.
- **Graphics-card acceleration** on Windows (NVIDIA, AMD and Intel, through Vulkan) and on Apple silicon.
- **Automatic mode** picks the best model you have, and moves a job to one that works when a provider fails
  or runs out of credit, saying why in plain words.
- **Backup model:** when the internet or your provider is down, chat keeps working on a local model.
- **Usage and cost:** what each model call cost.

## Private and safe

- **Everything stays on your computer:** the library, the database, the search index and your keys. Only the
  model calls you choose go online.
- **Daily backups,** plus one before every update. Restore from **System → Backups**. Backups can go to an
  external disk or a cloud-synced folder.
- **Signed updates:** the app checks for a new version once a day and installs it only when you click.
  Updates are verified against the project's signing key.
- **No telemetry.**

## Research areas

- **One install, several areas,** each with its own library, agents and pages. Switch at the top left.
- **Invisible College** (UAP) is available now.
- **The Bestiary** (cryptozoology) is built and coming to the setup page:
  - a register of creatures with regional names, first records and status;
  - creature-report extraction (size, gait, habitat, evidence);
  - a check against known animals of the region;
  - habitat context for each report;
  - a physical evidence register;
  - extinct and rediscovered species;
  - and a folklore layer.
- **The Scriptorium** (esoteric studies) has its own agents (scribe, philologist, historian, symbolist,
  mystagogue) and a gematria tool, and is in development.
- **Modules:** switch features on or off per area in **System → Research areas**.

## Platforms

Windows 10 and 11, and macOS on Apple silicon and Intel. The installer bundles everything: database, search,
OCR, speech-to-text and the local model runner. No Docker, no Python, no administrator rights.

Free software under the [AGPL-3.0](../LICENSE).
