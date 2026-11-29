# Cryptozoology (the Bestiary research area)

The research area `cryptozoology` ("BESTIARY", database `dixie_crypto`) has the modules `core`, `sightings` and
`creatures`. It has neither `sky` nor `uap-stats` (report families, resemblance and flaps, which are tuned on UAP
reports). Phases 1 and 2 are built; phase 3 is below.

## Phase 1: what is built

- **Profile:** `profiles/cryptozoology/profile.toml`. `dixie serve` creates and migrates `dixie_crypto` like any
  other area, then adds the starter register.
- **Register:** `migrations/0007_creatures.sql` adds three tables:
  - `creatures`: names, aliases, regional names (JSON with region and language), category, described appearance,
    first record (text, year and an *uncertain* flag), first source, regions, folklore origin, tradition, status
    and status notes, and `entity_id`;
  - `creature_sightings`: the report links, the counterpart of `event_sightings`;
  - `creature_reports`: the creature fields of a sighting that the `sightings` table has no column for.

  The code is in `internal/creatures`. Categories: hominid, lake/sea monster, flying, feline, canid, reptile,
  other. Statuses: unconfirmed, folklore, extinct with survival claimed, identified, hoax, confirmed.
- **Graph:** each creature has an entity of type `creature`. Its `attrs.creature_id` points back to the register
  row, and the graph entity page links to the register entry. In an area with the module the extraction prompt
  gets the type `creature` and one rule for it (`graph_creatures.go`), and an extracted name that matches the
  register lands on the register's node: any name inside a `creature` entity, an exact name or alias for a
  `concept` or `artifact` (so "Yeti expedition of 1951" stays an event). Elsewhere the prompt is Python's, byte
  for byte (`TestGraphUAPPromptUnchanged`). `dixie job creature-graph [--dry-run] [--types concept,artifact,creature]`
  merges older nodes that exactly match a register name into the register's node with the graph merge.
- **Pages:** `/creatures` lists the register, with filters for category, status, words and region.
  `/creatures/{id}` shows a profile, a map and a timeline of the linked reports, a reports table and the sources.
  The menu entry and the routes belong to the creatures module.
- **Extraction:** `internal/clijobs/sightings_creatures.go` adds a creature-report prompt, used when
  `Env.Creatures` is set (only in areas with the module). It asks for these fields: creature (matched to the
  register list given in the prompt), size, gait, colour, distance, duration, light, habitat, witness count,
  evidence and outcome.
  - Shared fields go to `sightings`: colour, animal count, behaviour, outcome and explanation.
  - The other fields go to `creature_reports`.
  - A name that matches a register name, alias or regional name is linked with basis `extracted`.

  The UAP prompt is unchanged. A test pins its SHA-256 and checks the prompt is built exactly as before.
- **Agents:** curator (a sceptical zoologist and archivist, using evidence tiers from primary record to folklore),
  naturalist, folklorist, statistician and copyist. The preset `creatures` is `agent.GoPresets`, which is kept
  apart from the Python-mirrored `agent.Presets`.
- **Tools:** `internal/tools/creatures` has `creature_search`, `creature_get` and `creature_link`. Only
  `creature_link` asks for approval. They are Go-only and gated by the module.
- **Seed:** `internal/creatures/seed_creatures.json` holds 15 creatures. It is applied once per seed version, and
  a row deleted by hand is not put back.

### Phase 1's open ends, closed

- **Reprocessing** (a redo, `sightings --reprocess`, `sighting_reprocess`) keeps the links whose basis isn't
  `extracted` (`sightings_links.go`): they move to the new row of the same report (same quote, or same page, no
  different place and a summary at least 0.55 alike), or the old row comes back with its creature-report fields
  and all its links.
- **News:** with the module, `news.process` (and `news score|sightings`) scores and classifies with creature
  prompts (`newsScorePromptCreatures`, `newsClassifyPromptCreatures`); the UAP prompts are pinned by SHA-256
  (`news_creatures_test.go`). `news.sightings` skips sky checks without the sky module and families without
  `uap-stats`.
