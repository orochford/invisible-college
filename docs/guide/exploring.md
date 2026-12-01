# Exploring

These pages are built from what the app has pulled out of your library. The more you add, the more they show.

## Overviews

- **Dashboard**: the state of your research, and the **Get started** list.
- **What's new**: what arrived in the last day, week, month or year: new incidents, new accounts of old ones,
  documents and relevant news.

## Explore

- **Atlas**: reports on a world map, with a year timeline you can play. Filter by words, verdict, sky (night,
  twilight, day), collection, or only those reported by two or more documents.
  - **Dots, Heat, Hexagons:** zoomed out, nearby reports are drawn as clusters with their count (the ring shows
    the mix of colours); zoom in and they spread into single reports. **Heat** shows where reports are thickest,
    **Hexagons** counts them in equal cells. **Colour by** verdict, shape or collection (creature type in the
    Bestiary); click a colour in the key to hide it, double-click to show only it.
  - **Box**, **Lasso** and **Near here** (with a distance) select the reports in an area: the stats, the list
    and the timeline then count only those. **Add to dossier…** puts the listed reports (up to 100 at a time)
    into a dossier; **CSV** saves every matching report. A case card's **Reports near here** does the same
    around that report.
  - The timeline under the map is a histogram of reports per year: drag across it to pick years, or press
    play (space; ← → step a year) to watch them arrive.
  - **Map ▾**: the projection (Equal Earth, Natural Earth, Mercator, plate carrée) and the base map's layers:
    country borders, states and provinces, lakes and rivers and city names appear as you zoom in.
    **Export ▾**: the map as a picture (PNG) or a drawing (SVG), the data shown as CSV, or a link. The address
    keeps the view, the filters and the selection, so a copied link opens the same map.
  - The same map, with the same controls, is on the **Flaps** page (flaps sized by reports, with a strip of
    start years), on each flap (its reports and its circle), on **Report families** and on each creature in the
    Bestiary (its reports by tier). The base maps (Natural Earth) ship with the app: no map needs the internet.
- **Trends**: how reports rise and fall over time.
- **Graph**: the people, organisations, programmes, places and cases in your documents, with the quotes
  behind every link.
- **Graph explorer** (Graph → Explorer, or **Explore around this** on an entity page): a network you can grow.
  Start from a name, a community or a document (or one of the suggested starting points); click a node for who
  or what it is and the quotes behind its links, click a line for the quotes and sources behind that link,
  double-click (or double-tap) a node to add its neighbours, or add only the neighbours of one relation type
  with **+ add** in its panel. **Collapse** folds away neighbours that have no other link in view. The shape of a
  node shows its type (a circle for a person, a square for an organisation, a diamond for a programme, a
  triangle for a place…), its size how many links it has; thicker, darker lines have more quotes behind them.
  Hover a node to light up its neighbours. Labels appear as you zoom in, without overlapping.
  - **Layouts:** **Force** (linked nodes pull together), **Radial** (rings by the number of steps from the
    selected node) and **Timeline** (left to right by the earliest dated link of each node; undated ones on the
    right).
  - **Connect…** answers "how is A connected to B": the shortest chains of links between two entities (up to
    six steps), each step clickable for its quotes. **Avoid hubs** leaves out entities with more than 300 links,
    such as "UAP", since a path through one says little.
  - **Add an entity…** puts any entity into the current graph; drag a node to pin it; **Undo** and **Redo**
    (Ctrl+Z) step back through changes.
  - **Share ▾**: the address bar always holds the current view (nodes, pins, filters, layout and selection), so
    **Copy link** shares it; export a picture (PNG), a drawing (SVG), or the nodes and links as CSV.
  - Filter by entity type, relation type, the number of quotes behind a link, and years (in **Filters**). Click
    a type in the key to hide it, double-click to show only it. Colour by type or by community.
  - Big neighbourhoods come a page at a time ("showing 60 of 900 — show more"), and the drawing stops at the
    **Max. nodes** you set (up to 3,000), so the page stays quick.
  - Keys: F fit, E expand, Del hide, P connect, Esc deselect.
- **Embedding map**: every passage of the library as a point in 3-D, placed by meaning: nearby points are
  similar text; the directions mean nothing, only closeness does (**How to read this map** explains more).
  - **Regions** are labelled with the words that set them apart from the rest of the library (worked out from
    the text by the analysis, no model); click a label to select that region. Colour by collection, document
    kind, report family, year or region; click a colour in the key to hide that group, double-click to show only
    it.
  - Turn it with the mouse, zoom with the wheel or a pinch, or switch to the flat **2-D** view (also used when
    the browser cannot draw 3-D), which has a **Density** view of how crowded each part is and an overview in the
    corner. Points nearer you are bigger; far ones fade. Hover a point for its title, year, source and the
    start of the passage; click it to read it in the side panel with its nearest neighbours on the map
    (double-click, or Ctrl-click, opens it in the reader).
  - Type a question to see where it would land: a star among its nearest passages, joined by lines (this
    needs the embedding model).
  - **Box select** lists the passages and documents inside a box. For any selection: **What sets it apart**
    (its distinctive words), **Keep as A** then select another patch to **Compare** the two, **Chat about
    these** (opens a chat with the first passages quoted), **Add to a dossier** (a note listing them, each
    linked to its page), or download a CSV. **Focus** flies to the selection.
  - **Play years** shows the dated passages appear year by year; the two sliders pick a span of years.
  - Keys: 2 and 3 switch view, arrows turn or move, + and − zoom, F focus, R reset, L labels, B box, D density.
  - A document's **Document ▾** menu in the reader has **Show its passages on the embedding map**. The map is
    made by the **Embedding map** analysis (a few minutes on 65,000 passages); rebuild it after big imports. It
    refuses to mix embedding models: if the library moves to another model, rebuild the map. A map made before
    regions were labelled by the analysis gets them worked out the first time the page is opened.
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
