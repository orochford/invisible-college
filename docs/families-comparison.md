# Report families: Go against Python

**Status (29 November 2026, later): ported.** `families` (`--rebuild`, `--assign`, the listing) now runs in Go
(`internal/clijobs/stats_families_cmd.go`); the naming and store steps are ported with canned-reply parity, and a
rebuild writes the Go model file, which the reader panel uses whenever the run has one (`DIXIE_FAMILIES_GO=0`
forces the worker). The stored run 2 was built by Python: until the next rebuild, convert its joblib once (step 1
below) so `--assign` and the reader use Go; without the file, `--assign` places nothing and the reader asks the
worker. The comparison below is what the decision rested on.

## Summary

| question | answer |
|---|---|
| Same documents (words, fields) from the same reports? | **Yes, identical for all 123,999 reports** (98,817 describable). |
| Given Python's own saved model, does Go place reports the same way? | **Yes.** All 98,817 land in the same family; distances agree to 2e-6. The 4 reports placed after the build get the same rows (family, distance, typicality, flags). |
| ...and give the reader panel the same neighbours? | **Yes.** 1,993 of 2,000 sampled reports get exactly the same three. The other 7 are ties: equally similar reports in a different order. |
| Does a Go refit find the same families as a Python refit? | **As closely as Python agrees with itself.** The method is randomised, and two Python runs on the same data agree at ARI 0.58–0.59. Python against Go is 0.60–0.62. Go against Go is 0.62–0.63. |
| Speed, memory | Go fit 100–220 s, Python 60–110 s (sklearn's mini-batch k-means is quicker; Go runs full Lloyd iterations). Both use about 1 GB. |

**Recommendation: replace, in two steps.** (1) Now: switch the reader panel and `families --assign` to Go,
reading the *current* run's model converted to the Go format. The output is the same up to tie order, and nothing
is refitted. (2) Later, when the families are rebuilt anyway: port the naming and store steps, which are the only
parts left, and run `families --rebuild` in Go. Its families differ from the stored ones about as much as a
Python rebuild's would. The caveats are below.

## What Python does

`families.fit`: each report becomes words (summary; GEIPAN French mapped onto English through a lexicon; places,
institutions, directions, judgement words removed) plus field tokens (shape, part of day, duration, objects,
sensors). The words get TF-IDF (1–2-grams, min_df 5, max_df 0.4, 30k features, sublinear), then a randomised
TruncatedSVD to 100 dimensions, L2-normalised. The fields are an L2-normalised binary block added at weight 0.3, and
the whole vector is normalised again. Centres are fitted on every non-NUFORC report plus a 25,000-report random
sample of NUFORC (41,161 rows). k is chosen from 32/48/64/80/96 by silhouette on an 8,000-row sample.
`MiniBatchKMeans(k, n_init=5)` follows, then centres at cosine ≥ 0.9 are merged, every report goes to its nearest
centre, families are grouped into 14 kinds by average linkage, stability comes from two extra seeds, and the top
terms come from the centroids projected back. `mark` adds typicality, outliers (beyond median + 3 MAD),
"resembles explained" and the per-family statistics. The model names each family and kind. The saved joblib
holds the vectorisers, SVD, centres and every report's vector. The reader's "Report family" panel (worker
`/family-neighbours`) and `families --assign` (queued by the Go `process` chain) read that file.

## What Go does

- **Same:** documents (`famDocument` on the existing ports of `text_tokens`/`feature_tokens`), TF-IDF and fields
  (`internal/stats` vectorisers), the NUFORC sample (Python's `random.Random(42)`, so the same 41,161 rows),
  the merge, the nearest-centre step, the kinds, stability, top terms, the 2-D map, `mark` (with the stats JSON in
  Python's key order), `assign_new` and `similar_reports`.
- **Differs, because the method is randomised:**
  - The SVD is a randomised range finder with 5 power iterations and QR in place of LU. It spans the same
    subspace, but its random draws differ from sklearn's.
  - k-means uses the same seeding scheme: five greedy k-means++ seedings on a 12,288-row subset, best inertia
    kept. The best seeding is then run as full-batch Lloyd iterations, where sklearn runs mini-batches. The
    result has lower inertia and slightly higher silhouettes (below). Go's random numbers are not numpy's, so no
    run reproduces a Python seed.
- **Model file:** `<workspace>/models/families-<db>-run<N>.json.gz` (gzipped JSON with base64 float arrays,
  about 60 MB for today's run, as resemblance does with its own file). `scripts/families_model_to_go.py`
  converts a Python joblib to it, so the current run can be served without a refit.

## How the comparison was made

The real database was opened read-only (`default_transaction_read_only=on`; a write is checked to fail first). No
model was called. Python: `/tmp/claude-1000/families/py/ref.py` calls `families.fit`/`mark` in-process with seeds
42–46 (k by silhouette) and 42–44 at k=80, and exports and replays the saved run-2 model. Go: the gated test
`TestFamiliesCompareRealData` (`internal/clijobs/stats_families_compare_test.go`) ran the same seeds.
`py/analyse.py` compares everything against the stored run 2 (27 November, k=80, 98,813 reports). A refit family
gets a stored name when its best stored match has Jaccard ≥ 0.5; otherwise it is "new".

## 1. Same input, same model: exact

| check | result |
|---|---|
| documents (words + fields), all 123,999 reports | identical; 98,817 describable on both sides |
| vocabulary / fit rows | 26,137 terms, 41,161 fit rows on both sides |
| Python's run-2 model replayed in Go: family of each report | **98,817 of 98,817 the same** |
| distance to centre | max \|Δ\| 2.2e-6 (float32 arithmetic) |
| vectors | max \|Δ\| 5e-8 |
| reader neighbours (2,000 sampled reports, n=10) | overlap@3 0.9985, overlap@10 0.9995; the 7 reports that differ all differ among exactly tied similarities |
| the 4 reports placed later (`assigned_later`) | same family, distance, typicality, outlier and "resembles" for all 4 |

Throwaway-database parity (`TestFamiliesParity`): Python builds families on 700 synthetic reports with canned
names. The joblib is converted, then Python and Go place 120 new reports. Rows, flags, distances, typicality and
explained neighbours are identical, and so is the printed line. The reader neighbours are identical except where
similarities tie.

## 2. Refits: Go is as close to Python as Python is to itself

The method is randomised, so the baseline is Python against Python on today's data.

**k by silhouette** (what `--rebuild` does). Python chose 96, 95, 80, 64, 96 for seeds 42–46; Go chose 96, 80,
64, 95, 96. The silhouettes are nearly flat across k (0.100–0.112 for k ≥ 64 on both sides), so the choice of k is
itself unstable. The stored run had k=80.

Partition agreement (ARI = adjusted Rand index, NMI = normalised mutual information; mean [min–max]):

| | ARI | NMI |
|---|---|---|
| Python vs Python, 10 pairs (**baseline**) | 0.578 [0.484–0.666] | 0.692 [0.607–0.759] |
| Go vs Go, 10 pairs | 0.618 [0.503–0.713] | 0.735 [0.643–0.804] |
| **Python vs Go, 25 pairs** | **0.604 [0.517–0.699]** | **0.717 [0.639–0.771]** |
| stored run 2 vs Python today, 5 seeds | 0.607 [0.577–0.632] | 0.714 [0.681–0.744] |
| stored run 2 vs Go, 5 seeds | 0.612 [0.539–0.638] | 0.724 [0.667–0.752] |

**k fixed at 80** (like the stored run):

| | ARI | NMI |
|---|---|---|
| Python vs Python, 3 pairs | 0.589 [0.564–0.635] | 0.698 [0.679–0.735] |
| Go vs Go, 3 pairs | 0.634 [0.622–0.647] | 0.728 [0.721–0.737] |
| **Python vs Go, 9 pairs** | **0.616 [0.553–0.679]** | **0.719 [0.671–0.769]** |
| stored vs Python today | 0.599 | 0.702 |
| stored vs Go | 0.621 | 0.725 |

Python against Go sits inside Python's own seed-to-seed range, slightly above its mean. Go agrees with itself a
little more, because full-batch Lloyd is less noisy than mini-batches.

The fits' own stability measure (mean best Jaccard of each family against two extra seeds) is 0.52–0.61 for
Python and 0.58–0.69 for Go.

## 3. Per-family best match

For each of the 80 stored families: the mean, over refits, of its best Jaccard match in that refit.

| | mean | size-weighted | share of families ≥ 0.5 |
|---|---|---|---|
| Python today, k=80 (3 seeds) | 0.549 | 0.589 | 65% |
| Go, k=80 (3 seeds) | 0.576 | 0.615 | 66% |
| Python today, k by silhouette (5) | 0.571 | 0.604 | 69% |
| Go, k by silhouette (5) | 0.584 | 0.619 | 73% |

The 15 largest stored families (names as stored):

| size | stored family | kind | stored stability | Python k=80 | Go k=80 |
|---|---|---|---|---|---|
| 2,756 | famous historical cases and secondhand case summaries | Unidentified objects seen in the sky | 0.73 | 0.47 | 0.67 |
| 2,536 | objects crossing the sky in a single pass | unidentified lights in the sky | 0.77 | 0.88 | 0.89 |
| 2,499 | lights seen while watching the clear night sky | Unidentified objects seen in the sky | 0.60 | 0.73 | 0.69 |
| 2,238 | multiple objects flying together in the sky | Unidentified objects seen in the sky | 0.63 | 0.61 | 0.58 |
| 2,176 | single bright light hovering, moving, or vanishing in sky | unidentified lights in the sky | 0.76 | 0.82 | 0.66 |
| 2,154 | large triangular or chevron-shaped craft, described as 'craft' | Unidentified objects seen in the sky | 0.57 | 0.61 | 0.51 |
| 2,099 | single bright white light in the sky | unidentified lights in the sky | 0.75 | 0.66 | 0.84 |
| 2,014 | sightings from home, yard, or driveway | Unidentified objects seen in the sky | 0.63 | 0.69 | 0.74 |
| 1,947 | single unidentified object reported in fragmentary records | Unidentified objects seen in the sky | 0.53 | 0.55 | 0.53 |
| 1,919 | objects crossing high overhead at very high speed | Unidentified objects seen in the sky | 0.58 | 0.48 | 0.63 |
| 1,815 | star-like point of light moving, flickering or fading | distant lights in the sky | 0.74 | 0.78 | 0.80 |
| 1,757 | objects described by unusual named shapes (cone, teardrop, chevron, diamond) | Unidentified objects seen in the sky | 0.71 | 0.68 | 0.61 |
| 1,650 | orange or green fireballs with tails falling across sky | fireballs streaking across the sky | 0.86 | 0.89 | 0.89 |
| 1,572 | extremely fast moving lights or objects crossing sky | unidentified lights in the sky | 0.76 | 0.74 | 0.74 |
| 1,506 | flashing or strobing lights in the sky | unidentified lights in the sky | 0.50 | 0.78 | 0.80 |

Clear families (fireballs, single-pass crossings, star-like points) come back in every refit, Python or Go. Loose
ones (the "famous cases" catch-all, triangles, fragmentary records) move around on both sides.

**Names, without a model call.** Of a refit's families, the number whose best stored match has Jaccard ≥ 0.5 and so
keeps its stored name: Python k=80 55/51/53 of 80; Go k=80 52/54/54 of 80. With k by silhouette: Python 46–59, Go
41–66. The rest would go to the model on a real rebuild, on either side.

## 4. Lists: outliers and "resembles explained"

| | outliers ("fits no family") | "resembles explained" |
|---|---|---|
| stored run 2 | 702 | 49 |
| Python today k=80 (3 seeds) | 891–948 (Jaccard with stored 0.07–0.10) | 42–44 (Jaccard 0.77–0.79) |
| Go k=80 (3 seeds) | 714–1,041 (Jaccard 0.10–0.12) | 41–47 (Jaccard 0.68–0.80) |

The "resembles explained" review list is fairly stable on both sides. The outlier list is not stable even
within Python: it depends on each family's median distance and MAD, which change from fit to fit.

## 5. Placing new reports

- **With the stored model** (the switch's first step): identical (section 1).
- **With a Go model that never saw them.** Go was refitted on everything except the newest 2,000 describable
  reports (k=96, seed 42) and then placed those 2,000. Each held-out-fit family was mapped to the stored family
  most of its older members belong to. 69.9% then land in the stored family Python put them in. On the same test,
  refits that *had* seen the reports score 69.5% (Python, k by silhouette), 66.9% (Python k=80), 70.7% (Go) and
  68.0% (Go k=80). Placing an unseen report is as consistent as refitting with it.

## 6. The reader panel's neighbours

Overlap@k of a report's 3 (or 10) most similar reports in its own family, for 2,000 sampled reports, against the
neighbours the stored model gives today:

| | overlap@3 | overlap@10 |
|---|---|---|
| Go replaying the stored model | **0.9985** | **0.9995** |
| Python refit (k=80, 2 seeds) | 0.70 / 0.71 | 0.70 / 0.71 |
| Go refit (k=80, 3 seeds) | 0.70 / 0.72 / 0.71 | 0.71 / 0.73 / 0.70 |
| Python refit vs Python refit | 0.70 | 0.70 |
| Python refit vs Go refit | 0.72 | 0.72 |

A rebuild changes about 30% of the panel's neighbours, whichever language does it. Serving the current model
from Go changes none (up to ties).

## 7. Well-known cases

Each report's stored family, and whether a refit (seed 42, k=80) puts it in the refit family that matches that
stored family best. 197 reports from 12 cases:

| case | reports | Go refit keeps the family | Python refit keeps it | example (stored family) |
|---|---|---|---|---|
| Kenneth Arnold, 24 June 1947 | 38 | 35 | 36 | "flying saucers or discs seen in formation"; "multiple objects flying together in the sky" |
| Lubbock Lights, 1951 | 16 | 12 | 10 | "flashing or strobing lights in the sky"; "several witnesses reporting multiple lights or objects over minutes" |
| Washington DC, July 1952 | 23 | 17 | 17 | "objects seen in the early morning sky" (the radarscope report) |
| Socorro / Zamora, 1964 | 21 | 16 | 20 | "small white or red lights, small objects, small creatures"; "single unidentified object reported in fragmentary records" |
| Valensole, 1965 | 8 | 8 | 7 | "small white or red lights, small objects, small creatures" |
| Travis Walton, 1975 | 7 | 6 | 2 | "objects close to ground, landing traces, close encounters"; "lights or objects suddenly vanishing from the sky" |
| Rendlesham Forest, 1980 | 25 | 19 | 18 | "objects observed for several minutes before vanishing"; "famous historical cases and secondhand case summaries" |
| Trans-en-Provence, 1981 | 8 | 5 | 5 | "objects close to ground, landing traces, close encounters" |
| Belgian wave, 1989–90 | 11 | 8 | 7 | "several witnesses reporting multiple lights or objects over minutes"; "single steady red light in the sky" |
| Phoenix Lights, 1997 | 13 | 10 | 10 | "objects and lights moving slowly across the sky"; "objects seen near or crossing the moon" |
| Nimitz "Tic Tac", 2004 | 10 | 8 | 6 | "objects with stated size or altitude in feet" |
| Betty and Barney Hill, 1961 | 17 | 14 | 12 | "objects seen while driving home on roads" |
| **total** | **197** | **158 (80%)** | **150 (76%)** | |

(No Tinley Park or O'Hare report matched the queries.) The families describe *what is seen*, not the incident, so
the reports of one case are spread over several families. Those spreads are the same in the stored run, in a
Python refit and in a Go refit. Some examples of a report that moves:

- Phoenix, 13 March 1997, the Sky Harbor/Scottsdale report (stored "completely silent triangular craft, often low
  overhead"): both refits move it to "large black triangular or odd-shaped objects". The triangle families split
  differently on every run, and they do so in both languages.
- Phoenix, Sunny Slope report (same stored family): Go keeps it, while Python moves it to "large triangular or
  chevron-shaped craft, described as 'craft'".
- Travis Walton: Go keeps 6 of 7 in their stored families ("objects close to ground, landing traces, close
  encounters", "lights or objects suddenly vanishing from the sky"). In Python's seed-42 refit the "vanishing"
  family didn't come back, so 4 of those reports fall into new families and only 2 of 7 stay.

## Caveats

1. A rebuild in either language changes the families, their ids and about 30% of the reader's neighbours, and
   needs the model to name the families that don't match a stored one. Don't rebuild just to switch language.
2. Neighbour ties come out in a different, equally arbitrary order (numpy's argsort is unstable; Go keeps the
   model's order).
3. Not ported yet: the naming calls (`NAME_PROMPT`, `GROUP_PROMPT`) and `store`/`save_model`. `families --rebuild`
   and the listing stay in Python until they are, done like the flaps and communities naming (`Env.complete`,
   `retry`, prompts verbatim, canned-reply parity).
4. The Go server loads the model file (about 60 MB gzipped, about 75 MB in memory) on the first reader request
   with the switch on, which takes about 6 s, and reloads it when the file changes.

## Switching (when approved)

1. Convert the current run's model (reads the joblib, writes only the output file):
   `.venv/bin/python scripts/families_model_to_go.py ~/.cache/dixie/families/dixie-run2.joblib ~/dixie-workspace/models/families-dixie-run2.json.gz`
   (likewise for other profiles' databases that have families).
2. Set `DIXIE_FAMILIES_GO=1` in the Go server's environment and restart it. The reader's "Report family" panel
   then reads the Go file. Without the file the panel shows no families, as it does today when the worker has no
   model.
3. To move `families --assign` as well: register the command in Go for `--assign` only (`famAssignNew` exists and
   passes parity), and let the `process` chain call it directly instead of queuing a Python job (`assignFamilies`
   in `process.go`).
4. Rollback: unset `DIXIE_FAMILIES_GO`. Nothing is written to the database by steps 1–2.

## Files

- `internal/stats/cluster.go` (+ `cluster_test.go`): dense helpers, sparse transpose/products, randomised truncated
  SVD, k-means (k-means++ seeding as MiniBatchKMeans, then Lloyd), silhouette, average linkage on cosine, PCA.
  Tested against sklearn values and an exact SVD. The vectoriser now interns terms (same output, less memory).
- `internal/clijobs/stats_families.go`: documents, fit, marks, model file, `FamPlace`/`famAssignNew`,
  `FamNeighbours` (not registered).
- `internal/clijobs/stats_families_test.go`: parity on throwaway databases (synthetic; a real sample with
  `DIXIE_PARITY_SOURCE`) and the model-file round trip. `stats_families_compare_test.go`: this comparison (gated).
- `internal/web/families_go.go` and three lines in `pages_reader.go`: the switch. `cmd/dixie/main.go`: one line
  wiring `web.FamilyNeighbours = clijobs.FamNeighbours`. `internal/web/pages_reader_test.go`:
  `TestReaderFamiliesGo`.
- `scripts/families_model_to_go.py`: joblib → Go model file.
- Results: `/tmp/claude-1000/families/` (`analysis.json`, `py_*.json`, `go_*.json`, `cmp_*.json`, `py/ref.py`,
  `py/analyse.py`).