- **Graph:** see above.
- **Report families, resemblance and flaps** are the `uap-stats` module, which only Invisible College has: their
  routes, menu entries and commands are off in the Bestiary, and the import chain doesn't place reports in
  families there. `TestUAPAreaKeepsEverything` pins what the UAP area shows (routes, menu, commands, kinds,
  schedules, presets, tools) to what it had before the move.

## Phase 2: the known-animal check and habitat context (built)

What is built (migration `0009_creatures_known_animals_habitat.sql`):

- **`dixie job knownanimals`** (`--sighting N`, `--limit 50`, `--redo`, `--radius 50`, `--offline`, `--cache-mb 100`,
  `--iucn DIR`): for each report with a place and no check, the categories (its register creatures, else words
  such as "black cat"), the look-alike table (`internal/creatures/lookalikes.json`, version 1, to be reviewed),
  and GBIF occurrence facet counts (`internal/gbif`) of the table's taxa within 5, 15 and R km, in the report's
  month ±1 and in any month, and at 2R for wide-ranging animals. Weight = prior × (0.35 + 0.65 × records weight) ×
  nearness; rows that are not taxa (people, objects, escapes) are listed from the table at half their prior. Stored
  in `report_checks` (categories, months, light, datasets with titles and licences, records by licence, the GBIF
  citation) and `report_candidates`. GBIF is asked through a disk cache (`<workspace>/cache/gbif`, bounded), one
  request a second, with the User-Agent `dixie-flatline/0.1 (personal research tool)`.
- **Light:** sun altitude and moon phase and altitude from `internal/sky`, only if `de421.bsp` is already on the
  machine (the time-zone file likewise, else the nautical offset). Context only.
- **IUCN:** not fetched, not shipped. Range shapefiles the user downloads with their own account can go in
  `<workspace>/geo/local/iucn/`; candidates are then marked inside or outside the ranges.
- **`dixie job habitat`** (`--sighting`, `--limit`, `--redo`, `--offline`, `--cache-mb 300`, `--min-free-mb 1024`,
  `--water-km 3`, `--geo-dir`): `internal/geo` with a pure-Go GeoTIFF reader (`internal/geo/geotiff`: TIFF and
  BigTIFF, tiles and strips, none/LZW/Deflate/PackBits, predictors 1-3). ESA WorldCover and ETOPO 2022 are read
  by HTTP range requests (64 KB chunks: the header and the blocks that hold the points, never the file); a GHSL
  1 km tile is a zip of 1-2 MB, downloaded once and its GeoTIFF kept in the cache. Fields: land cover, distance to
  WorldCover's permanent water (up to 3 km; streams narrower than ~10 m are missed; HydroSHEDS is not used until
  its licence is read), tree share within 500 m, elevation, people per km² (2020), and protected-area membership
  from the user's own WDPA shapefiles in `<geo>/local/wdpa/` (yes/no and the name only). The user's GeoTIFFs in
  `<geo>/local/{landcover,elevation,population}` win over the remote ones. Every write checks free disk first;
  the cache is evicted oldest first past its bound.
- **Pages:** `/creatures/report/<sighting id>` (the report, its possible misidentifications with records, sources,
  licences and citation, the light, the habitat with attributions); the creature page sums them and links each
  report's check. **Tool:** `creature_candidates` (by report or by creature), in the `creatures` preset.

The design below is kept for reference.

### Known-animal check per report

**Goal:** for each report with a place and a date, list the local species that could account for it, so the
curator and naturalist start from known animals.

1. **Candidate species.** The source is GBIF occurrences within R km of the report (default 50 km, wider for
   rare large animals), filtered to vertebrate classes and the size class the report gives. The result is
   weighted by:
   - the number of records near the place;
   - season (month ±1);
   - a look-alike table per creature category. For example:
     - hominid: *Ursus americanus*, *U. arctos*, *Helarctos malayanus*, standing deer, people;
     - lake monster: *Lutra* and *Lontra*, *Castor*, *Acipenser*, *Anguilla*, *Phoca*, swimming cervids;
     - flying: *Grus canadensis*, *Strix*, *Bubo*, *Ardea*;
     - big cat: *Lynx*, *Puma*, domestic cats, black dogs;
     - canid: coyotes and foxes with mange.
