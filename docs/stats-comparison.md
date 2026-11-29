# Statistics jobs: Go against Python

**Status (29 November 2026): switched to Go.** Oliver approved replacing all three. `flaps`, `resemblance` and
`graph-communities` are registered in `internal/clijobs` (every mode, the model naming and the store step), so
queued jobs run in Go; Python's versions stay in `dixie/` but are no longer claimed. The parity tests on throwaway
databases are `internal/clijobs/stats_jobs_test.go` (see "After the switch" at the end). The read-only comparison
command (`dixie debug compare-stats`) was removed with the switch: it stood in for the model names by reusing
stored ones, which the real naming step replaces. This page is kept as the record of the decision.

Level 2 of the move to Go also has to cover the three jobs that lean on Python's numeric stack:
**graph-communities** (networkx), **flaps** (scipy) and **resemblance** (scikit-learn). Each has a Go version
now, but nothing is replaced yet: the Go versions are not registered as commands, so `clijobs.Route` still
sends these jobs to Python, and they never write to the tables. This page compares them with Python on the real
data (28 November 2026) so Oliver can decide.

**Recommendation in short**

| job | result | recommendation |
|---|---|---|
| flaps | identical: same 326 flaps, same reports, every stored field the same, p within 6e-14 | **replace** |
| resemblance | identical features and folds; probabilities within 0.013 (sklearn stops early); same family for 99.2% | **replace** |
| graph-communities | Go agrees with Python as closely as Python agrees with itself across seeds; brokers 9 of the top 10 | **replace with caveats** |

The model-naming steps, the store step and the command registration aren't ported yet (see the last section).

## How the comparison was made

- **Python**: `/tmp/claude-1000/stats/py/ref.py` calls each job's own functions in-process (`graph_analysis.load`,
  `louvain_communities` with seeds 0–9, `flaps.load/scan/describe`, `resemblance.load/train/score`) on an
  asyncpg pool opened with `default_transaction_read_only=on`. The script checks that a write fails before it
  starts. It never calls `build()` or `store()`, and never calls a model. The results are dumped to JSON. The
  stored runs (graph 7 Nov, flaps 7 Nov, resemblance 15 Nov) are older than today's data, so they are used only
  for the names, not as the baseline.
- **Go**: `dixie --profile invisible-college debug compare-stats JOB REF.json [OUTDIR]` (`cmd/dixie/comparestats.go`,
  `internal/clijobs/stats_compare.go`) runs the Go job on a read-only pool (it refuses to run otherwise), compares
  it with the dump, and writes `go_JOB.json` and `compare_JOB.json` to `/tmp/claude-1000/stats/`.
- **Naming without a model**: a Go community or flap takes the stored name of the stored group it overlaps most
  (Jaccard ≥ 0.5). Otherwise it is marked "unnamed (comparison)".
- Both sides read the same input. The Go loaders found exactly the same rows, nodes, edges, weights and
  exclusions as Python (checked item by item, below).

## Flaps: identical

Poisson is deterministic, and the scan is pure integer arithmetic until the expected count. So Go should
reproduce Python bit for bit, and it does.

| | Python | Go |
|---|---|---|
| reports with a full date and a precise place | 106,756 | 106,756 (same ids) |
| occupied cell-days | 100,486 | 100,486 |
| significant cell-days | 1,166 | 1,166 |
| flaps (50 km / 3 d) | 326 | 326 |
| sensitivity 25 km / 1 d, 100 km / 7 d | 243, 306 | 243, 306 |
| flaps with exactly the same reports | | **326 of 326** |
| expected count, centre (lat/lon) | | identical (difference 0) |
| p-value, relative difference | | max 5.7e-14, median 0 |
| place, places, dates, kind, sources, shapes, outcomes, explanations, incidents, documents, source-wide ratio, typical reports, typicality, examples | | identical in all 326 |
| coincidences (launches, Starlink, CNEOS fireballs, shower peaks, 4 July / New Year) | | identical in all 326 |
| time: load / scan / describe | 2.6 s / 8.0 s / 1.3 s | 2.4 s / 1.3 s / 0.4 s |

