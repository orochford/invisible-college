# Semantic Scholar API (call_api integration "semanticscholar")

Base URL `https://api.semanticscholar.org`. All endpoints below are reads; GET unless marked POST.
Without a key requests share a public pool and may get HTTP 429 (wait and retry, or ask the operator to
set `SEMANTIC_SCHOLAR_API_KEY`; free keys: https://www.semanticscholar.org/product/api#api-key-form).
Always pass `fields=` — without it only `paperId` and `title` come back.

## Papers

| path | use |
|---|---|
| `/graph/v1/paper/search?query=...&fields=...&limit=10&offset=0` | relevance search (max 100 per page, 1000 total). Filters: `year=2019-2024` or `year=1950-`, `fieldsOfStudy=Physics,Psychology`, `publicationTypes=JournalArticle,Review`, `venue=Nature`, `minCitationCount=10`, `openAccessPdf` (no value: only papers with a free PDF) |
| `/graph/v1/paper/search/bulk?query=...&fields=...&sort=citationCount:desc` | up to 1000 per call, boolean query syntax (`"exact phrase"`, `+must`, `-not`, `a \| b`); page with the returned `token=` |
| `/graph/v1/paper/search/match?query=<title>&fields=...` | the single best title match: use it to find a cited paper |
| `/graph/v1/paper/{id}?fields=...` | one paper |
| `/graph/v1/paper/{id}/citations?fields=...&limit=100` | papers citing it (each item has `citingPaper`, plus `contexts` = the citing sentences and `intents`) |
| `/graph/v1/paper/{id}/references?fields=...&limit=100` | papers it cites (`citedPaper`, `contexts`) |
| POST `/graph/v1/paper/batch?fields=...` body `{"ids": ["DOI:...", "ARXIV:...", ...]}` | up to 500 papers at once |
| `/graph/v1/snippet/search?query=...&limit=10` | passages of paper text matching a query (often needs a key) |
| `/recommendations/v1/papers/forpaper/{paperId}?fields=...&limit=10` | similar papers (use the 40-character `paperId`, not a DOI) |

`{id}` may be a Semantic Scholar `paperId`, or prefixed: `DOI:10.1038/nature14539`, `ARXIV:2106.15928`,
`CorpusId:215416146`, `PMID:19872477`, `PMCID:2323736`, `MAG:112218234`, `ACL:W12-3903`, `URL:https://arxiv.org/abs/2106.15928`.

Paper fields: `title,abstract,year,publicationDate,authors,venue,journal,citationCount,referenceCount,
influentialCitationCount,isOpenAccess,openAccessPdf,externalIds,url,fieldsOfStudy,s2FieldsOfStudy,
publicationTypes,tldr`. Nested: `authors.name,authors.affiliations,citations.title,references.year`.
`tldr` is a one-sentence model summary (not for every paper). `openAccessPdf.url` can be imported
with `ingest_url` / `/import <url>`.

## Authors

| path | use |
|---|---|
| `/graph/v1/author/search?query=<name>&fields=name,affiliations,paperCount,citationCount,hIndex` | find an author |
| `/graph/v1/author/{authorId}?fields=...` | one author |
| `/graph/v1/author/{authorId}/papers?fields=title,year,citationCount&limit=100` | their papers |

## Habits

- Start with `paper/search` (or `search/match` for a known title), then follow `citations` /
  `references` for the trail. Keep `limit` small and `fields` to what you need.
- Cite papers by title, first author, year and DOI (from `externalIds`), and say when a claim rests on
  an abstract or tldr rather than the full text.
- To read a paper, import its `openAccessPdf.url` into the library and read the pages there.
