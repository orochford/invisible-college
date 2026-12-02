# Getting data into the app

Everything the app shows comes from your library: documents, sighting reports, news and your own notes. This
page lists every way to add to it, from the quickest to the most specialised.

## The starter collection

The quickest start. The [setup wizard](setup-wizard.md) offers a collection of public US government records:
the PURSUE releases, AARO's case files and the Project Blue Book index. It comes with their text, search index
and extracted sightings, so every page has something to show straight away. You can install it later from
**System → Setup wizard**.

The collection comes with the text of its PURSUE and AARO documents but not the files themselves: 347 PDFs,
184 videos and 38 images, about 24 GB in all. The documents work without them (you can read, search and quote
the text, and a video's transcript is there), but the reader can show a scanned page, an image or a video only
when its file is on your computer.

To add the files, download them in your browser from the source pages, [war.gov/ufo](https://www.war.gov/ufo/)
for the PURSUE releases and [AARO's imagery page](https://www.aaro.mil/UAP-Cases/Official-UAP-Imagery/) for
AARO's, then drop them on **Add documents**, one by one or as the release zips. The app recognises each file
by its content, whatever its name, and attaches it to its document; the list says **attached** and links to
the document. Nothing is read or indexed again: the text and search index are already there. Files in a zip
that match no document are imported as new documents, and files of other types are skipped, with the reason.
The app never downloads these files itself: war.gov and AARO refuse automated downloads.

**System → Data sets** shows how many starter documents still lack their file, by kind and size, with links
to the source pages. For a single document, **Link the file** in the document reader does the same.

## Your own files

Open **Add documents** and drop files on the box, or click it to choose them. You can add many files at once.

- **File types:** PDF, EPUB, Word, Excel, PowerPoint, images, text, Markdown, CSV, JSON and HTML, up to 200 MB
  each. Scanned PDFs are read with OCR, and images without text are described by the vision model.
- **Zips** of these files, up to 8 GB, are unpacked and each file in them is added; files of other types are
  skipped, and the list says which. While it is unpacked, the disk needs room for both the zip and its
  contents, and a zip may hold at most 20,000 files. For a larger zip, unpack it on your computer and drop the files in.
- **Collection:** pick an existing collection or type a new name. A collection groups documents from one source,
  such as "PURSUE releases" or "Hynek papers".
- **Tags** are optional words that help you filter the library later.
- **Process after import** finds the people, places and organisations, the sightings, their places, the sky
  checks and the incidents in the new documents. It uses the AI model and can take a long time for a large
  collection, so it needs a collection to work on.

The app recognises a file by its content, so the same file is never imported twice, even under another name.
If the file is one that a document in the library lacks (a starter document, or a file moved since its
import), it is attached to that document instead. Such a file may be larger than 200 MB, and may be a video.
Imports run in the background, one at a time; you can leave the page and they carry on. **System → Jobs**
shows their progress.

## From a web page or link

Under **Import from a link**, paste:

- the address of a file (a PDF, a zip, a video, an audio file), or
- a page that links to documents, such as a government release page.

For a page, the app lists the files it links to so you can choose which to import. They go into the collection
you picked, or one named after the site, and are processed as with **Process after import**. This is also how
audio and video get in: the app transcribes their speech on your computer and describes keyframes of videos.

## Books from the web

**Add documents → Other sources → Books from the web** imports a site's book index or one book's page, for
example from Project Gutenberg, the Internet Archive or sacred-texts. Each book becomes one document with its
chapters. This is the main source for the Esoteric area.

## Public data sets

**System → Data sets** downloads and imports catalogues with a button:

- the Project Blue Book index;
- GEIPAN, the French space agency's case files (you download the CSV in your browser and upload it, because
  the site does not allow automated downloads);
- NUFORC reports;
- the US National Archives' UAP Records Collection;
- fireball and launch data for the sky checks.

Some of them can be kept up to date automatically. See [Data sets](data-sets.md).

## News and official releases

**News → Feeds** follows news sites and blogs. A new research area starts with a recommended list; add any site
by pasting its address, or import an OPML file from another reader. Items that report a sighting have their
sightings added to your research, and you can save any article to the library.

**News → Sources** watches official pages, such as government release pages, and imports new files when they
appear. Some sites refuse automated visitors; the app marks those as **Blocked**. For a blocked page, open it in
your browser, download the new files and add them under **Add documents**. See [News](news.md).

## A source the app doesn't support yet

For a site with no feed, an archive, an API or a data set, use the **Source builder** agent: paste the address
under **Ask the Source builder** on News → Sources or Add documents. It checks whether the site allows
automated access, proposes a way in, sets it up once you agree, tests it, and records what it added in the note
"Sources added".

## Batches and research

- **Drop desk:** the agent that sorts and imports a batch of files or links, and writes a short report on each
  new government release.
- **Deep research** (Add documents → Other sources): ask a question, and the model searches your library and the
  web, imports what it finds and writes a report with citations.

## Your own notes and sightings

- **Notes:** write notes in the Markdown editor, or record voice notes that the app transcribes on your
  computer. See [Notes and dossiers](notes.md).
- **Dossiers:** add news items, passages from the reader, sightings and chat answers to a dossier, or add notes,
  links and files by hand.
- **Sightings by hand:** for a sighting no document in your library describes, such as a witness account or a
  letter, use **Add → Sighting by hand** in a dossier. It appears on the Atlas and in the statistics, marked as
  entered by hand.

## After importing

New documents appear in the **Library** straight away. The analysis pages (Atlas, Trends, Graph, Report
families, Flaps and the others) are rebuilt by background jobs: run them from **System → Analyses**, or switch
on **Nightly** to rebuild them after each day's imports.