The largest flaps (the names are the stored model names, reused because the reports match):

| # | dates | place | reports | expected | p (Python) | p (Go) | kind | name (stored) |
|---|---|---|---|---|---|---|---|---|
| 1 | 2015-11-03 – 11-11 | San Diego, CA | 126 | 6.99 | 1.0957463769094e-108 | 1.0957463769093e-108 | single source | Lights over San Diego, California, 3–11 November 2015 |
| 2 | 2004-10-31 – 11-01 | Tinley Park, IL | 64 | 0.477 | 1.3107738728719e-110 | 1.3107738728719e-110 | single source | Three red lights over Tinley Park, Illinois, 31 October 2004 |
| 3 | 1997-03-13 – 03-22 | Phoenix, AZ | 60 | 0.681 | 5.866183162913e-93 | 5.866183162913e-93 | multi-source | Phoenix Lights, Arizona, 13–22 March 1997 |
| 4 | 2005-09-29 – 10-02 | Tinley Park, IL | 60 | 0.937 | 9.692375881247e-85 | 9.692375881247e-85 | single source | Red lights over Tinley Park, Illinois, 29 September 2005 |
| 5 | 2015-11-04 – 11-08 | San Jose, CA | 55 | 2.52 | 7.724207799297e-53 | 7.724207799297e-53 | single source | Lights over San Francisco Bay Area, 4–8 November 2015 |
| 6 | 2012-06-30 – 07-12 | Seattle, WA | 49 | 6.37 | 7.92159668073e-27 | 7.92159668073e-27 | single source | Orange fireballs over Seattle, Washington, late June–early July 2012 |
| 8 | 1997-07-05 – 07-06 | St. Louis, MO | 40 | 0.092 | 4.02185266667e-90 | 4.02185266667e-90 | single source | Blue lights over St. Louis, Missouri, 4–5 July 1997 |

The 7 November run found 312 flaps on older data. 312 of today's 326 overlap a stored flap enough to reuse its
name. The 14 others are new and would go to the model.

How it reaches bit-identical output: the Poisson tail is the regularised lower incomplete gamma
(`mathext.GammaIncReg(k, mu)`, equal to `scipy.stats.poisson.sf(k-1, mu)`; `1 - CDF` would lose every tail below
1e-16). Centroids use Python 3.12's compensated `sum()`. Counters keep `most_common`'s tie order, the union-find
replays Python's order, and rounding is Python's.

## Resemblance: identical up to the solver's tolerance

What Python really does: for every report with an outcome, a document is built from the description words
(families.py's French→English lexicon, place, judgement and direction words removed, then the words that name a
cause removed) plus field tokens (shape, part of day, duration, objects, sensors, sky-check flags, context flags,
country, decade, source). Labels are verdicts and explanation families, with classes under 25 reports merged into
"other". The words get `TfidfVectorizer(token_pattern=[a-z][a-z'-]+, ngram_range=(1,2), min_df=3, max_df=0.5,
max_features=20000, sublinear_tf=True)`, and the fields get a binary `CountVectorizer` with L2-normalised rows,
stacked. The model is `LogisticRegression(C=1, lbfgs, max_iter=3000)`, multinomial, with no class weights. It is
evaluated with 5-fold `GroupKFold` by incident (events) and leave-one-source-out. Out-of-fold probabilities are
used for any scored report that was in training. Neighbours are cosine top-3 among explained training reports of
the predicted family. The "mislabel" list holds reports with out-of-fold p(stated) < 0.15 and another class
above 0.5. There is no randomness: `random_state` does nothing for lbfgs. A refit on the same data gives the same
probabilities (max difference 0.0), so Python's run-to-run baseline is exact.