2. **Ranges.** IUCN range polygons answer "is this species' range here at all", which point records can miss
   where sampling is thin. This step is optional because of the licence (below).
3. **Output.** A table `report_candidates(sighting_id, taxon_key, name, score, basis, n_records, nearest_km)`,
   built by a job `creatures check` and shown on the case card and the creature page as a misidentification list.
   It is a list of candidates, never a verdict. A tool `known_animals(sighting_id)` would give the naturalist the
   same list.
4. **Weather and light.** Moon phase and altitude and sun altitude for the report's place and time, from the Go
   ephemeris already in `internal/sky`. This is pure computation with no data download, so it can be shared
   without turning on the sky module. Historical weather could come from Open-Meteo's archive API, which needs a
   licence check before use.

### Data: size, download and licence

What was checked on 2026-11-29 from the providers' own pages is marked *checked*; anything else is *unverified*,
to be confirmed before an import.

| Source | Use | Licence and terms | Size and download | Offline approach |
|---|---|---|---|---|
| **GBIF occurrences** | local species | *Checked:* a download through the API needs a GBIF account and returns a DOI to cite. The AWS open-data registry lists the monthly snapshot as "CC-BY-NC under the GBIF terms of use". *Unverified:* each dataset carries its own licence (CC0, CC BY or CC BY-NC); gbif.org's terms pages refused automated reading. | Full snapshot: hundreds of GB of Parquet (size not stated on the page). A per-region, per-class download is MB to a few GB. | Download per area of interest (bounding box plus taxa) through the API, keep the DOI, store a reduced table `gbif_occ(taxon_key, lat, lon, month, year, dataset_key, licence)` in the area's DB. Drop CC BY-NC datasets if the install is ever used commercially. Cite the download DOI on every page that uses it. |
| **IUCN Red List range maps** | range presence | *Unverified* (iucnredlist.org refused automated reading). IUCN's spatial data is generally under its own terms: account required, non-commercial, no redistribution. Treat it as restrictive. | Shapefiles by taxonomic group, a few GB for mammals. | Optional, local only. The user downloads it with their own account, and Dixie only reads it. Never ship it in a starter pack. GBIF density is the default. |
| **Moon and sun** | light | Computation only | none | `internal/sky` ephemeris |

### Habitat context per report

Fields for each report: distance to water (river and lake), forest cover, elevation, population density, and
whether the point is in a protected area. They go in a `report_habitat(sighting_id, ...)` table filled by a job,
plus a habitat block on the case card. The naturalist uses them, and the statistician can ask questions such as
"share of reports within 1 km of a road or water".

| Need | Candidate | Licence | Notes |
|---|---|---|---|
| Water | HydroSHEDS (HydroRIVERS, HydroLAKES) | *Checked:* the product page says the core data is "freely available for scientific, educational and commercial use". The website's own terms are personal and non-commercial. The full licence is in the technical PDF, which was not read. | A few GB worldwide. Clip to regions. |
| Water, roads | OpenStreetMap extracts (Geofabrik) | ODbL (well known: share-alike for derived databases, attribution). *Unverified here.* | Per-country extracts. Keep the derived distances and cite OSM. |
| Forest and land cover | ESA WorldCover 10 m | *Checked:* CC BY 4.0, "free of charge, without restriction of use". Attribution: "© ESA WorldCover project [year] / Contains modified Copernicus Sentinel data ([year]) processed by ESA WorldCover consortium", plus the Zenodo DOI. | *Checked:* about 117 GB worldwide (AWS S3, no sign-in, or Zenodo). Fetch only the tiles that hold reports, then sample points. |
| Forest change | Hansen Global Forest Change | CC BY 4.0 (*unverified here*) | Tiles. Optional. |
| Elevation | Copernicus DEM GLO-30 | *Unresolved:* the DEM's own licence page could not be read. The Copernicus Data Space "other contents" terms are non-commercial with no redistribution, but do not name the DEM. | Alternatives with clear terms: SRTM (NASA, public domain) or GMTED2010 or ETOPO 2022 (US government, public domain). *Unverified here.* Prefer these until the GLO-30 licence is read. |
| Population density | GHSL population grid | *Checked:* CC BY 4.0. Cite the GHSL paper (Pesaresi et al. 2024, doi 10.1080/17538947.2024.2390454); a bare website citation is not accepted. | Per tile or one file. 1 km grids are small. |
| Population density (alternative) | WorldPop | CC BY 4.0 (*unverified here*) | |
| Protected areas | WDPA / Protected Planet | *Checked:* UNEP-WCMC's own terms. No redistribution, including through apps that let users download. Commercial use only with written permission. A set citation with the month and year of the version is required. | Local lookups only, from a file the user downloads. Store a yes/no and the area's name per report, never the polygons. Ship nothing. |

