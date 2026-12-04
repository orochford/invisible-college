# Changelog

## 0.3.14 (4 December 2026)

- **The app could stop answering.** Each of an area's eight background job lanes kept one of its ten database
  connections open to listen for new jobs, leaving two for everything else. When a news fetch and the job
  bookkeeping took those two at the same time, they waited on each other and every page hung until the app was
  restarted. One listener on its own connection now serves all the lanes, and each area may use up to 20
  connections.

## 0.3.13 (3 December 2026)

- **Fix a report's place by hand.** **Fix the place…** on an Atlas card, or under an account on an incident page,
  opens a dialog: search OpenStreetMap and choose the right match, type coordinates, or mark the report as one
  that can't be placed. The place is kept as set by hand (the app's own lookups never change it), the incident
  moves with the report straight away, and **Undo last fix** puts the old place back.

## 0.3.12 (3 December 2026)

- **Fewer places found in the wrong spot.** A US report that names its state is now placed only in that state.
  Before, a fragment of the place text could match anywhere in the country: "Great Falls, Montana, baseball
  stadium" was placed at a stadium in Tampa, and "Indianapolis, Indiana, 2020 Boyd St" at a street in Dallas.
- **Businesses and roads are no longer taken for places** in libraries geocoded by older versions. Older lookups
  didn't record what kind of place they found, so "sixty-five miles from Rome" could become a café in Rome. The
  Places analysis now looks those lookups up again, a few hundred per run, and redoes the reports placed on a
  business, building or road when their place text isn't an address.

## 0.3.11 (3 December 2026)

- **Incident pages.** Each incident now has its own page: every account of it, earliest document first, with its
  quote and a link to the page it came from, and a table of the details the accounts give (shape, colour, time,
  witnesses) side by side, so you can see where they agree and where they differ. It also lists the flaps and
  report families the incident belongs to and links to its Retellings. What's new, the Dashboard, the Chronicle,
  Retellings and the Atlas cards link to it.
- **Incidents in the right place.** An incident's position was the average of all its accounts, so one badly placed
  account could move it hundreds of kilometres: Kenneth Arnold's 1947 sighting near Mount Rainier showed up in
  South Dakota. The position now comes from where most accounts agree.
- **"Washington" is no longer Washington DC.** When a place wasn't found, the app fell back to its state, and
  "Washington, United States" was found as the capital. US states are now looked up as states, and the capital is
  accepted only when the text says DC. The **Places** analysis (System → Analyses, also nightly) now corrects
  sightings placed wrongly before; run it and then **Incidents** to fix an existing library.

## 0.3.10 (3 December 2026)

- **Quotes from tables and columns.** On scanned tables, forms and two-column pages, the stored text or OCR reads
  column by column while the model quotes a row ("Observer's Name D. A. Houser Occupation Railroad Employee"). The
  quote check now also accepts a quote when all of its distinctive words, including every name and number, are on
  one page close together, in any order. Form labels printed once at the head of a column may be missing. The
  Review page says when a quote was found this way.
- **Re-check quotes, more options** (for the command-line job): `--ocr-all` reads every page of a long document,
  `--docs` limits the run to chosen documents, and `--ocr-cached-only` uses earlier OCR readings without reading
  any page again.

## 0.3.9 (2 December 2026)