| | Python | Go |
|---|---|---|
| rows with an outcome | 23,030 | 23,030 |
| describable documents | 16,034 | 16,034; words and fields identical for **all 16,034** |
| training rows / labels | 12,901 | the same rows and labels in the same order (labels agree on all 16,034 documents) |
| features (vocabulary) | 11,915 | 11,915, the same terms in the same order |
| classes | 12 | the same 12 |
| folds | GroupKFold(5) | the same folds (sklearn's assignment rule replayed) |
| solver iterations (final fit) | 84 (stops at gradient 1e-4) | 156 (stops at gradient 1e-6) |
| final model, max \|Δp\| on the training rows | | 0.0129 |
| sklearn default against sklearn tol=1e-8 (Python against itself) | 0.0130 | |
| **Go against sklearn tol=1e-8** | | **0.00013** |
| out-of-fold, max \|Δp\| | | 0.0125 |
| same top class on the training rows | | 99.93% |
| grouped CV: accuracy, macro-F1, Brier, AUC explained-vs-unexplained | 0.790, 0.282, 0.076, 0.943 | 0.790, 0.281, 0.076, 0.943 |
| scored reports ("resembles") | 12,281 | 12,281, the same reports |
| same family | | 12,187 (99.2%) |
| \|Δp\| mean / median / max | | 0.00034 / 0.00015 / 0.0081 |
| Spearman of p (all), and within each family | | 0.99991; 0.998–1.000 |
| top-50 per family list, overlap | | 1.00 in 9 families, 0.98 in 2 |
| neighbours overlap@3 | | 0.916, **all** differences are ties or a different family (below) |
| "mislabel" list | 1,192 | 1,190; 1,188 in both, all with the same family; Spearman of p 0.99988 |
| time: train + score | 97 s + 23 s | 69 s + 15 s |

The two differences explained:

- **Probabilities.** Both sides minimise the same strictly convex objective (mean log-loss + ‖W‖²/(2Cn)), so
  there is one right answer. sklearn's default tolerance stops it about 0.013 short of that answer: sklearn with
  `tol=1e-8` moves just as far (0.0130) from its own default fit. Go converges tighter and lands 0.00013 from
  sklearn's tight fit, so the gap is sklearn's stopping rule, not a difference in the model. The 94 reports
  whose family differs are near-ties: each side's top probability differs by at most 0.0044 (median 0.0001), and
  all 94 are weak resemblances (p ≤ 0.29).
- **Neighbours.** Same vectors, so the similarities are the same. Of the 2,554 reports whose neighbour ids
  differ, 2,460 have exactly the same three similarity values (equally similar reports, such as retellings and
  catalogue duplicates, which numpy's unstable `argsort` orders arbitrarily, and Go orders by position). The other
  94 are the reports whose family differs.

The comparison also ran Go's model on Python's own documents, to separate the features from the model. The
numbers are the same as above, because the documents are identical.

## Graph-communities: as close as Python is to itself

What Python really does: the graph holds people, organisations and programmes (descriptions, catch-alls and
ambiguous short names are left out by `exclusion_reason`). Ties are weighted relations + distinct documents.
`louvain_communities(weight, resolution=1, seed=0)` makes the kept partition, and seeds 1–4 give "stability"
(the size-weighted mean of the best Jaccard overlap). `betweenness_centrality(k=500 sampled sources, distance
1/weight, seed 0)` and the participation coefficient pick the brokers ("bridge": top 1% betweenness, min 50, and
participation ≥ 0.3). The model names the 40 largest communities of 5 or more.

Go: `gonum/graph/community.Modularize` (Louvain, resolution 1), Newman modularity, Brandes betweenness on
1/weight from 500 sampled sources, and the same participation, roles, bridges, links and key documents.

Input: the same 11,488 nodes and 15,559 ties with the same weights, and the same 1,857 excluded entities. The Go
modularity formula gives networkx's values on Python's partitions to 3e-14, and gonum's own Q agrees.

Louvain is randomised in both, so the table compares 10 seeds of each:

| | Python (networkx), 10 seeds | Go (gonum), 10 seeds |
|---|---|---|
| communities | 1,082–1,088 (mean 1,085) | 1,078–1,088 (mean 1,084) |
| modularity | 0.7699–0.7739 (mean 0.7722) | 0.7714–0.7745 (mean 0.7730) |
| stability (seed 0 against seeds 1–4) | 0.636 | 0.663 |
| seed 0: largest sizes | 1013, 639, 397, 375, 353, 349, 344, 327, 308, 284 | 948, 649, 630, 599, 368, 339, 334, 333, 276, 268 |
| seed 0: communities of 2 / 3–4 / 5–49 / 50–199 / 200+ | 731 / 259 / 59 / 18 / 19 | 731 / 258 / 58 / 22 / 15 |
| Louvain, per run | 1.1 s | 0.57 s |
| betweenness | 42 s | 3.0 s |

Agreement between partitions (all pairs of seeds; ARI = adjusted Rand index, NMI = normalised mutual information):

| | ARI mean [min–max] | NMI mean [min–max] |
|---|---|---|
| Python against Python (45 pairs): **the baseline** | 0.610 [0.479–0.702] | 0.862 [0.827–0.881] |
| Go against Go (45 pairs) | 0.642 [0.547–0.741] | 0.871 [0.844–0.903] |
| **Python against Go (100 pairs)** | **0.629 [0.517–0.725]** | **0.868 [0.841–0.894]** |
| the same, on the giant component only (8,861 nodes): Python–Python / Go–Go / Python–Go | 0.602 / 0.635 / 0.622 | 0.752 / 0.769 / 0.762 |

Python against Go sits inside Python's own seed-to-seed range, above its mean. (The many 2–4 node islands agree
trivially, which is why the giant component is shown separately: the conclusion is the same.)

The 20 largest Python communities (seed 0), their best Go match, and the same overlap measured between Python
seeds:

| # | size | top members (Python) | Go seed 0: size | Jaccard | mean over 10 Go seeds | mean over 9 other Python seeds |
|---|---|---|---|---|---|---|
| 1 | 1013 | U.S. Air Force, Dr Hynek, Project Blue Book | 948 | 0.61 | 0.62 | 0.62 |
| 2 | 639 | J. Vallee, Janine, Tyler | 630 | 0.79 | 0.61 | 0.60 |
| 3 | 397 | CIA WASHDC, 17th District OSI, MJ-12 | 368 | 0.73 | 0.77 | 0.75 |
| 4 | 375 | Luis Elizondo, DIA WASHDC, AAWSAP | 649 | 0.38 | 0.45 | 0.40 |
| 5 | 353 | BAASS, MUFON, NIDS | 649 | 0.31 | 0.59 | 0.46 |
| 6 | 349 | NICAP, Donald Keyhoe, Mexican Congress | 268 | 0.55 | 0.55 | 0.64 |
| 7 | 344 | Edward U. Condon, Philippe Klass, George C. McDonald | 599 | 0.42 | 0.53 | 0.51 |
| 8 | 327 | NASA, State Department, Cooper | 333 | 0.85 | 0.78 | 0.70 |
| 9 | 308 | George Adamski, George Hunt Williamson, Harold C. Miller | 263 | 0.39 | 0.48 | 0.51 |
| 10 | 284 | Air Force, USCENTCOM MacDill AFB, ACC | 143 | 0.16 | 0.18 | 0.17 |
| 11 | 274 | F.B.I., John Edgar Hoover, Internal Security Section | 258 | 0.81 | 0.79 | 0.78 |
| 12 | 261 | GEPAN, CNES, GEPAN (full name) | 339 | 0.66 | 0.74 | 0.77 |
| 13 | 242 | Luftwaffe, Robert Miethe, Rudolf Schriever | 334 | 0.66 | 0.78 | 0.69 |
| 14 | 229 | U.S. Navy, Delbert C. Newhouse, M. K. Jessup | 184 | 0.63 | 0.67 | 0.67 |
| 15 | 226 | APRO, Travis Walton, Coral Lorenzen | 184 | 0.79 | 0.74 | 0.65 |
| 16 | 221 | U.S. Army, Air Force Intelligence Systems Panel, AEC | 257 | 0.73 | 0.37 | 0.32 |
| 17 | 218 | Australian Air Force, Gray Barker, Bill Chalker | 177 | 0.43 | 0.51 | 0.49 |
| 18 | 213 | John O'Mara, Brazilian Air Force, Col. Hollanda Lima | 123 | 0.42 | 0.55 | 0.51 |
| 19 | 201 | McCoy Howard M, 415th Night Fighter Squadron, Air Ministry | 220 | 0.22 | 0.40 | 0.35 |
| 20 | 172 | Soviets, President Eisenhower, LCS | 195 | 0.84 | 0.68 | 0.61 |
| | | **mean** | | 0.57 | **0.59** | **0.56** |

Averaged over seeds, Go's best match is at least as close as another Python seed's for 17 of the 20 communities.

**A big community, example.** Python's largest (1,013 members) and Go's largest (948) share 744 members: U.S. Air
Force, Project Blue Book, ATIC, Air Materiel Command, Project SIGN, Ruppelt, Project GRUDGE. Python's run also
pulls in Dr Hynek's circle (CUFOS, Fred Beckman, the "Invisible College", Lonnie Zamora, University of
Chicago). Go's seed 0 puts that circle with Condon and Klass (165 of the 269 Python-only members), and adds
NORAD and the Panel of Scientific Consultants. This is the instability Louvain has anyway: across Python's 10
seeds Dr Hynek sits with the U.S. Air Force in 3, with Condon in 2 and with Vallée in 4.

