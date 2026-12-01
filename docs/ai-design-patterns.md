# AI design patterns in Invisible College

Techniques that have worked here, why, and where they live. Add to it when a trick earns its place; note the
evidence (a number, a before/after) so we can tell a pattern from a habit.

## Retrieval

### Hybrid search: keywords and meaning, merged by rank
Embeddings are weak on names, places and form numbers ("Rendlesham", "Halt", "Form 329"); keyword search is weak
on paraphrase. Run both and merge with reciprocal rank fusion (score = Σ 1/(60 + rank)), so a passage ranked
high by either, or fairly by both, rises.
- Weight keyword terms by rarity (idf from a document-frequency table), and leave very common terms ("UFO",
  "report", in more than 5% of chunks) to the embeddings. Postgres `ts_rank` has no idf, so we keep our own.
- Evidence: "Rendlesham Forest Halt memo" went from 5 unrelated NASA/DoD scans to 5 Rendlesham passages.
- Where: `repo.keyword_chunks`, `rag.fuse`, `rag.search`; table `chunk_lexemes`.

### Rerank a small candidate set with a local cross-encoder
A cross-encoder reads question and passage together, so it judges "does this answer it" far better than vector
distance. Too slow for the whole library, cheap for ~20 candidates.
- MiniLM-L-12 (120 MB, ONNX, CPU) via fastembed; no PyTorch. On a 2015 i3: ~0.5 s per passage.
- Keep the cosine score, add a separate 0–1 relevance; old thresholds keep working.
- If the reranker can't run, say so in the results; never quietly fall back to the unranked order.
- Where: `dixie/rerank.py`.

### Run the same embedding model locally; prove it before switching
Switching embedding models means re-embedding everything. Running the *same* model locally doesn't, if the
vectors really are the same. Check: embed stored chunks locally, compare with the stored vectors.
- bge-m3 from BAAI's own ONNX export (CLS pooling, normalised): cosine 1.0000 on stored chunks.
- Where: `dixie/local_embed.py` (`DIXIE_EMBEDDING_MODEL=fastembed/BAAI/bge-m3`).

## Models and fallbacks

### Fall back visibly, never silently
When the hosted model is down, a weaker answer is better than none, but only if the reader knows. Every
fallback reply opens with what happened and what it costs ("Hosted model unavailable (HTTP 402). Answering
offline with Qwen3.5-4B from the 4 best passages, without tools…") and ends with the passages used.
- Fall back only on outages (402, 401, 403, 429, 5xx, connection, timeout). Other errors are our bugs: raise.
- Bulk data jobs (extraction, link sorting) don't fall back: a weaker model's rows would mix silently into the
  data. When we choose to run one locally anyway, every row records the model that produced it so it can be
  redone.
- Where: `agent_loop.provider_down`, `agent_loop.offline_answer`.

### Remember an outage (circuit breaker)
After one hosted failure, go straight to the local model for 5 minutes instead of paying the failure (or a
timeout) on every turn. The notice says when it will retry.
- Where: `agent_loop.mark_down`, `hosted_down`, `offline_route`.

### Shrink the job for small local models
A small model on a CPU reads slowly (i3: ~10 tokens/s in, ~2.6 out), and the reading dominates. The full
agent turn (system prompt, tool schemas, history: ~30K tokens) is out of reach; one pass over the 4 best
reranked passages (~2K tokens) is not.
- Drop tools and history, keep the question, cite passages by number, cap the answer (500 tokens).
- Good reranking matters more here: 4 passages must be the right 4.

### Size the local server for the machine
Defaults assume a big box. llama.cpp reserves memory per parallel slot; four slots of 8K pushed Qwen3.5-4B to
3.8 GB, filled RAM and swap, and the model then crawled at a word a minute while paging.
- One slot, 4K context, 8-bit key cache: 2.0 GB. Measure with `docker stats` and `free` after loading.
- Budget the whole machine: chat model + embedding model (1.8 GB) + reranker + Postgres + OS.

### Decision readout instead of generation (OpenJev / "semantic if")
For a choice among a few options (relevance 0–3; new / retelling / none), don't let the model write an answer:
read the probabilities of the option tokens in one pass. Much cheaper on a CPU, and it can't produce malformed
JSON.
- Evidence: local MiniCPM5-2B agreed with GLM on 14 of 16 news items at the relevant/not cut (7/16 exact).
- You lose the written reason; at 2–4B it's right roughly four times in five.
- Where: `tools.decide`, `_decide_direct`, alias `jev`.

### Big model to think, small model to sort
Synthesis and agent turns on the flagship (GLM-5.3); high-volume triage, extraction and classification on the
fast model (GLM-5.3-Flash) in batches. Record the model per call and per row (`llm_usage`, `sightings.model`).

## Guarding what models write

### A model may propose; evidence decides
Model edits to the graph pass a mechanical check before they apply. A link moves to a new entity only if that
entity is named on the cited page (distinctive name or surname, the book's author, or a distinctive keyword);
otherwise it's held for review.
- Evidence: stopped moves like COMETA and Rendall that the model proposed confidently.
- Where: `link_assign.ground`, `apply_assign` (returns `held`).

### Plan, review, apply (with a backup)
Large model-driven changes are written as a decisions file first, spot-checked, then applied with an explicit
confirmation, after an automatic backup.
- Where: link sort (`graph-audit --assign` writes the decisions, `--apply-assign FILE` applies them), name matching,
  entity splits (`/graph/.../split/preview` then `apply`).

### Check every sentence of a summary against its sources
Summaries of each side of a dispute are split into sentences; each must be supported by that side's own quotes,
or it's dropped. In the first run 292 sentences were kept and 13 dropped.
- Count only explicit assertions as taking a side; mentioning a claim isn't endorsing it (the first build put
  critics on the side they were attacking).
- Where: `dixie/disputes.py`.

### Salvage, split, retry, in that order
For extraction replies: retry transient errors with backoff; if a long reply was cut off, keep its complete rows;
if a reply can't be read, split the input in half and ask again.
- Where: `sightings.extract_document`, `salvage_rows`.

## Evaluating

### Test on your own questions
Public leaderboards don't rank RAG systems on your corpus. Build 30–40 questions from the library, including
ones it can't answer and ones where sources conflict, and score: right passages found, citations real, declines
when it should. Pick the cheapest model that passes.

### Tests never touch real data or real models
Each test gets a throwaway database; embeddings are faked; the reranker and the offline fallback are off unless a
test turns them on with a fake.
- Where: `tests/conftest.py`.
