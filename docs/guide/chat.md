# Chat and agents

## Asking questions

Open **Chat** and ask in plain language: "What did the 1952 Washington sightings involve?", or "Which
documents mention Malmstrom AFB?". The answer is built from your library and cites the documents and pages it
used. Click a citation to open the page.

Answers are only as good as your library: add documents on the subject first.

## Agents

Chat is run by assistants called **agents**, each with its own job:

| Agent | Good for |
|---|---|
| **Curator** | General questions about your library (the default) |
| **Archivist** | Finding documents and sources |
| **Statistician** | Counts, trends and figures |
| **Skeptic** | Testing a claim and looking for ordinary explanations |
| **Copyist** | Transcripts and careful quotes |
| **Drop desk** | Importing a batch of new files or links |

Switch agents at the top of the chat. **System → Agents** lets you change an agent's model, instructions and
tools, or add your own.

Some tools ask before they act, for example before fetching a web page. Approve or decline in the chat.

## Chats and dossiers

Add a useful chat to a **dossier** to keep it with the case it is about: **Add to dossier** under an answer files
that answer, with its citations checked; the conversation's menu files every answer in it. The same picker
files news items, reader passages and sightings; see [Notes and dossiers](notes.md).

Agents can file things too, always after you approve: `add_to_dossier` (a chat answer), `dossier_add_item` (a
note, a link, a news item, a passage or a sighting) and `sighting_add_manual` (a sighting entered by hand).
What an agent adds is marked with its name.

## When chat can't answer

If no model is ready, chat says so and links **System → Models**. If your online provider fails mid-answer,
chat switches to the **Backup** model and tells you.
