# Invisible College

A research workbench for UAP, esoteric and cryptozoology research. Build your own library of documents,
reports and news; read and annotate them; and ask questions that are answered from your sources, with
citations.

It runs on your own computer. Your library stays there, and you choose which AI models it uses: online
services (Hugging Face, OpenAI, Anthropic) with your own key, or models that run on your computer.

## What it does

- **Builds your own research library.** Import PDFs (including scans), books, Office files, images, web pages,
  and audio and video, which it transcribes. It never imports the same file twice.
- **Answers questions from your sources,** citing the document and page, through research agents such as a
  curator, an archivist, a statistician and a skeptic.
- **Pulls the sightings out of every document:** date, place, shape, witnesses and outcome, with a review queue
  to check them.
- **Maps and analyses them.** A world atlas with a timeline, sky checks (Sun, Moon and planets), trends, flaps,
  and report families.
- **Builds case dossiers:** every report of an incident, the official verdicts side by side, and where the
  sources disagree.
- **Traces claims to their source:** who said it first, who disputes it, and how many accounts are one story
  retold.
- **Reads the UAP news for you.** It comes with 11 UAP news feeds (The Black Vault, Liberation Times, The
  Debrief and others; add any RSS feed), scores each item for relevance and flags reported sightings.
- **Catches new government releases.** It watches the Department of War's PURSUE page and AARO's imagery page
  daily, imports new files as they appear, and writes a short report on each new release.
- **Keeps a dated chronicle.** Each night it records what happened: new government releases, surges in reports
  and news, and the main developments, each linked to its sources. It can also build the past years from your
  library.
- **Lets you explore the connections.** An interactive graph of the people, organisations, places and cases in
  your documents, and a 3-D map of the library where similar passages sit together.
- **Downloads public data sets:** the Project Blue Book index, GEIPAN, NUFORC and the US National Archives' UAP
  records.
- **Uses the AI you choose:** Hugging Face, OpenAI, Anthropic, or models on your own computer (including LM
  Studio and Ollama), with graphics-card acceleration.
- **Keeps it private.** Everything stays on your computer, with daily backups and no telemetry.

**[See the full feature list →](docs/features.md)**

> **Test builds.** The app is in testing. The installers are not signed yet, so Windows and macOS will warn
> you the first time you open it. The steps below show how to get past that.

## Getting started

### 1. Download

Pick the one for your computer. No GitHub account is needed.