- **Sighting quotes are checked properly.** Every extracted sighting carries a quote from its page as proof. The app
  often failed to find genuine quotes: the wording differed slightly, a quote ran across a page break, the stored
  text had lost its word spaces, or the quote was a table row written as cell fragments ("Unk 2 objects ... faded
  from ... silver"). One stricter, better matcher now handles all of these and records how each quote was found.
- **Re-check quotes** (on the Review page, and in System → Analyses) runs the new matcher on the sightings waiting
  for review and can read their pages again with OCR. It changes only whether a quote counts as found and which page
  it is on; it never changes a sighting's details, and it leaves sightings you have reviewed alone. On the
  developer's library it cleared 305 of 446 sightings from the review queue.
- **Tables and forms.** The extraction instructions ask the model to copy the cells of a table row in reading order,
  separated by "…", and never to add words of its own.
- **Plainer tool errors in chat.** A failed fetch reads "Nothing found at this address." instead of carrying an
  internal error name.

## 0.3.8 (2 December 2026)

- **Original files for the starter collection.** The starter collection comes with the text of the PURSUE and AARO
  records but not their PDFs, videos and images (about 24 GB). The government sites refuse automated downloads,
  so download the files in your browser and drop them on **Add documents**: each file that matches a starter
  document is attached to it, so the reader shows the original pages or plays the video. Nothing is read or
  indexed again.
- **Release zips.** Add documents accepts zip files up to 8 GB. The app unpacks them, attaches the files that match
  starter documents, imports the others as new documents and lists anything it skipped, with the reason.
- **System → Data sets** shows how many starter documents lack their files, by kind and size, with links to the
  release pages.
- Files over the 200 MB upload limit are accepted when they match a starter document (one PURSUE PDF is 243 MB, and
  some videos are up to 3 GB). Other files over the limit get a clear reason before the upload starts.

## 0.3.7 (2 December 2026)

- **Logo.** Invisible College has a logo: the vesica eye. It appears beside the name in the menu, as the browser
  tab icon, as the tray icon (a plain version on the macOS menu bar, which macOS tints), and as the icon of the
  app, the installers and the Windows shortcuts.
- **Embedding map:**
  - When the map is coloured by report family, the labels show the largest families' names. Point at a name to
    read the family's description; click it to open the family or select its passages.
  - The colour key is a panel beside the map, with full names, counts and a filter box. The map fills the height
    of the window.
  - A region whose text is mostly scanning debris is labelled as such.
  - The page's text is rewritten in plainer English.

## 0.3.6 (2 December 2026)

- **Tooltips everywhere.** Every button, menu and toggle in the app says what it does when you point at it, with
  its keyboard shortcut where it has one.
- **Help text rewritten** on Report families, Flaps, the Atlas, the embedding map, the graph explorer and Graph →
  Communities, in plainer English. The Flaps page no longer gives a command that doesn't exist; it points to System
  → Analyses.
- **Graph explorer:** **Connect to…** in a node's panel did nothing, and clicking the "From year" box opened the
  connect panel instead. Fixed.
- **News:** the built-in Google News search no longer picks up the Association of Americans Resident Overseas.

## 0.3.5 (1 December 2026)

- **Themes.** The light theme has an esoteric feel (parchment, indigo and gold, EB Garamond headings) and the dark
  theme a space feel (deep navy, cyan and amber, Space Grotesk headings), each with one faint background motif.
  Layout and text are unchanged, and the fonts ship with the app.
- **Review helper.** On the Review page, **Suggest** asks the model to check the sighting against its page and
  propose keeping, fixing or dropping it. Every proposed value must be quoted from the page; values the page
  doesn't support are shown struck through and can't be accepted. Nothing is applied without you, and an
  accepted suggestion records which model made it. When the sighting's page is not recorded and the helper had
  to guess it, "not on this page" is reported as "not sure" rather than a reason to drop.
- **Embedding map region names.** A model names each region of the map and describes what its passages have in
  common, from sample passages; regions that are mostly scanning debris or boilerplate are marked as such.
  **W** switches back to the word labels.
- **Highlights to a dossier from the Notes page,** one at a time or several at once. Highlights already in that
  dossier are skipped, and each highlight shows which dossiers it is in.
- **News scoring.** Items were sometimes left "Not scored" because the model used its whole allowance thinking
  and returned no answer. Background jobs now ask for a short thinking step, and items whose scoring failed are
  retried on later runs. The Google News search no longer picks up the Association of Americans Resident
  Overseas (also "AARO").

## 0.3.4 (1 December 2026)

- **Plain error messages.** When a feed, page or download fails, the app now says what happened in one sentence,
  for example "The site refuses automated access to this page." The technical detail is still shown in the
  item's history.
- **Feeds that move.** When a feed address stops working, the app looks for the site's new feed and switches to
  it, without creating a second subscription or repeating stories. If it can't find one, the feed is marked and
  offers **Find the new feed**. The Debrief's feed has moved; existing installs switch over by themselves.
- **Blocked sites.** Pages and feeds whose site refuses automated visitors are marked "Blocked", with a link to
  open the page in your browser, and are checked once a week instead of every day. The PURSUE (war.gov/ufo) and
  AARO imagery pages currently refuse all automated access.
- **Chronicle backfill.** The model calls failed for most periods: the model spent its whole allowance thinking
  and returned no answer, and some calls were rate-limited. The app now asks for a short thinking step, waits
  between calls, retries after rate limits, and reports each failed period in its progress instead of
  reporting success.
- **Uploading EPUBs.** EPUB files that are not zipped in the standard order were refused, and the browser showed
  "the connection dropped" instead of the reason. Both are fixed.
- **Importing ebook PDFs.** Short pages of an ebook (a chapter title, a watermark line) were treated as scans and
  sent through OCR and the picture-description model, which made a 388-page book take most of an hour. Only pages
  that actually contain an image are read that way now. The progress line counts the pages being checked
  ("3 of 23 pages to check") instead of showing the book's full page count, and computing search vectors now shows
  progress too.
- **Menu tooltips.** Every item in the menu shows a one-line description when you point at it.
- **Wording.** The reader's "no page images" notices are rewritten.

## 0.3.3 (1 December 2026)

- **Help text:** the Graph, Claims, Disputes, Retellings and System → Analyses explanations are rewritten in
  plainer English. A broken sentence on System → Analyses ("it runs without, Without a model…") is fixed.

- **Chronicle (Explore → Chronicle):** a dated record of what happened in the research area. Each night it writes
  entries from what arrived the day before: government releases from watched pages, report and news spikes
  against the usual rate, new flaps, new claim threads and disputes, what was added to the library, and up to
  four developments a day written by the extraction model from that day's top items. A story that goes on for days
  keeps one entry ("seen on N days"). Every entry links to the news items, documents (at the page) and reports it
  came from; model entries that cite nothing, or have numbers or words their sources do not, are dropped. Weekly
  and monthly summaries, a "state of things" paragraph, a zoomable timeline in lanes by type or significance,
  filters, pin and delete, Generate now (1 to 30 days, with the model calls it needs), and your own scopes: a
  dossier, a graph entity such as AARO, or keywords. Without a model the counted entries are still written and
  the page says summaries need one. **Build the past** (also in System → Analyses) writes entries for past years
  from the reports, incidents, flaps and documents already in the library, at most 40 model calls a run. The chat
  agents that read the news get a **chronicle** tool. The idea follows the timeline of AuNoo AI; the code is new.
- **Graph explorer and embedding map:** Graph → Explorer grows a network from any entity, community, search or
  document (click to open out neighbours, filters by type, colour by community, the quotes behind each link). The
  embedding map shows every passage of the library in 3-D (or flat), placed by meaning: colour by collection,
  year or report family, hover for a snippet, click to read, box select, and type a question to see where it
  lands. Build it from System → Analyses ("Embedding map", about 4 minutes on 65,000 passages).
- **Graph explorer, second pass:** shapes by entity type, sizes by links, line weight by quotes, a clickable key,
  hover to light up a node's neighbours, labels that appear with zoom and never overlap, theme-aware colours.
  **Radial** and **Timeline** layouts beside Force. **Connect…** finds the shortest chains of links between two
  entities (optionally avoiding hubs), each step with its quotes. Add any entity by name, expand by one relation
  type, collapse, pin, undo and redo. The address is the view (nodes, pins, filters, layout), so a link shares
  it; export PNG, SVG and CSV of nodes and links. Suggested starting points on an empty page.
- **Embedding map, second pass:** round, softly shaded points that grow as you come closer and fade with
  distance, halos on highlighted points. Regions labelled with their distinctive words (k-means on the layout
  and class-based TF-IDF over the passages, computed by the Embedding map analysis, no model; worked out on the
  page for an older map). Smooth fly-to, a Focus button, a 2-D density view and overview, axes in 3-D. A
  placed query shows lines to its nearest passages. Click a point to read it with its neighbours; selections
  show their distinctive words, compare with another selection, open a chat about them, go into a dossier as a
  note, or download as CSV. A year slider with Play, keyboard controls, a "how to read this map" explainer, and
  better phone layout.
- **Maps (Atlas, Flaps, a flap, Report families, a creature):** one shared map for every geographic page, with
  the same controls everywhere. Better base maps shipped with the app (Natural Earth, public domain; 1.7 MB):
  1:50m countries when zoomed in, state and province borders, lakes, rivers and city names that appear with
  zoom; a choice of projection (Equal Earth by default); colours for light and dark themes. Clusters with
  counts that spread into single reports as you zoom, a heat layer and hexagons; colour by verdict, shape,
  collection or (Bestiary) creature type, with a key that hides colours; hover cards and click-through to the
  case card; box, lasso and "near here" selection that lists the reports and adds them to a dossier (up to 100
  at once); a year histogram with a brush and Play; export as PNG, SVG or CSV; and the view, filters and
  selection kept in the address, so a link opens the same map. The Atlas no longer sends every report to the
  browser (9.8 MB for 124,000 reports): the server clusters what is in view (about 10 ms a request) and sends
  points only when few are in view, so the page is about 40 KB. A flap's page gains a map of its reports and
  circle; the world outlines no longer come from a CDN on first use.

## 0.3.2 (1 December 2026)

- **Report families:** every family in one list, with a filter box, kind, verdict-mix and decade filters, sorting
  and grouping by kind, in place of the long dropdown. Tick several families to see them on the map together,
  each in its own colour; click one to zoom to it and open its card. Works at phone width.
- **Notes:** "New note" on the Notes page, with a Markdown editor (write, preview or both; toolbar; draft kept
  until saved) and an optional dossier. **Voice notes:** record in the browser and the app's own speech-to-text
  writes the text at the cursor (nothing goes online; on the computer running the app only, as browsers allow
  the microphone only there). The recording can be kept with the note.
- **News:** "Add note" (a note about the item, shown on it), "Add to notes" (save the item itself, with or
  without a dossier) and "Chat about this" (a new chat with the article filled in) on every item.
- **Videos in the reader:** documents whose video file isn't on this computer (the starter pack ships the
  transcripts, not the files) now say so, link the source page, and offer **Link the file** to add a downloaded
  copy (checked against the original's fingerprint). Videos the app's window can't play offer a download.

- **System → Data sets:** the third-party data the app can download, per research area, with publisher, licence,
  size, what you already have and a Download & import / Update button: the Blue Book index, GEIPAN (upload),
  NUFORC, the official report counts, and two new ones: the US National Archives' UAP Records Collection (RG 615,
  from NARA's open bulk dataset) and fresh fireball and launch files for the sky checks. Those two can be kept up
  to date weekly, at night (off until switched on).
- **Official report counts are there from the first start.** The cited AARO, ODNI and survey totals are now built
  into the program and load by themselves when the UAP area starts (and again when an update changes them). The
  installed app's "Official report counts" job failed with "No such file or directory" because it looked for the
  list in the source code folder, which installers don't include.
- **Windows:** the reader could serve a file outside the app's folders when given a Windows-style relative path;
  fixed.
- **Speech to text:** the check that drops whisper's repeated-word garbage didn't work when built with Go 1.27;
  fixed (release builds used Go 1.26 and weren't affected).
- **Tests:** every analysis on System → Analyses is now run the way the installed app runs it, without the source
  folder; the installer smoke test checks the report counts; a test stops anyone editing a migration that has
  already shipped (installed apps refuse to migrate when one changes).

## 0.3.1 (30 November 2026)

- **Claims:** an entity's claims link always opens that entity. It could open an unrelated thread when the
  two shared a number.
- **Builds:** the bundled Postgres and helper programs come from a permanent "build ingredients" release, so
  installers can always be rebuilt.

## 0.3.0 (30 November 2026)

The first public release. Download it from the
[releases page](https://github.com/orochford/invisible-college/releases/latest).

### The app is now a desktop app
- **Installers for Windows and macOS** (Apple silicon and Intel). They bundle everything the app needs: database, search,
  OCR, speech-to-text and the local model runner. No Docker, no Python, no administrator rights.
- **A setup wizard** on first start: keys, search models, which model does what, the starter pack, news feeds.
  Upgrades only show the steps that are new.
- **A tray icon** (Windows notification area, macOS menu bar) to open, start and stop the app.
- **The installed app is never empty**: a "Get started" list on the dashboard, default news feeds, and the
  starter pack of public disclosure records (PURSUE, AARO, Project Blue Book), downloaded and checked against
  a signature.
- **Daily backups** of the whole install, plus one before every database change; restore from System → Backups.
- **Signed automatic updates.** Once installed, the app checks once a day and offers **Update to …** in the
  tray. It installs only when you click, and only an update signed with the project's release key.
- **Graphics-card acceleration** for local models: Vulkan on Windows (NVIDIA, AMD, Intel), Metal on Apple
  silicon.

### Models
- **One plain table** in System → Models: one row per job (Chat, Quick jobs, Reading images, Extraction,
  Backup, Decisions), each with a **Provider** menu (Automatic, Hugging Face, OpenAI, Anthropic, Local) and a
  **Model** menu with that provider's current models. Test and save each row.
- **Local models are offered everywhere:** the app's own, LM Studio's and Ollama's models (even when those
  apps are closed), and any `.gguf` file.
- **Automatic** picks a model that works: online with a working key, otherwise the best local model that
  fits your graphics card, and OpenJEV for decisions.
- **Provider problems in plain words:** "Anthropic credit balance is too low: top up at …". The app remembers
  the problem across restarts and moves Automatic jobs to a model that works.
- A newly added key asks before it changes anything ("Your OpenAI key works. Use OpenAI for all jobs?").
- The agent editor and the setup wizard use the same Provider and Model menus.

### News
- **Every card has a picture:** the article's own photo, or a tile with the publication's logo. All pictures
  are stored on your computer, so nothing loads from publishers' sites.
- Google News links lead to the real publisher; Blogger blogs give full-size pictures.
- **The recommended feed list comes from GitHub,** signed, and updates itself once a day: new feeds and
  government pages arrive without an app update, and a feed you removed is never added back. Suggest a feed
  by pull request on [invisible-college-data](https://github.com/orochford/invisible-college-data/tree/main/feeds).
- **News → Sources** watches government pages (PURSUE, AARO imagery) daily and imports new files; the
  **Drop desk** agent writes a short report on each new release into a dossier.
- **Import from a link** on Add documents.

### Notes and dossiers
- **Add to dossier** from news items, reader passages and highlights, Atlas and Review sightings, and chat
  answers.
- **Add by hand in a dossier:** notes with `#tags`, sightings (date, place, description, witnesses, source,
  confidence) and links or files. Each item says who added it ("you" or the agent's name) and when, with an
  edit history.
- **Sightings entered by hand** appear in Atlas, search and the analyses, flagged as manual, under the
  source "Researcher".
- **A new Notes page** lists everything you or your agents wrote or added, with filters, search, and
  Markdown and CSV export.

### Analysis pages
- **Report families** redesigned: a plain explanation, labelled numbers, readable family cards (when, where,
  sources, verdicts, the most typical report) and a real map. Pick a family and its reports show on a world
  map.
- **Claims, Disputes, Retellings and Resembles explained** explain themselves: "What this page shows",
  "How to read this", and a "?" on every number and badge.
- **System → Analyses** runs each analysis from the app and says how stale it is.

### Agents and tools
- **Source builder:** a new agent that helps add a source the app doesn't support yet (a feed, a page of
  documents, a dataset or an API). It checks the site allows automated access, sets the source up only with
  your approval, tests it and records what it added. Ask it from News → Sources or Add documents.
- **OSINT tools are an optional module, off by default** (System → Research areas). Web search, archives,
  source checking and Reddit/Bluesky/Mastodon lookups stay available.
- **System → MCP:** add, edit, test and remove MCP servers. **System → Research areas:** switch modules on
  and off per area.

### The Bestiary (cryptozoology area; not yet offered in setup)
- A creature register, creature-report extraction, a check against known animals of the region, habitat
  context, a physical-evidence register, extinct and rediscovered species, and a folklore layer.

### Removed
- The Google Hacking Database tool (`dork_suggest`) and its data: the data's redistribution terms could not
  be confirmed.

## Project changes, 30 November 2026

- **The repository is now public** at
  [orochford/invisible-college](https://github.com/orochford/invisible-college) (renamed from `dixie`;
  the old address redirects).
- **Licence: AGPL-3.0.** Third-party programs and data keep their own licences
  ([packaging/NOTICE.txt](packaging/NOTICE.txt)).
- **Commit history rewritten** before going public, so every commit uses the GitHub no-reply address. The
  old build runs, which linked to the old commits, were deleted.
- **Releases:** pushing a `v*` tag builds the three installers and a draft release with fixed download names.
  `packaging/publish-release.sh` checks the installers, signs `latest.json` with the release key
  (`release-2026-12`, kept only on the maintainer's machine) and publishes. Details in
  [docs/update-and-backup.md](docs/update-and-backup.md).
- **Signing keys:** the test key was removed. The starter pack index and the recommended feed lists are
  signed with the release key.
- **Docs:** a short getting-started README, a plain [user guide](docs/guide/README.md), a
  [feature list](docs/features.md), and this changelog. The old developer README is
  [docs/reference.md](docs/reference.md).
- **Build fixes:** Apple Silicon builds run on GitHub's `macos-latest` machines (`macos-15` ones were often
  never assigned). The bundled Postgres and helper programs were rebuilt after the old build runs were
  deleted, and now live in a permanent "build ingredients" release (`build-deps-2026-11-30`), so they can't
  expire or vanish with old runs.

### Known issues
- The installers are not code-signed yet, so Windows and macOS warn on first open (the README shows how to
  continue).
- Test builds from before 0.3.0 don't know the new release key: install 0.3.0 by hand once; later updates
  then arrive through the tray.
- On Claims, an entity link could open an unrelated thread when the two shared a number (fixed in 0.3.1).
