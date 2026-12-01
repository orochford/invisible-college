# The setup wizard

The setup wizard opens in your browser the first time you start Invisible College. It has seven steps. You can
skip any optional step and come back to it later from **System → Setup wizard**.

After an update, the wizard opens again only if a step is new or has changed, and then it shows only that step.

## 1. Research areas

A research area is a separate workspace with its own library, graph, news and chat. There are three:

- **Invisible College**: UAP and UFO research.
- **Esoteric**: esoteric, occult and religious texts.
- **Cryptozoology**: unknown and rediscovered animals.

Tick the areas you want. You can add the others later. Switch between areas with the menu at the top left.

## 2. API keys (optional)

Chat, the research agents and some analyses use an AI model. Paste a key for Hugging Face, OpenAI or
Anthropic if you have one. The app stores keys only on your computer, in a settings file that only your user
account can read.

You can skip this step and run models on your computer instead (step 4).

## 3. Search models

Searching your library needs two small models that run on your computer: one turns text into search vectors,
the other sorts the results. They are a one-off download of about 1.2 GB. Without them, search and chat
can't find passages in your documents.

## 4. Models on this computer (optional)

You can run an AI model on your own computer instead of using an online service. It is free and private but
slower than an online model. The step shows your computer's memory and graphics card, recommends one model
that fits them, and downloads it if you click. That model then becomes the default chat model. If you use LM
Studio or Ollama, the step also lists the models already in their folders, ready to use.

## 5. Which model does what

Each job can use a different model: chat, quick jobs, reading images, extraction, backup and decisions. For
each job, pick a provider and a model, or leave it on **Automatic**. Automatic uses an online model when one of
your keys works, and otherwise the best model on your computer that fits it. You can change this later in
**System → Models**.

## 6. Starter collection (optional)

The starter collection is a set of public US government records: the PURSUE releases, AARO's case files and
the Project Blue Book index. It comes with their text, search index and the sightings already extracted, so you
can try every page straight away. It contains no books or copyrighted material.

The video records come with their transcripts but not the video files. The document reader explains how to add
a video file you have downloaded.

## 7. News feeds (optional)

Each research area can follow news sites and blogs, and watch official pages for new releases. A new area
starts with a recommended list. An area you already had gets the list only when you click **Subscribe**.

The list is kept on GitHub and updates itself once a day, so new sources arrive without an app update. A feed
you remove is never added back.

## After the wizard

Click **Open Invisible College**. The **Get started** box on the dashboard lists anything you skipped.
