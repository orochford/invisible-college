# Notes and dossiers

A **dossier** is the file you keep on one case. The app can write one for an incident (**Dossiers**, find the
incident, **Build**), or you can start an empty one from any **Add to dossier** button. Either way, you add to it
as you work.

## Adding from where you are

**Add to dossier** opens the same small window everywhere. Pick a dossier (type to search), or type a title to
start a new one, and add a note if you like. What is added is a copy, made at that moment, with a link back:

| Where | Button | What goes in |
|---|---|---|
| **News** | on a card, or **Add to dossier** in the open item | the title, source, date, link and summary |
| **Reader** | select text, then **Add to dossier**; or **Dossier** under a highlight in the Notes tab | the quote, the document and the page, linked to the page |
| **Atlas** | **Add to dossier…** on the case card | the sighting, linked to its case card |
| **Review** | **Add to dossier…** | the sighting |
| **Chat** | **Add to dossier** under an answer, or in a conversation's menu | the question and answer, with the citations checked |

## Adding by hand

On a dossier's page, **Add** offers:

- **Note**: free text. Write **#tags** anywhere in it.
- **Sighting by hand**: for a sighting no document in your library describes: a witness, a letter, a book you
  don't have. Give the date as exactly as you know it (1964-04-24, 1964-04, 1964 or 1960s), the time, the place,
  what was seen, the witnesses, the **source** (a citation or a link) and how much you trust it. Type the
  coordinates if you know them, or click **Find place**: it looks the place up among the places the app has
  already placed, without going online. A place it can't find is looked up the next time places are geocoded.
- **Link or file**: a web address, with a line on why it matters. Tick **Also import it** to save the page into
  the library as well. A file is imported into the library (collection "Dossier files") and attached to the
  dossier when the import has finished.

## Who added what

Every addition shows **added by you**, or the name of the agent that added it. It shows when it was added and
when it was last edited. **Edit** changes your text and note (a copied news item or passage stays as it was);
**History** lists every change, who made it and when; **Remove** takes it out of the dossier (the history is
kept).

## Sightings entered by hand

A sighting you enter is stored with the ones the app extracted, so it appears in the **Atlas**, in sighting
search and in the statistics (**Trends**, **Flaps**, **Report families**). It is always marked **entered by
hand** and never mistaken for an extracted one. All of them count as one source, the collection
**Researcher**, so they don't inflate how many independent sources report something. The app never re-extracts
or overwrites them, and never moves coordinates you typed in. Removing it from the dossier deletes it.

## Research notes

**Notes** (in the Research menu) lists everything you wrote or added, newest first:

- highlights and notes from the reader;
- notes the agents saved to the library;
- notes, links, files and sightings added to dossiers, and what you filed from news, the reader and chat;
- sightings entered by hand.

Filter by kind, tag, dossier, document or who added it, or search the text. Each entry links to where it
lives. **Export Markdown** saves the list as it is filtered; **Manual sightings (CSV)** saves every sighting
entered by hand as a spreadsheet.

## Writing a note

**New note** on the Notes page opens the editor. Write in Markdown and switch between **Write**, **Preview** and
**Both**; the toolbar adds headings, bold, italics, lists, quotes, links and **#tags**. Ctrl+B, Ctrl+I and
Ctrl+K are shortcuts, and Ctrl+Enter saves. Until you save, the draft is kept in your browser. A note can belong
to a dossier or to none.

**Voice notes.** Press the record button, speak, and press it again. The app transcribes the recording with its
own speech-to-text on your computer, so nothing is sent online, and puts the text where your cursor is. Tick
**Keep the recording with the note** to attach the audio. Browsers allow the microphone only on the computer
that runs the app, so on another computer on your network the button is switched off and says why.

## From the news

Every news item has three buttons:

- **Add note**: write a note about the item. It shows under the item, and its card shows how many notes it has.
- **Add to notes**: save the item itself (title, link, summary, source, date and picture) to Notes, or to a
  dossier.
- **Chat about this**: open a new chat with the article filled in and a suggested question. Nothing is sent
  until you send it.

## Agents

Agents can do the same, always after you approve each call: `add_to_dossier` files a chat answer,
`dossier_add_item` adds a note, link, news item, passage or sighting, and `sighting_add_manual` enters a
sighting by hand. What they add is marked with the agent's name.
