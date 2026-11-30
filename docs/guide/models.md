# Models

The app uses AI models for six jobs. You choose a model for each one in **System → Models**, under **Which
model does what**.

| Job | What it does |
|---|---|
| **Chat** | Answers your questions |
| **Quick jobs** | Scores news for relevance, names things |
| **Reading images** | Reads scans and photos |
| **Extraction** | Pulls sightings and facts out of documents |
| **Backup** | Takes over when the internet or your provider fails |
| **Decisions** | Small yes/no choices (an OpenJEV model) |

## Choosing a model

Each job has two menus:

1. **Provider**: who runs the model.
   - **Automatic**: the app picks the best model you have. The row shows in grey what it uses now.
   - **Hugging Face**, **OpenAI** or **Anthropic**: an online service. You need a key from them, and you
     pay them for what you use.
   - **Local (this computer)**: a model that runs on your own computer. Free, private, and works offline,
     but slower unless you have a graphics card.
2. **Model**: the provider's models that can do that job. For online services this is their current list.
   Choose **Other model id…** for one that isn't listed.

Then click **Save**, and **Test** to check it answers.

A provider without a key shows as "(needs a key)". Pick it, and a box appears in that row to paste the key.

## Keys

**Online services** lower on the page lists each provider's key and whether it works. Click **get a key** to
open the provider's page. Keys stay on your computer.

If a key stops working, for example because the credit has run out, its row says so in plain words, and the
jobs set to Automatic move to a model that still works.

## Models on your computer

**Models on this computer** lists:
- models you downloaded in the app (**Download a model** shows the size and whether it fits your graphics
  card);
- models you already have in **LM Studio** or **Ollama**. The app finds them by itself, and LM Studio or
  Ollama don't need to be open;
- any `.gguf` model file you add with **Add a model file**.

Use **Use for…** to give one a job. Click **Look again** after installing a new one elsewhere.

**Which should I use?** With a key, online models give the best answers. Without one, a local model of about
4–8 billion parameters (shown as "4B" or "8B") is a good start on a computer with a 6 GB or larger graphics
card.

## Agents

Each assistant in **System → Agents** has its own model setting. Leave it on **Chat model** to follow your
choice above, or pick a different provider and model for that assistant.
