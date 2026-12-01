# Exploring

These pages are built from what the app has pulled out of your library. The more you add, the more they show.

## Overviews

- **Dashboard**: the state of your research, and the **Get started** list.
- **What's new**: what arrived in the last day, week, month or year: new incidents, new accounts of old ones,
  documents and relevant news.

## Explore

- **Atlas**: sightings on a world map, with a year timeline you can play. Filter by sky (night, twilight,
  day) and collection, or show only those reported by two or more documents.
- **Trends**: how reports rise and fall over time.
- **Graph**: the people, organisations, programmes, places and cases in your documents, with the quotes
  behind every link.
- **Graph explorer** (Graph → Explorer, or **Explore around this** on an entity page): a network you can grow.
  Start from a name, a community or a document; click a node for who or what it is and the quotes behind
  its links, click a line for the quotes behind that link, double-click a node to add its neighbours. Filter
  by entity type, relation type, the number of quotes behind a link, and years. Colour by type or by
  community; bigger nodes have more links. Big neighbourhoods come a page at a time ("showing 60 of 900 —
  show more"), and the drawing stops at the **Max. nodes** you set, so the page stays quick.
- **Embedding map**: every passage of the library as a point in 3-D, placed by meaning: nearby points are
  similar text. Turn it with the mouse, zoom with the wheel, or switch to the flat **2-D view** (also used
  when the browser cannot draw 3-D). Colour it by collection, document kind, report family or year; click a
  colour to hide that group. Hover a point to read the passage, click to open it in the reader. Type a
  question to see where it lands among your passages (this needs the embedding model). **Box select** lists
  the passages and documents inside a box. A document's **Document ▾** menu in the reader has **Show its
  passages on the embedding map**. The map is made by the **Embedding map** analysis (a few minutes on
  65,000 passages); rebuild it after big imports. It refuses to mix embedding models: if the library moves
  to another model, rebuild the map.
- **Timelines**: who was where, and when: people, organisations and programmes side by side on one time
  axis, each mark linked to the page it comes from.
- **Report families**: reports grouped by what they describe, and those that fit no group.
- **Flaps**: bursts of reports close together in place and time, compared with the usual rate there.

## Evidence

- **Dossiers**: one document per incident. It gathers every report across books, government files and case
  catalogues, the official verdicts side by side, sky and weather checks, the people named, and where the
  sources disagree.
- **Claims**: where a claim comes from: who asserts it, who disputes it, and who cites whom.
- **Disputes**: claims that some source contradicts.
- **Retellings**: when five documents are really one account retold five times.
- **Resembles explained**: unexplained reports that look like ones that were explained.

## Keeping them up to date

Most of these pages are built by background jobs. **System → Analyses** lists each one, when it last ran,
what is new since, and a **Run** button. Switch on **Nightly** to rebuild a page after the day's imports.
