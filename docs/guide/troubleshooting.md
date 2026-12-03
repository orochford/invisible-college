# Troubleshooting

**The app doesn't open after installing.**
- Windows: look for the icon in the notification area (bottom right, maybe under **^**) and choose **Open
  Invisible College**.
- Mac: look in the menu bar at the top right. If macOS blocked it, see the install steps in
  [Getting started](../../README.md#getting-started).
- The first start takes about a minute.

**The browser says the page can't be reached.** The app has stopped. Start it again from the Start menu or
Applications, or use **Start** in the tray menu.

**Chat says "No chat model is ready yet".** Open **System → Models** and choose a model for **Chat**. Paste a
key, or pick **Local** and a model on your computer. See [Models](models.md).

**A model row says "not working".** The reason is next to it, for example "credit balance is too low" or "key
rejected". Fix it at the provider (top up, or make a new key) and paste the key again under **Online
services**, then **Test**.

**My LM Studio or Ollama models aren't listed.** Click **Look again** under **Models on this computer**. The
app looks in LM Studio's and Ollama's usual model folders. If you keep models elsewhere, add the file with
**Add a model file**.

**An import shows "failed" or warnings.** Open the item in **Add documents** to see why. Warnings usually mean
the document is in the library but a later step (such as extracting people and places) waits for a model.
Use **Build graph** in the reader once a model is set up.

**News isn't being scored.** Check the **Quick jobs** model in **System → Models**.

**A news card shows a logo instead of a photo.** Either the article has no picture, or the site refuses
automated visitors. The app doesn't try to get around that.

**A report or an incident is in the wrong place on the Atlas.** Places are looked up on OpenStreetMap, and a
vague description ("near his home", "in flight") can match something unrelated. Run **Places** and then
**Incidents** in **System → Analyses**; both also run nightly. Places redoes reports placed in a different US
state than the one they name, on a shop, office or road found for a place name, or on Washington DC when the
report meant Washington State. A report that can't be placed is left off the map rather than put somewhere
wrong.

To correct one report yourself, click **Fix the place…** on its Atlas card or under the account on its incident
page. Search for the place and choose the right match, or type its coordinates, then **Save**. **Can't be
placed** takes the report off the map, and **Undo last fix** puts back where it was before. A place you set
this way is marked "set by hand", and the app's own place lookups never change it. The incident moves with the
report at once; whether the report still belongs with the incident's other reports is decided the next time
**Incidents** runs.

**Something is slow.** **System → Jobs** shows what's running in the background. Big imports and analyses
can take a while; local models are much faster with a graphics card.

**Still stuck?** The logs are in the `logs` folder of your data folder (see
[Backups and updates](backups-and-updates.md)). Open an issue on GitHub with what you did, what you saw, and
`logs/dixie.log` if you can.
