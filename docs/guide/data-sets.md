# Data sets

**System → Data sets** lists the third-party data the app can download and import for the research area
you are in, so you don't have to run import commands by hand. Each entry says:

- what it is and who publishes it;
- its licence or terms, with a link;
- where it is fetched from, how big it is and roughly how long it takes;
- whether it needs a key (none of them do at present);
- how often the source itself changes;
- what you already have (rows imported, or files downloaded), the last run and, where the source says, when
  the source last changed.

Press **Download & import** (or **Update** once you have it). The import runs in the background; its progress
shows on the page and in **System → Jobs**. If it fails, the page says why in plain words, and nothing you
had already imported is lost.

## What is offered

UAP (the Invisible College):

| Data set | Publisher | Licence / terms | Updates |
|---|---|---|---|
| Project Blue Book index | US Air Force, via the Internet Archive | US Government records, public-domain mark | fixed (closed 1969) |
| GEIPAN case file | CNES (France) | public consultation; robots.txt forbids automated download, so you download the CSV in a browser and upload it on the page | upload a new CSV |
| NUFORC reports | NUFORC, cleaned for TidyTuesday | TidyTuesday repository CC0; NUFORC's own terms could not be read | fixed 2023 snapshot |
| National Archives UAP Records Collection (RG 615) | US National Archives (Catalog dataset on AWS Open Data) | US Government work | keep up to date: weekly check |
| Fireballs and launches (sky checks) | NASA/JPL CNEOS; J. McDowell's GCAT | CNEOS: US Government work; GCAT: CC BY 4.0 | keep up to date: weekly |
| Official report counts | Canadian UFO Survey; AARO (Senate transcript) | figures with citations, shipped with the app | with the app |
| Starter collection | US Government releases | public domain | install in the setup wizard |
| Original files for the starter collection | US Department of War (PURSUE), AARO | public domain; war.gov and AARO refuse automated downloads, so you download the files in a browser | new PURSUE releases |

**Original files for the starter collection** appears once the starter collection is installed. The
collection ships the text of its PURSUE and AARO documents, not their PDFs, videos and images. The entry
counts the documents whose file is not on this computer, by kind and with their total size, and links to the
source pages. Download the release files or zips in your browser, then add them under **Add documents**;
matching files are attached to their documents automatically (see
[Getting data into the app](getting-data-in.md#the-starter-collection)).

Cryptozoology (the Bestiary): **GBIF** occurrence records are looked up live by the **Known-animal check**
(System → Analyses), a few per report; nothing is downloaded in bulk. Esoteric texts: no data set yet; use
**Add documents → Books from the web**.

The National Archives records arrive as one document per item: NARA's description, then the text NARA
extracted from each file. Items NARA marks as possibly under copyright keep the description only. Their graph
is built by **Graph of waiting documents** in System → Analyses. To find the sightings in them, run the
command-line job `process -c "NARA UAP Records Collection (RG 615)"`.

## Keeping them up to date

Where a source keeps changing and the importer only fetches what changed, the entry has a **Keep up to date**
switch, off until you turn it on. A data set switched on is checked once a week, at night (from 3:00), never
while other imports are running. It runs as part of the **Nightly analyses** schedule in System → Jobs, so
that schedule must be on. The National Archives update lists the archive and downloads only the files that
changed; unchanged records are not imported again.

## Left out, and why

- **UK National Archives UFO files** (Discovery API): its terms ask clients not to store what the API
  returns, access is arranged by email with your IP address, and the site refuses automated clients.
- **AARO case resolutions and imagery** (aaro.mil): the site refuses automated clients, robots.txt included.
- **US National Archives Catalog API**: needs a key and asks clients not to store its answers. The app uses
  NARA's bulk dataset instead, which is published for download.
- **Canada**: no open UFO dataset on open.canada.ca; the Transport Canada CADORS reports are a search form,
  not a download.
- **Chile (CEFAA), Brazil, Uruguay (CRIDOVNI)**: no machine-readable open dataset found; their releases are
  documents on web pages. Watch them with **News → Sources** (the Source builder can help).
- **BFRO Bigfoot reports** (TidyTuesday 2022 / data.world): the reports are © BFRO with no licence for reuse.
- **GBIF in bulk**: GBIF's download service needs an account, and the Known-animal check needs only the few
  records near each place, which it asks for live.

Have a data set in mind? The Source builder agent (News → Sources) checks a site's robots.txt and terms and
suggests a way in.