**Offline approach for all of these:** a job reads the raster or vector files from a local data folder
(`~/dixie-workspace/geo/`), samples only the report points, and stores per-report numbers with the dataset name,
version and licence. Pages show the attribution under the habitat block. A starter pack may carry the per-report
numbers from CC BY sources with attribution. It never carries the source files themselves, WDPA or IUCN.

## Phase 3: evidence, extinct species, folklore (built) and seed sources

Built on 2026-11-29. Tables in `migrations/0010_creatures_evidence_folklore.sql`; code in `internal/creatures`
(`evidence.go`, `folklore.go`), `internal/clijobs/creaturestory.go`, `internal/web/pages_evidence.go` and
`internal/tools/creatures/evidence.go`. Everything belongs to the creatures module: routes `/evidence` and
`/evidence/`, the menu entry `evidence`, the tools below and the presets `evidence` and `folklore`.

### Physical evidence register

- `evidence_items`: kind (footprint, cast, hair, dna, scat, photo, video, audio, specimen, other), title,
  description, creature, collected on (text, year, *uncertain*), place (and lat/lon), collected by, held by now,
  catalogue number, length and width in cm, other measurements, dermal ridges, status, identified as, hoax source,
  status notes. Status: unexamined, inconclusive, misidentified (needs *identified as*), hoax (needs its source),
  unknown after examination. The checks are in `EvidenceItem.Check`.
- `evidence_reports` (item to sighting reports), `evidence_custody` (date, action collected / transferred / sampled /
  returned / lost / other, from, to, note, document and page), `evidence_tests` (lab, method, date, result, identified
  as, published reference, document and page) and `evidence_sources` (library documents and pages attached to the
  item as a whole). Every step can cite a library page.
- An item with a chain of custody and a test with a report (a library document or a published reference) is
  **tier 1**, the curator's primary record (`EvidenceDetail.Tier`).