**Names.** 25 of the 40 communities the model would name overlap a stored community (7 November) enough
(Jaccard ≥ 0.5) to reuse its name. Examples: "U.S. Air Force UFO investigation programs" (0.81), "Jacques
Vallee's scientific research network" (0.79), "Nazi Germany flying-disc legends and wartime aviation" (0.85),
"CIA and the Robertson Panel" (0.63). The rest are "unnamed (comparison)" and would go to the model.

**Brokers.** Betweenness is sampled from 500 random sources on both sides, and the samples differ. Still, the
Spearman correlation of betweenness over all nodes is 0.973. Of the bridges, 62 are common (Python 97, Go 88),
and 9 of the top 10 are the same: U.S. Air Force, Dr Hynek, J. Vallee, Project Blue Book, Air Force, F.B.I.,
NICAP, NASA, CIA WASHDC. Python's tenth is Luis Elizondo, Go's is BAASS.

## What is not ported yet (needed before replacing)

- **The model calls.** `name_communities` and `name_flaps` would use `Env.complete` / `retry` / `jsonObject`
  (`internal/clijobs/llmcall.go`) with the prompts copied verbatim, like the other ported commands. The
  comparison deliberately doesn't call a model.
- **The store step and the command.** The rows `store()` / `build()` write (`graph_community_runs`,
  `graph_communities`, `entity_community`, `flap_runs`, `flaps`, `flap_reports`, `resemblance_runs`,
  `resemblance_scores`) are computed with the same keys but not written. Registering `graph-communities`,
  `flaps` and `resemblance` in `clijobs` (with `cli.build_parser`'s options) is what moves them, and should be
  done only after a parity test on a throwaway database.
- **`resemblance --rescore`** reads a pickled sklearn model. Go would need its own model file (vocabulary, idf,
  coefficients as JSON) and a first `--train` in Go.
- **Caveats to keep in mind.** (1) If the vocabulary ever passes 20,000 terms, which terms survive the cap among
  equal counts is arbitrary in numpy (unstable sort) and alphabetical in Go; today's vocabulary is 11,915, so
  this doesn't arise. (2) Neighbours tied on similarity come out in a different, equally arbitrary order. (3)
  Communities and brokers change from run to run in both implementations. A Go run won't reproduce Python's
  stored community ids, and nobody should expect it to.

## Files

- `internal/stats/`: Louvain wrapper, modularity, ARI/NMI/Jaccard, sampled Brandes betweenness, Poisson tail,
  Python's `sum`, TF-IDF and count vectorisers, multinomial logistic regression (gonum L-BFGS), GroupKFold,
  macro-F1, AUC and Spearman, with tests against scikit-learn/scipy values (`stats_test.go`).
- `internal/clijobs/stats_graph.go`, `stats_flaps.go`, `stats_features.go`, `stats_resemblance.go`: the three
  jobs (not registered). `stats_compare.go`: the comparison. `stats_features_test.go`: the facet normalisers
  and documents against Python's output.
- `cmd/dixie/comparestats.go`: `dixie debug compare-stats`, plus one dispatch line in `cmd/dixie/main.go`.
- Results: `/tmp/claude-1000/stats/{py,go,compare}_*.json`. Python harness: `/tmp/claude-1000/stats/py/ref.py`
  and `tight.py`.

## After the switch (29 November 2026)

What was ported to finish the move:

- **flaps**: every option (`--rebuild`, `--eps-km`, `--eps-days`, `--no-names`, `--model`) and the listing; the
  naming (`NAME_PROMPT` verbatim, alias `small`, temperature 0, 4000 tokens, usage kind `flaps`, 4 calls at a
  time, `llm._retry(3, 10)`, no fallback model: a flap the model doesn't name is named by place and date and says
  why); the store (`flap_runs`, `flaps`, `flap_reports`, newest three runs kept).
- **graph-communities**: `--types`, `--rebuild`, `--no-names`, `--model` and the overview it prints; the naming
  (the first 40 communities of 5 or more, 8 to a call, 12000 tokens, usage kind `graph_communities`; a failed call
  leaves its communities unnamed and prints the error type); the store (`graph_community_runs`, `graph_communities`,
  `entity_community`, method `louvain`, newest three kept). `params` gains one key, `implementation`.
- **resemblance**: `--train`, `--score` (Python's `rescore`) and the listing; the store (`resemblance_runs`,
  `resemblance_scores` replaced, newest three runs kept), with `top_features` and `neighbours` in Python's shape.
  `params` gains `implementation`; `model_version` stays `lr-1`.
- **The model file.** Only `resemblance --score` read Python's pickle (`<workspace>/models/resemblance-lr-1-runN.pkl`;
  the worker's `/family-neighbours` and the reader use the families' joblib file, not this one). Go writes its own
  next to it: `resemblance-lr-1-runN.json.gz`, gzipped JSON with the vectorisers (token pattern, n-grams, limits,
  vocabulary, idf), the feature names, the classes and the coefficients and intercepts (shortest round-trip
  floats, so a reload predicts exactly what the fitted model did). `--score` uses the newest run's Go file; on a
  run trained by Python it says "no saved model: run `resemblance --train` first", as Python does without a pickle.

