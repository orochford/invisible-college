# News

**News** is a reader for UAP news. It checks your feeds every few minutes and scores each item for relevance.
Items that report a sighting are marked, and their sightings are added to your research.

## Reading

- **Latest news** shows the items as cards, a list, or a magazine layout.
- Filters at the top: **Reported sightings**, **Relevant**, **All**, **Starred** and **Unread**.
- Use the arrow keys or **j** and **k** to move between items, and **o** to open one.
- **Mark all read** clears the unread count.

On each card:
- the star keeps it;
- **Library** saves the article into your library;
- **Open** goes to the original article;
- **Add note**, **Add to notes** and **Chat about this** let you write about the item, save it to Notes or a
  dossier, or ask about it in chat (see [Notes and dossiers](notes.md#from-the-news)).

## Pictures

Each card shows the article's picture, stored on your computer. When the publisher offers none, or refuses
automated visitors, the card shows a tile with the publication's logo instead. Pictures for new items arrive
within minutes. **Fetch missing pictures** (on the **Feeds** tab) checks older items again.

## Feeds and sources

- **Feeds** lists your subscriptions. Add one by pasting its address (a site's RSS or Atom feed). The app
  starts with a ready-made UAP list.
- **Sources** watches official sites, such as AARO and the PURSUE releases, for new files.
- **A source the app doesn't support yet** (a site with no feed, an archive, an API, a dataset): paste its
  address under **Ask the Source builder**. The Source builder checks whether the site allows automated
  access, proposes a way in, sets it up once you agree, tests it and records it in the note "Sources added".

When a feed stops working, the app says why in plain words. If the site has moved its feed, the app finds the
new address and switches to it. A site that refuses automated visitors is marked **Blocked**, with a link to open
it in your browser; the app then checks it once a week instead of every day. The PURSUE and AARO pages currently
refuse all automated access, so download their new files in your browser and add them with **Add documents**.

The ready-made list updates itself. The app checks it once a day, adds new feeds and official pages, and never
brings back one you removed. **Sources** shows which version you have, and **Check now** looks for a newer one.
To suggest a feed, open a pull request on
[invisible-college-data](https://github.com/orochford/invisible-college-data/tree/main/feeds).

## Relevance

The **Quick jobs** model scores items (see [Models](models.md)). If scoring stops, check that model's status
in **System → Models**.
