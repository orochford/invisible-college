# Chronicle

**Explore → Chronicle** is a dated record of what happened in your research area. Each night it looks at what
arrived the day before (news items, new documents, new sighting reports) and writes short entries: one per
concrete development. Every entry links to the items it came from.

## What the entries are

Some entries are counted from the data, with no AI model:

| Entry | When it is written |
|---|---|
| **Release** | Files came in from a watched page (News → Sources), for example a new government drop. |
| **Report spike** | Many more new reports of recent sightings arrived than in the four weeks before. |
| **News spike** | Many more news items on the scope arrived than in the two weeks before. |
| **Flap** | The Flaps analysis found a new wave of reports that ended in the last 60 days. |
| **Claims and disputes** | The Claims or Disputes analysis found a thread or dispute not seen before. |
| **Added to the library** | Documents and reports added to a collection that day. |

Then one model pass per scope per day reads that day's top items (at most 12) and writes up to four
**developments**: something that happened, such as a release, a hearing, a statement or a case closed. The
model is shown the titles of the last two weeks, so a story that goes on for days keeps one entry, marked
"seen on N days", instead of a new entry each day.

The model may only use what the items say. An entry is dropped when it cites no item, or when it has numbers or
names that are not in the items it cites. Each entry shows which model wrote it.

**Summaries.** Each Monday the week's entries are summarised into one weekly entry; on the 1st, the weeks of the
month before are summarised into one monthly entry. The days stay there, marked "in a summary". A short **State
of things** paragraph at the top of the page is rewritten from the summaries about once a week.

**No model?** Without a working model the counted entries are still written. The page and System → Jobs say that
summaries need a model; choose one for the **extraction** role in System → Models. Days built without the model
are built again with it when you press Generate now.

## Scopes

By default the Chronicle covers the **whole research area**. Use **Add scope** to keep a chronicle of:

- **words**, a keyword group, such as "Skinwalker Ranch, Uinta Basin";
- **a graph entity**, such as AARO, a person or a named case (its name and aliases are matched, and the news items
  linked to it);
- **a dossier** (what you added to it, its incidents and its subject).

Each extra scope adds one model call a day, and only on days with at least two items. **Remove scope** deletes
that scope's chronicle.

## The page

- **Timeline:** every entry on one time axis, in lanes by type or by significance. Drag to move, scroll or use
  **+** and **−** to zoom, or pick All, 10 years, Year, 3 months or Month. Click an entry to open it below.
- **Filters:** by type, by significance, by words, and by dates.
- **Days, Weeks, Months, Past years, Pinned:** the entries in lists. Open **Sources** under an entry to see the
  documents (they open in the reader at the page), news articles, reports, flaps and incidents it came from.
- **Pin** keeps an entry at hand: it is never hidden by a summary and the chat agent always sees it. **Delete**
  removes an entry; it is not written again.
- **Generate now** builds the last 1 to 30 days at once, and says how many model calls that will take.
- **Status** shows the model in use, whether the nightly pass is on, and the latest runs and jobs.

It works on a phone: the side panels move below the lists.

## Building the past

The library holds reports back to the 1940s and before, but the nightly pass only looks forward. **Build the past**
(also in System → Analyses as "Chronicle: the past") writes an entry for each past year, and for each past month
of this year, from what the library already holds:

- with no model: the year's counts (reports dated then, incidents, documents, news), a report spike when the
  year had many more reports than the five years before, and the flaps that started that year;
- with a model: one call per year that has at least three items, over its main incidents (those described in the most
  documents), the documents published then and the news, writing the year's summary and up to four developments,
  each citing its items.

It works newest year first and stops after 40 model calls; run it again to go on. Years already built are
skipped, and years built without a model are redone when a model is there. The panel on the page says how many
years are left and how many model calls they need before you press the button.

## Model calls

| What | Model calls |
|---|---|
| Each scope, each day | 1 (none when fewer than 2 items arrived) |
| Each scope, each week | 1 weekly summary (when the week has 3 or more entries) and 1 state paragraph |
| Each scope, each month | 1 monthly summary |
| Generate now | 1 per day not yet built with the model, and 1 for the state paragraph |
| Build the past | 1 per year with 3 or more items, at most 40 per run |

## In chat

The chat agents that read the news also have the **chronicle** tool. Ask "what happened on AARO this month?" or
"what changed since 1 November?": the agent reads the entries for that scope and dates, with their sources, and
should open the sources before quoting them.

To stop the nightly pass, switch **Chronicle** off in System → Jobs (Schedules). **Run now** there runs the pass at once.
