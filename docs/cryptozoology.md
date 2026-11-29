# Cryptozoology (the Bestiary research area)

The research area `cryptozoology` ("BESTIARY", database `dixie_crypto`) has the modules `core`, `sightings` and
`creatures`. It does not have `sky`. Phase 1 is built. Phases 2 and 3 below are designs only.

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
  row, and the graph entity page links to the register entry. The graph extraction prompt is not changed: its type
  list is shared with UAP and has to stay byte-identical. So the extractor can still file a creature named in a
  document as a `concept`. Merging that node into the creature node is a later step (see "Open ends").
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

### Open ends in phase 1

- A reprocess (`sightings --reprocess`, `sighting_reprocess`) deletes a document's rows. The cascade also removes
  their creature links, including links an agent made.
- The news sighting classifier (`news.process`) still asks the UAP question. A creature variant is needed before
  news feeds are turned on in the Bestiary.
- The graph extraction does not know the type `creature` (see "Graph" above). One option: in an area with the
  module, add a pass after extraction that merges `concept`/`artifact` nodes whose names match the register into
  the creature node, using the existing graph merge.
- Report families, resemblance and flaps are UAP-trained or UAP-tuned. They are harmless on an empty crypto
  database but mean little there. They should be hidden or retuned before reports arrive.

## Phase 2: the known-animal check and habitat context (design)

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

## Phase 3: evidence, extinct species, folklore and seed sources (design)

### Physical evidence register

Tables:

- `evidence_items`: `id`, `kind` (footprint, cast, hair, scat, blood, tissue, bone, photo, video, audio, carcass
  or specimen, other), `sighting_id` (optional), `creature_id`, `found_at` (date and place), `found_by`,
  `description`, `held_by` (person or institution), `catalogue_no`, `status`, `status_notes`;
- `evidence_custody`: `item_id`, `at`, `from`, `to`, `action` (collected, transferred, sampled, returned or
  lost), `document_id` and `page`, `note`. This is the chain of custody;
- `evidence_tests`: `item_id`, `lab`, `method` (mtDNA, morphology, microscopy, photogrammetry), `date`, `result`,
  `identified_as`, `document_id`, `published_ref`.

Statuses: unexamined, inconclusive, misidentified (known animal), hoax, unknown after examination.

Pages: `/evidence`, plus an evidence block on each creature and case card. Tools: `evidence_search`, `evidence_get`
and `evidence_add` (asks for approval). The curator's evidence tiers map onto this register: an item with a
documented chain of custody and a lab result is tier 1.

### Extinct and rediscovered species reference

A reference table `lazarus_taxa`: taxon, common name, region, last confirmed record (date and source), declared
extinct (by whom and when), rediscovered (date, by whom, source), and status. Examples are the coelacanth, the
takahē, the Bermuda petrel and the Lord Howe Island stick insect, against claimed survivals such as the thylacine.
The seed is hand-curated from sources that can be cited, kept small, with uncertain dates marked as in the
creature seed. Its use: the curator can compare a survival claim with real rediscoveries (habitat, body size,
time since the last record).

### Folklore layer

- Tags on creatures and reports for tradition and culture: language, people and region, as a
  `creature_traditions` table of name, people, language, region, source document and page.
- Report tiers in the register: *tradition* (told as lore, no witness), *historical account* (a dated record) and
  *modern sighting* (a witness report). The extraction already skips tradition with no witness. A folklore
  extraction pass would put those passages in the tradition table instead.
- A "how the story travelled" timeline per creature, reusing the claim-lineage engine:
  oral tradition, then the first written record, then the press, then books and screen.
- The folklorist agent owns it. It works under a rule already in its prompt: Indigenous traditions are presented
  on their own terms, and outsiders' readings are labelled.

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