Parity, on throwaway databases (`internal/clijobs/stats_jobs_test.go`; the real-data tests copy a sample read-only
from `DIXIE_PARITY_SOURCE`):

| test | data | result |
|---|---|---|
| flaps | synthetic (4 bursts, 843 reports), 4 option sets | identical lines, rows, `llm_usage`, job results, listing |
| flaps | real: 7,059 reports around San Diego, Phoenix, Seattle, Tinley Park | 36 and 30 flaps, all identical |
| graph-communities | six cliques with brokers and exclusions, 3 option sets | identical lines and rows (betweenness included) |
| graph-communities | real: 9,291 entities, 13,686 relations from 400 documents | same graph and exclusions; 887 vs 891 communities, modularity 0.804 vs 0.803, NMI 0.885, ARI 0.620; bridges 68 vs 57 (41 common) |
| resemblance | real: 2,165 reports, 12 classes of 82–160, 150 held back for `--score` | same rows scored; same family 99.8%; \|Δp\| mean 0.0005, max 0.003; features 0.998, neighbours 0.94; importances identical; mislabels 15 vs 14; `--score` the same 550 reports |

The comparison command (`dixie debug compare-stats`, `cmd/dixie/comparestats.go`, `internal/clijobs/stats_compare.go`)
was removed; the files listed under "Files" above for it no longer exist.
