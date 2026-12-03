# Exploring

These pages are built from what the app finds in your library, so they fill up as you add documents.

## Overviews

- **Dashboard**: the state of your research, and the **Get started** list.
- **What's new**: what arrived in the last day, week, month or year. That includes new incidents, new accounts
  of incidents you already had, documents and relevant news. Click an incident to open its page.
- **Incident**: one incident and everything the library says about it. Each account is listed, earliest
  document first, with its quote and a link to the page it was read from; an account whose quote wasn't found on
  its page is marked. A table sets the details the accounts give side by side (date, time, place, shape, colour,
  number of objects, duration, witnesses, explanation), with how many accounts give each value, so you can see
  where they agree and where they differ. The page also lists the flaps and report families the incident is part
  of, and links to its Retellings, the Atlas, a dossier and a chat about it. **Fix the place…** under an account
  corrects where that account is on the map (see [Troubleshooting](troubleshooting.md)). The Dashboard, the Chronicle,
  Retellings and the Atlas cards link to it too.

## Atlas

The Atlas shows reports on a world map, with a timeline of years underneath. You can filter by words,
verdict, sky (night, twilight or day) and collection, or show only reports that appear in two or more
documents.

- **Dots, Heat and Hexagons.** When you are zoomed out, nearby reports are drawn as one circle with their
  count, and the ring around it shows the mix of colours. Zoom in and the circles split into single reports.
  **Heat** shows where reports are most frequent. **Hexagons** counts them in cells of equal size.
- **Colour by** verdict, shape or collection. In the Cryptozoology area you can also colour by creature type.
  Click a colour in the key to hide it, or double-click it to show only that colour.
- **Box**, **Lasso** and **Near here** select the reports in an area. The figures, the list and the timeline
  then count only those reports. **Add to dossier…** adds the listed reports to a dossier, up to 100 at a time,
  and **CSV** saves every matching report. On a case card, **Reports near here** selects the reports around
  that one.
- **The timeline** is a histogram of reports per year. Drag across it to choose a span of years, or press play
  to watch the reports arrive. The space bar plays and pauses, and the arrow keys step one year.
- **Map ▾** chooses the projection (Equal Earth, Natural Earth, Mercator or plate carrée) and the layers of
  the base map. Borders of states and provinces, lakes, rivers and city names appear as you zoom in.
- **Export ▾** saves the map as a picture (PNG) or a drawing (SVG), the data as CSV, or a link. The address
  holds the view, the filters and the selection, so a copied link opens the same map.

The same map and controls appear on the **Flaps** page, on each flap, on **Report families** and on each
creature in the Cryptozoology area. The base maps (from Natural Earth) come with the app, so no map needs an internet connection.

## Trends

How reports rise and fall over time, and how they break down by month, hour, country, source and verdict.

## Graph and the graph explorer

The **Graph** lists the people, organisations, programmes, places and cases in your documents, with the quotes
behind every link.

The **graph explorer** (Graph → Explorer, or **Explore around this** on an entity page) is a network you can
grow. Start from a name, a community, a document or one of the suggested starting points.

- Click a node to see who or what it is and the quotes behind its links. Click a line to see the quotes and
  sources behind that link.
- Double-click or double-tap a node to add its neighbours. To add only the neighbours linked by one kind of
  relation, use **+ add** in the node's panel. **Collapse** removes neighbours that have no other link in view.
- A node's shape shows its type: a circle for a person, a square for an organisation, a diamond for a
  programme, a triangle for a place, and so on. Its size shows how many links it has. Thicker, darker lines
  have more quotes behind them. Point at a node to highlight its neighbours.
- **Layouts.** **Force** pulls linked nodes together. **Radial** places nodes in rings by how many steps they
  are from the selected node. **Timeline** places them from left to right by their earliest dated link, with
  undated nodes on the right.
- **Connect…** shows how two entities are connected: the shortest chains of links between them, up to six
  steps, with the quotes for each step. **Avoid hubs** leaves out entities with more than 300 links, such as
  "UAP", because a path through one of them says little.
- **Add an entity…** puts any entity into the graph. Drag a node to pin it in place. **Undo** and **Redo**
  (Ctrl+Z) step through your changes.
- **Share ▾** copies a link to the current view (nodes, pins, filters, layout and selection) and exports a
  picture (PNG), a drawing (SVG), or the nodes and links as CSV.
- **Filters** limit the graph by entity type, relation type, number of quotes behind a link, and years.
  **Colour** by type or by community.
- Large neighbourhoods load in pages ("showing 60 of 900, show more"). The drawing stops at the **Max. nodes**
  you set, up to 3,000, so the page stays quick.
- Keys: F fits the view, E expands, Delete hides, P connects and Esc clears the selection.

## Embedding map

The embedding map shows every passage in the library as a point, placed by meaning. Points close together are
similar text. The directions mean nothing; only the distance between points does. **How to read this map**
on the page explains more.

- **Regions** are labelled with the words that set them apart from the rest of the library. The analysis works
  these out from the text without a model. Click a label to select that region.
- **Colour by** collection, document kind, report family, year or region. Click a colour in the key to hide
  that group, or double-click it to show only that group.
- Turn the map with the mouse and zoom with the wheel or a pinch. The flat **2-D** view is also used when the
  browser cannot draw in 3-D. It has a **Density** view, which shows how crowded each part is, and an overview
  in the corner.
- Point at a point to see its title, year, source and the start of the passage. Click it to read the passage in
  the side panel, with its nearest neighbours marked on the map. Double-click it, or Ctrl-click it, to open it
  in the reader.
- Type a question to see where it would land: a star appears among its nearest passages, joined to them by
  lines. This needs the search models.
- **Box select** lists the passages and documents inside a box. For any selection you can see **What sets it
  apart** (its distinctive words), use **Keep as A** and select another area to **Compare** the two, or
  download a CSV. **Chat about these** opens a chat that quotes the first passages. **Add to a dossier** adds a
  note listing the passages, each linked to its page. **Focus** moves the view to the selection.
- **Play years** shows the dated passages appearing year by year. The two sliders choose a span of years.
- Keys: 2 and 3 switch between 2-D and 3-D, the arrow keys turn or move, + and − zoom, F focuses, R resets,
  L shows labels, B starts a box selection and D shows density.

In the reader, a document's **Document ▾** menu has **Show its passages on the embedding map**.

The **Embedding map** analysis in System → Analyses builds the map, in a few minutes for 65,000 passages.
Rebuild it after large imports. If the library changes to a different embedding model, rebuild the map too:
the page will not mix the two.

## Other pages

- **Timelines**: who was where and when. People, organisations and programmes appear side by side on one time
  axis, and each mark links to the page it comes from.
- **Report families**: reports grouped by what they describe, and the reports that fit no group.
- **Flaps**: bursts of reports close together in place and time, compared with the usual rate there.

## Evidence

- **Dossiers**: everything on one incident or subject. A dossier can gather every report of an incident across
  books, government files and case catalogues, the official verdicts side by side, sky and weather checks, the
  people named and where the sources disagree, as well as your own notes, sightings, links and files.
- **Claims**: where a claim comes from, who states it, who disputes it, and who cites whom.
- **Disputes**: claims that some sources state and others contradict.
- **Retellings**: when five documents turn out to be one account retold five times.
- **Resembles explained**: unexplained reports that resemble reports that were explained.

## Keeping the pages up to date

Most of these pages are built by background jobs. **System → Analyses** lists each one, when it last ran, what
is new since then, and a **Run** button. Switch on **Nightly** to rebuild a page after the day's imports.
