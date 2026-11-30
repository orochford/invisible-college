# Changelog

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