| Your computer | Download |
|---|---|
| Windows | **[⬇ InvisibleCollection-Setup-windows-amd64.exe](https://github.com/orochford/invisible-college/releases/latest/download/InvisibleCollection-Setup-windows-amd64.exe)** |
| Mac with Apple silicon (M1 or later) | **[⬇ InvisibleCollection-macos-arm64.dmg](https://github.com/orochford/invisible-college/releases/latest/download/InvisibleCollection-macos-arm64.dmg)** |
| Mac with an Intel processor | **[⬇ InvisibleCollection-macos-amd64.dmg](https://github.com/orochford/invisible-college/releases/latest/download/InvisibleCollection-macos-amd64.dmg)** |

Not sure which Mac you have? Apple menu → **About This Mac**: "Chip: Apple M…" means Apple silicon.

These links always give the newest release. Its notes and checksums (`SHA256SUMS.txt`) are on the
[releases page](https://github.com/orochford/invisible-college/releases/latest).

**Newest test build** (needs a GitHub login): the builds between releases are on the
[Package workflow](https://github.com/orochford/invisible-college/actions/workflows/package.yml?query=is%3Asuccess).
Open the newest run, download the artifact for your computer under **Artifacts** and unzip it. Test builds stay
there for 30 days.

### 2. Install

**Windows**
1. Run `InvisibleCollection-Setup-….exe`. Windows SmartScreen says it protected your PC.
2. Click **More info**, then **Run anyway**. No administrator rights are needed.
3. The app starts in the notification area (bottom right; it may be under the **^** arrow). Choose
   **Open Invisible College**.

**Mac**
1. Open the `.dmg` and drag **Invisible College** to **Applications**.
2. Open it from Applications. macOS says it can't check the app for malware.
3. Open **System Settings → Privacy & Security**, scroll down, and click **Open Anyway** next to
   Invisible College.
4. The app lives in the menu bar (top right), not the Dock. Choose **Open Invisible College**.

If macOS says the app "is damaged", run this once in Terminal, then open it again:

```
xattr -dr com.apple.quarantine "/Applications/Invisible College.app"
```

### 3. First start

The first start takes about a minute while it sets up its database. Your browser then opens the setup wizard,
which walks you through seven steps:

1. **Research areas.** Choose UAP, esoteric or cryptozoology research, or more than one.
2. **API keys** (optional). Paste a key for Hugging Face, OpenAI or Anthropic if you have one.
3. **Search models.** A one-off download of about 1.2 GB that lets the app search your library.
4. **Models on this computer** (optional). Download a model that runs on your own computer, free and private.
5. **Which model does what.** Pick a provider and model for each job, or leave it on **Automatic**.
6. **Starter collection** (optional). Public US government records (PURSUE, AARO, Project Blue Book) to start
   with.
7. **News feeds** (optional). A ready-made list of UAP news sources.

The [setup wizard guide](docs/guide/setup-wizard.md) explains each step. Everything can be changed later.

<img width="1621" height="750" alt="image" src="https://github.com/user-attachments/assets/8d456245-fecb-4024-a705-a26fdbf49d37" />


### 4. Next steps

The **Get started** box on the dashboard lists what's left to do. To fill your library, see
[Getting data into the app](docs/guide/getting-data-in.md). The [user guide](docs/guide/README.md)
covers each part of the app in a few minutes' reading.
<img width="893" height="688" alt="image" src="https://github.com/user-attachments/assets/73f9dc10-7151-4fcc-8496-257de2bdb992" />


## Your data

| | Where |
|---|---|
| Windows | `%LOCALAPPDATA%\Invisible College` |
| Mac | `~/Library/Application Support/Invisible College` |

The app makes a backup every day (**System → Backups**). Uninstalling keeps your data unless you ask for it to
be deleted.

<img width="910" height="670" alt="image" src="https://github.com/user-attachments/assets/0a237d25-359b-4890-9e8a-7974fc79fe11" />

## Updating

The app checks for a new release once a day. When there is one, the tray (menu-bar) menu shows
**Update to …**: one click downloads it, checks it against the signed release feed, and installs it. Nothing
updates without that click. **Check for updates** in the same menu checks straight away.

You can also download the newest release (step 1 above) and run it, just as you installed it. Either way the
app is replaced, your research is kept, and the database is updated on the next start.

Test builds from before version 0.3.0 don't see the releases. Install the newest release by hand once, and
updates come through the menu from then on.

## Help

- [What changed in each release](CHANGELOG.md)
- [User guide](docs/guide/README.md)
- [Every page and what it does](docs/guide/pages.md)
- [Getting data into the app](docs/guide/getting-data-in.md)
- [Troubleshooting](docs/guide/troubleshooting.md)
- Something wrong? Open an issue on this repository, with what you did and what you saw.

## For developers

The source code and the command-line program use the project's code name, `dixie` (for example
`dixie job refcounts`).

- [Packaging and the installers](docs/packaging.md)
- [Updates and backups, in detail](docs/update-and-backup.md)
- [How the Go port is built](docs/porting.md)
- [Older developer reference](docs/reference.md)

## Licence

Invisible College is free software under the [GNU Affero General Public License v3.0](LICENSE): you may use,
change and share it, and if you build on it, including running it as an online service, you must publish your
changes under the same licence. Third-party programs and data it includes keep their own licences; see
[packaging/NOTICE.txt](packaging/NOTICE.txt).