- Pages: `/evidence` (filters: words, kind, status, creature), `/evidence/new`, `/evidence/<id>` and
  `/evidence/<id>/edit`. Writes are POSTs through `postGuard` (the token and this site's own Origin/Referer):
  add or save an item, add a custody step, test, document or report link, remove one, delete the item (with a
  confirm box). Each creature page has an evidence section.
- Tools: `evidence_search`, `evidence_get`, `evidence_add` (asks for approval; `step` = item, custody, test, document
  or report).

### Extinct and rediscovered species reference

Table `rediscoveries` (common name, taxon, kind, animal group, the register categories it compares with, regions,
when and by whom declared extinct or unknown, when and by whom rediscovered or described, *dates uncertain*,
summary, source). Kinds: rediscovered; rediscovered, since lost; rediscovery claimed; new to Western science; not
rediscovered (the contrast case). The seed `seed_rediscoveries.json` has 18 cases: coelacanth, takahē, mountain
pygmy possum, Lord Howe Island stick insect, La Palma giant lizard (claimed, doubtful), Bermuda petrel, Javan
rhinoceros in Vietnam (since lost), okapi, giant panda, thylacine (not rediscovered), mountain gorilla, Komodo
dragon, saola, Chacoan peccary, megamouth shark, Laotian rock rat, Bulmer's fruit bat and the New Guinea highland
wild dog. Each was checked against the English Wikipedia article on 2026-11-29. A source names the published paper
where the article cites one; "Wikipedia (read 2026-11-29)" says the primary record was not read, and "not checked"
marks what the article did not state.

Page `/creatures/rediscoveries` (filter by kind). Each creature page has a "comparable cases" box: the cases listed
for its category or sharing a region (substring match either way), best first (`creatures.Comparables`).

### Folklore layer

- `creature_traditions`: creature, people (the culture whose tradition it is), region, language, the names used,
  a summary of the tradition on its own terms, an *identification note* (when tying it to the modern cryptid is an
  outsider's reading or contested), source texts, a library document and page, when first written down, and the
  tier (tradition or historical account; a modern sighting is refused, since it belongs in the sightings table).
  The seed `seed_traditions.json` (Sásq'ets, N'ha-a-itk, bunyip, Meh-teh/Migoi, each-uisge) only restates facts
  already in the creature seed.
- Report tiers: `creature_sightings.tier` (tradition, historical account, modern sighting; NULL = not graded). It is
  shown and set on each report row of a creature page (POST `/creatures/<id>/tier`).
- "How the story travelled": `clijobs.CreatureStory` lists every attestation (traditions; linked reports grouped by
  document, dated by publication year; documents behind the creature's evidence), undated oral tradition first,
  and runs the claim-lineage engine (`clCitationEdges`, `clAnalyse`) over their documents: which cites which, and
  which cite none of the others. The page gets it through `creatures.StoryBuilder` (internal/web can't import
  clijobs: its tests import web).
- Tools for the folklorist: `tradition_search` (with `timeline=true` and a creature: the story) and `tradition_add`
  (asks for approval).

### Seeding and agents

`dixie serve` runs `creatures.SeedReference` after `creatures.Seed` in an area with the module (once per seed
version; rows deleted by hand are not put back), and `creatures.UpgradeAgentTools` once, which gives agents seeded
before phase 3 the evidence and folklore tools their `profile.toml` now lists.

### Seed sources

Terms below are recorded as checked on 2026-11-29 or marked unverified. Nothing here is imported until its terms
allow it.

| Source | Content | Terms | Proposal |
|---|---|---|---|
| **BFRO** (bfro.net) | Report database (US and Canada), classes A, B and C | *Checked:* only "Copyright © 2025 BFRO.net", with no reuse licence. | **Do not import or scrape.** Ask BFRO for permission, or link out per report. A user may import reports they are allowed to use into their own library, which is never shipped. |
| **TidyTuesday 2022-09-13 Bigfoot** | BFRO reports via Data.World | *Checked:* the readme names BFRO via Data.World as the source and states no licence. | Same as BFRO: no import without BFRO's permission. |
| Chronicling America (Library of Congress) | US newspapers to 1963 | *Unverified* (the pages refused automated reading). Generally described as free to use, with copyright for post-1929 items unclear. | Good for historical reports (Jersey Devil 1909, sea serpents). Confirm the rights statement, then import per article with the LoC citation. |
| Trove (National Library of Australia) | Australian newspapers (yowie, bunyip, thylacine) | *Unverified* (behind a bot challenge). The API needs a key and has its own terms. | Confirm the API terms, then import per article. Out-of-copyright articles only. |
| Papers Past (NZ), Delpher (NL, for Dutch colonial orang pendek reports) | Historical newspapers | *Unverified* | Same approach, after a terms check. |
| Biodiversity Heritage Library | Natural-history literature (Pontoppidan, Steenstrup, early descriptions) | Many items public domain or CC. *Unverified here.* | Import per item with its own rights statement. |
| Journals (*Cryptozoology*, ISC 1982–96; *Journal of Scientific Exploration*) and books (Heuvelmans, Coleman, Shuker, Radford) | Secondary literature | Copyrighted | The user's own library only. Never shipped, by the same rule as the UFO books. |
| Wikipedia and Wikidata | Names, dates, cross-references | CC BY-SA and CC0 (well known) | Wikidata for alias and identifier enrichment through `enrich_entity` (already built). Wikipedia text is not imported. |
| GBIF and IUCN | Phase 2 | See above | See above |
| Regional newspapers and feeds | Current reports | Per publisher | News feeds with a creature classifier (see the open ends of phase 1). Store links and short quotes only. |

**Starter-pack rule:** follow the UAP one. Ship only the hand-written register seed (our own neutral text) and
public-domain records. Ship nothing derived from BFRO, the books or restrictively licensed datasets.
