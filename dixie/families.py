"""Report families: reports grouped by what they describe.

Each report becomes a bag of words: its summary (English, or French for GEIPAN, mapped onto English terms with a
small lexicon) plus tokens for its shape, part of day, duration, number of objects and sensors. TF-IDF, then a
truncated SVD to 100 dimensions, then k-means on unit vectors, with k chosen by silhouette on a sample. The
model only names the families afterwards, from their top terms and most typical reports.

What is kept out on purpose, so families say what was seen and not how it was judged: the outcome, the
explanation, and sentences that carry a verdict (GEIPAN's "le GEIPAN classe…", Blue Book's index lines, which
hold only the case number, place and verdict; Blue Book rows are therefore not clustered). NUFORC's ~96k
self-reports would dominate a fit on everything, so the centroids are fitted on every other report plus a
random sample of NUFORC, and then every report is assigned to its nearest family.

Two lists come out of it, both review prompts, never verdicts:
- "resembles explained reports": unexplained reports sitting nearer their family's centre than its median, in a
  family where at least 60% of the 30+ adjudicated reports were explained;
- "fits no family": reports far from every centre (beyond the family's median distance + 3 MAD).
"""
from __future__ import annotations

import json
import random
import re
import time
import unicodedata
from collections import Counter, defaultdict
from pathlib import Path

TABLES = """
CREATE TABLE IF NOT EXISTS report_family_runs (
    id SERIAL PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL DEFAULT now(), params JSONB NOT NULL DEFAULT '{}',
    k INTEGER NOT NULL, silhouette REAL, n_rows INTEGER NOT NULL, n_clustered INTEGER NOT NULL,
    seconds REAL, notes JSONB NOT NULL DEFAULT '{}');
CREATE TABLE IF NOT EXISTS report_families (
    id SERIAL PRIMARY KEY, run_id INTEGER NOT NULL REFERENCES report_family_runs(id) ON DELETE CASCADE,
    idx INTEGER NOT NULL, name TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '',
    named_by TEXT NOT NULL DEFAULT '', size INTEGER NOT NULL, top_terms JSONB NOT NULL DEFAULT '[]',
    stats JSONB NOT NULL DEFAULT '{}', x REAL, y REAL, method JSONB NOT NULL DEFAULT '{}',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS sighting_family (
    sighting_id INTEGER PRIMARY KEY REFERENCES sightings(id) ON DELETE CASCADE,
    family_id INTEGER NOT NULL REFERENCES report_families(id) ON DELETE CASCADE,
    distance REAL NOT NULL, typicality REAL NOT NULL, outlier BOOLEAN NOT NULL DEFAULT false,
    resembles_explained BOOLEAN NOT NULL DEFAULT false);
CREATE INDEX IF NOT EXISTS sighting_family_fam ON sighting_family(family_id);
CREATE TABLE IF NOT EXISTS report_family_groups (
    id SERIAL PRIMARY KEY, run_id INTEGER NOT NULL REFERENCES report_family_runs(id) ON DELETE CASCADE,
    idx INTEGER NOT NULL, name TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '',
    named_by TEXT NOT NULL DEFAULT '', size INTEGER NOT NULL DEFAULT 0);
ALTER TABLE report_families ADD COLUMN IF NOT EXISTS group_idx INTEGER;
ALTER TABLE report_families ADD COLUMN IF NOT EXISTS stability REAL;
ALTER TABLE sighting_family ADD COLUMN IF NOT EXISTS assigned_later BOOLEAN NOT NULL DEFAULT false;
CREATE TABLE IF NOT EXISTS sighting_family_neighbors (
    sighting_id INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    neighbor_id INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    rank INTEGER NOT NULL, sim REAL NOT NULL, PRIMARY KEY (sighting_id, rank));
"""

SQL = """
SELECT s.id, s.summary, s.shape, s.color, s.time_of_day, s.duration, s.object_count, s.sensors, s.outcome,
       s.explanation, s.country, s.year, s.date, s.location, s.document_id, s.page_idx,
       coalesce(c.name, '(no collection)') AS coll
FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
WHERE s.review IS DISTINCT FROM 'dropped' ORDER BY s.id"""

# French -> English for the words that describe sightings (accent-folded keys). Words not listed are dropped
# from French text rather than mixed in untranslated, so GEIPAN reports share a vocabulary with the rest.
FR = {
    "lumiere": "light", "lumieres": "lights", "lumineux": "luminous", "lumineuse": "luminous", "lumineuses": "luminous",
    "boule": "ball", "boules": "balls", "sphere": "sphere", "spherique": "spherical", "rond": "round", "ronde": "round",
    "disque": "disc", "soucoupe": "saucer", "cigare": "cigar", "ovale": "oval", "triangle": "triangle",
    "triangulaire": "triangular", "losange": "diamond", "cylindre": "cylinder", "rectangle": "rectangle",
    "orange": "orange", "orangee": "orange", "orangees": "orange", "rouge": "red", "rouges": "red",
    "blanc": "white", "blanche": "white", "blanches": "white", "vert": "green", "verte": "green", "bleu": "blue",
    "bleue": "blue", "jaune": "yellow", "dore": "golden", "doree": "golden", "brillant": "bright",
    "brillante": "bright", "intense": "intense", "point": "point", "points": "points", "etoile": "star",
    "etoiles": "stars", "ciel": "sky", "nuit": "night", "soir": "evening", "matin": "morning", "jour": "day",
    "avion": "aircraft", "avions": "aircraft", "helicoptere": "helicopter", "ballon": "balloon", "lanterne": "lantern",
    "lanternes": "lanterns", "satellite": "satellite", "satellites": "satellites", "fusee": "rocket",
    "meteore": "meteor", "bolide": "fireball", "silencieux": "silent", "silencieuse": "silent", "bruit": "noise",
    "sifflement": "whistling", "immobile": "stationary", "stationnaire": "stationary", "vitesse": "speed",
    "rapide": "fast", "rapidement": "fast", "lent": "slow", "lente": "slow", "lentement": "slowly",
    "clignotant": "blinking", "clignotante": "blinking", "clignotantes": "blinking", "scintillant": "twinkling",
    "nuage": "cloud", "nuages": "clouds", "horizon": "horizon", "lune": "moon", "venus": "venus", "trainee": "trail",
    "formation": "formation", "alignees": "aligned", "alignes": "aligned", "ligne": "line", "plusieurs": "several",
    "groupe": "group", "disparu": "disappeared", "disparait": "disappeared", "disparition": "disappeared",
    "voiture": "car", "route": "road", "atterrissage": "landing", "trace": "trace", "traces": "traces", "sol": "ground",
    "etre": "being", "etres": "beings", "humanoide": "humanoid", "humanoides": "humanoids", "pilote": "pilot",
    "radar": "radar", "photo": "photo", "photos": "photos", "photographie": "photo", "video": "video",
    "drone": "drone", "drones": "drones", "zigzag": "zigzag", "montee": "climb", "descente": "descent",
    "altitude": "altitude", "hauteur": "height", "objet": "object", "objets": "objects", "forme": "shape",
    "feu": "fire", "flamme": "flame", "halo": "halo", "faisceau": "beam", "rayon": "beam", "projecteur": "searchlight",
    "chaleur": "heat", "panne": "failure", "moteur": "engine", "phares": "headlights", "chien": "dog",
    "animaux": "animals", "enfants": "children", "temoin": "witness", "temoins": "witnesses", "famille": "family",
    "gendarmes": "police", "gendarmerie": "police", "militaire": "military", "base": "base",
}

# words that carry a judgement or a filing label, not a description
JUDGEMENT = {"explained", "unexplained", "identified", "unidentified", "identification", "explanation", "hoax",
             "resolved", "unresolved", "verdict", "evaluation", "conclusion", "conclusions", "classified",
             "classification", "class", "insufficient", "data", "probable", "probably", "possible", "possibly",
             "blue", "book", "geipan", "nuforc", "case", "file", "report", "reported", "reports", "witness",
             "witnesses", "observed", "observation", "saw", "seen", "described", "describes", "said", "says"}
STOP = set("""a an the and or but if of to in on at by for with from into onto over under above below about
after before during between through as is was were be been being are am it its this that these those there here
he she they them his her their we our you your i me my one two three four five six seven eight nine ten
not no yes very more most some any all each other such than then so just also only same while when where which who
whom whose what why how up down out off again further once can could would should will may might must do does
did done has have had having near nearby around approximately about like time times local area
ufo ufos uap uaps sighting sightings sighted spotted noticed looked look looking went back first see saw seeing
appeared seemed got get going came come also still went""".split())
FR_STOP = set("""le la les un une des du de d l et ou mais au aux en dans sur sous par pour avec sans ce cet cette
ces se sa son ses leur leurs il elle ils elles on nous vous je j qui que qu quoi dont ou est sont etait etaient
ete a avait avoir fait faire pas ne plus tres puis vers comme entre apres avant lors pendant selon environ
cas temoignage temoignages""".split())

# Words that say where, who or which way, not what was seen: kept out so families don't form around a state, an
# air base or a compass direction ("UFO crash cases in New Mexico", "lights traveling north to south").
DIRECTIONS = set("""north south east west northeast northwest southeast southwest northern southern eastern western
northward southward eastward westward northwards southwards eastwards westwards northerly southerly easterly westerly
nne nnw ene ese sse ssw wnw wsw left right leftward rightward""".split())
INSTITUTIONS = ["air force base", "air national guard", "air force", "air base", "naval air station", "marine corps",
                "coast guard", "afb", "usaf", "raf", "navy", "naval", "army", "nasa", "cia", "fbi", "nicap", "apro",
                "mufon", "pentagon", "aaro", "norad", "faa", "sheriff", "police department", "project blue book",
                "blue book", "condon"]
US_STATES = ["alabama", "alaska", "arizona", "arkansas", "california", "colorado", "connecticut", "delaware",
             "florida", "georgia", "hawaii", "idaho", "illinois", "indiana", "iowa", "kansas", "kentucky", "louisiana",
             "maine", "maryland", "massachusetts", "michigan", "minnesota", "mississippi", "missouri", "montana",
             "nebraska", "nevada", "new hampshire", "new jersey", "new mexico", "new york", "north carolina",
             "north dakota", "ohio", "oklahoma", "oregon", "pennsylvania", "rhode island", "south carolina",
             "south dakota", "tennessee", "texas", "utah", "vermont", "virginia", "washington", "west virginia",
             "wisconsin", "wyoming", "puerto rico"]
COUNTRIES = ["united states", "usa", "america", "american", "canada", "canadian", "united kingdom", "england",
             "britain", "british", "scotland", "wales", "ireland", "france", "french", "germany", "german", "spain",
             "italy", "australia", "australian", "mexico", "mexican", "brazil", "brazilian", "argentina", "chile",
             "russia", "russian", "soviet", "ussr", "china", "chinese", "japan", "japanese", "iran", "iraq", "syria",
             "india", "belgium", "norway", "sweden", "denmark", "netherlands", "portugal", "new zealand", "africa"]
_PLACE_RX = re.compile(r"\b(" + "|".join(sorted((re.escape(x) for x in INSTITUTIONS + US_STATES + COUNTRIES),
                                                 key=len, reverse=True)) + r")\b")


def _strip_places(text: str, row: dict) -> str:
    """Drop the report's own place (location, country), US states, countries and institutions from the text."""
    text = _PLACE_RX.sub(" ", text)
    own = set(_WORD.findall(_fold(f"{row.get('location') or ''} {row.get('country') or ''}")))
    own = {w for w in own if len(w) > 3}
    if own:
        text = " ".join(w for w in text.split() if w.strip(".,;:!?()\"'") not in own)
    return text


MIN_TOKENS = 4          # fewer descriptive words than this: not clustered
MOSTLY_EXPLAINED = 0.6  # a family is "mostly explained" when this share of its adjudicated reports is explained
NUFORC_FIT_SAMPLE = 25_000
K_CANDIDATES = (32, 48, 64, 80, 96)
MERGE_SIM = 0.90        # two families whose centres are this similar (cosine) are one family
N_GROUPS = 14           # broad kinds the families are grouped under
STABILITY_SEEDS = 2     # extra k-means runs with other seeds, to see which families come back
SVD_DIM = 100
SEED = 42
FIELD_WEIGHT = 0.3      # the fields' one-hot block, added after the words' SVD (both unit length)


def _fold(s: str) -> str:
    return "".join(c for c in unicodedata.normalize("NFKD", (s or "").lower()) if not unicodedata.combining(c))


_WORD = re.compile(r"[a-z][a-z'-]{1,}")
_GEIPAN_VERDICT = re.compile(r"[^.]*\b(geipan|classe|classement|classification|identifi\w*|cas (a|b|c|d)\b)[^.]*\.?",
                             re.I)


def is_french(row: dict) -> bool:
    return "geipan" in (row.get("coll") or "").lower()


def describable(row: dict) -> bool:
    """Blue Book's index lines hold only case number, place and verdict: no description to cluster."""
    return not (row.get("summary") or "").startswith("Project Blue Book case file")


def text_tokens(row: dict) -> list[str]:
    text = row.get("summary") or ""
    if is_french(row):
        text = _GEIPAN_VERDICT.sub(" ", _fold(text))
        text = re.sub(r"\b(sans|aucun|pas de) (bruit|son)\b", " silencieux ", text)
        return [FR[w] for w in _WORD.findall(text) if w in FR and FR[w] not in JUDGEMENT]
    words = _WORD.findall(_strip_places(_fold(text), row))
    return [w.strip("'-") for w in words if w not in STOP and w not in JUDGEMENT and w not in DIRECTIONS
            and len(w.strip("'-")) > 2]


def feature_tokens(row: dict) -> list[str]:
    """Structured fields as tokens; they get their own, lighter-weighted block of features (FIELD_WEIGHT)."""
    from .web_trends import duration_bin, duration_seconds, objects_bucket, part_of_day, sensor_families, shape_family
    out = []
    tok = lambda prefix, v: prefix + re.sub(r"\W+", "_", v).strip("_")
    sh = shape_family(row.get("shape"))
    if sh:
        out.append(tok("shape_", sh))
    part, _ = part_of_day(row.get("time_of_day"))
    if part:
        out.append("part_" + part.split(" ")[0])
    db = duration_bin(duration_seconds(row.get("duration")))
    if db:
        out.append("dur_" + re.sub(r"\W+", "", db))
    ob = objects_bucket(row.get("object_count"))
    if ob:
        out.append("obj_" + re.sub(r"\W+", "", ob))
    _, fams = sensor_families(list(row.get("sensors") or []))
    out += [tok("sensor_", f) for f in sorted(fams)]
    return out


def document(row: dict) -> tuple[str, str] | None:
    """(words, field tokens) for the vectorisers, or None when the report describes too little to place."""
    if not describable(row):
        return None
    words = text_tokens(row)
    if len(words) < MIN_TOKENS:
        return None
    return " ".join(words), " ".join(feature_tokens(row))


async def ensure_tables(repo) -> None:
    async with repo.db.acquire() as c:
        await c.execute(TABLES)


async def load(repo) -> list[dict]:
    async with repo.db.acquire() as c:
        return [dict(r) for r in await c.fetch(SQL)]


def _choose_k(X, rng_seed: int, sample: int, candidates=K_CANDIDATES) -> tuple[int, dict]:
    from sklearn.cluster import MiniBatchKMeans
    from sklearn.metrics import silhouette_score
    import numpy as np
    rng = np.random.default_rng(rng_seed)
    idx = rng.choice(X.shape[0], size=min(sample, X.shape[0]), replace=False)
    S = X[idx]
    scores = {}
    for k in candidates:
        if k >= S.shape[0]:
            continue
        km = MiniBatchKMeans(n_clusters=k, random_state=rng_seed, n_init=3, batch_size=4096).fit(S)
        scores[k] = float(silhouette_score(S, km.labels_, sample_size=min(5000, S.shape[0]), random_state=rng_seed))
    best = max(scores, key=scores.get) if scores else min(candidates[0], max(2, X.shape[0] // 2))
    return best, scores


def fit(rows: list[dict], k: int | None = None, sample: int | None = None, seed: int = SEED,
        candidates=K_CANDIDATES) -> dict:
    """Cluster the describable reports. Pure computation: returns assignments, centroids and top terms."""
    import numpy as np
    from sklearn.cluster import MiniBatchKMeans
    from sklearn.decomposition import TruncatedSVD
    from sklearn.feature_extraction.text import TfidfVectorizer
    from sklearn.preprocessing import normalize
    t0 = time.monotonic()
    docs, keep = [], []
    for r in rows:
        d = document(r)
        if d:
            docs.append(d)
            keep.append(r)
    if len(keep) < 10:
        raise ValueError(f"only {len(keep)} report(s) describe enough to cluster")
    vec = TfidfVectorizer(token_pattern=r"[a-z][a-z'-]+", min_df=min(5, max(1, len(docs) // 50)),
                          max_df=0.4, max_features=30_000, sublinear_tf=True, ngram_range=(1, 2))
    W = vec.fit_transform([d[0] for d in docs])
    dim = max(2, min(SVD_DIM, W.shape[1] - 1, len(docs) - 1))
    svd = TruncatedSVD(n_components=dim, random_state=seed)
    Zw = normalize(svd.fit_transform(W))
    # the fields join after the SVD, as a light nudge, so they can't take over the main axes
    fvec = TfidfVectorizer(token_pattern=r"[a-z0-9_]+", use_idf=False, binary=True, norm="l2", min_df=1)
    try:
        Fm = fvec.fit_transform([d[1] or "" for d in docs]).toarray()
        fnames = fvec.get_feature_names_out()
    except ValueError:                       # no report states any field
        Fm, fnames = np.zeros((len(docs), 0)), np.array([])
    Z = normalize(np.hstack([Zw, FIELD_WEIGHT * Fm]))
    # fit on everything except NUFORC plus a sample of NUFORC, so 96k self-reports don't set every centre
    rng = random.Random(seed)
    nuf = [i for i, r in enumerate(keep) if "nuforc" in r["coll"].lower()]
    other = [i for i, r in enumerate(keep) if "nuforc" not in r["coll"].lower()]
    fit_idx = other + (rng.sample(nuf, NUFORC_FIT_SAMPLE) if len(nuf) > NUFORC_FIT_SAMPLE else nuf)
    if sample and sample < len(fit_idx):
        fit_idx = rng.sample(fit_idx, sample)
    F = Z[sorted(fit_idx)]
    scores = {}
    if k is None:
        k, scores = _choose_k(F, seed, 8000, candidates)
    k = max(2, min(k, F.shape[0] - 1))
    km = MiniBatchKMeans(n_clusters=k, random_state=seed, n_init=5, batch_size=4096).fit(F)
    C0 = normalize(km.cluster_centers_)
    # near-duplicate families (centres at cosine >= MERGE_SIM) become one: union-find over the pairs
    parent = list(range(len(C0)))

    def find(i):
        while parent[i] != i:
            parent[i] = parent[parent[i]]
            i = parent[i]
        return i
    cs = C0 @ C0.T
    merged_pairs = 0
    for i in range(len(C0)):
        for j in range(i + 1, len(C0)):
            if cs[i, j] >= MERGE_SIM and find(i) != find(j):
                parent[find(j)] = find(i)
                merged_pairs += 1
    raw = (Z @ C0.T).argmax(axis=1)
    roots = sorted({find(i) for i in range(len(C0))})
    new_of = {r: n for n, r in enumerate(roots)}
    C = normalize(np.vstack([Z[np.isin(raw, [i for i in range(len(C0)) if find(i) == r])].mean(axis=0)
                             if np.isin(raw, [i for i in range(len(C0)) if find(i) == r]).any()
                             else C0[r] for r in roots]))
    k = len(C)
    sims = Z @ C.T
    labels = sims.argmax(axis=1)
    dist = np.sqrt(np.maximum(0.0, 2 - 2 * sims[np.arange(len(labels)), labels]))
    # broad kinds: the families' centres grouped by average-linkage on cosine distance
    if k > N_GROUPS:
        from sklearn.cluster import AgglomerativeClustering
        groups = AgglomerativeClustering(n_clusters=N_GROUPS, metric="cosine", linkage="average").fit_predict(C)
    else:
        groups = np.arange(k)
    # stability: refit with other seeds; for each family, its best Jaccard match in each refit, averaged
    stab = np.zeros(k)
    for extra in range(1, STABILITY_SEEDS + 1):
        km2 = MiniBatchKMeans(n_clusters=len(C0), random_state=seed + extra, n_init=3, batch_size=4096).fit(F)
        alt = (Z @ normalize(km2.cluster_centers_).T).argmax(axis=1)
        both = np.zeros((k, len(C0)))
        np.add.at(both, (labels, alt), 1)
        size_a, size_b = both.sum(axis=1, keepdims=True), both.sum(axis=0, keepdims=True)
        jac = both / np.maximum(1, size_a + size_b - both)
        stab += jac.max(axis=1)
    stab = stab / max(1, STABILITY_SEEDS)
    # top terms per family: centroid back in TF-IDF space
    terms = np.array(vec.get_feature_names_out())
    back = C[:, :dim] @ svd.components_                       # words: centroid back in TF-IDF space
    fterms = np.array(fnames)
    top = []
    for j in range(k):
        words = [str(t) for t in terms[np.argsort(-back[j])[:16]]]
        share = Fm[labels == j].mean(axis=0) if (labels == j).any() else np.zeros(len(fterms))
        fields = [str(fterms[i]) for i in np.argsort(-share)[:6] if share[i] >= 0.25]   # fields a quarter state
        top.append(words + fields)
    # 2-D map of the families: first two principal axes of the centroids
    Cc = C - C.mean(axis=0)
    u, s_, vt = np.linalg.svd(Cc, full_matrices=False)
    xy = Cc @ vt[:2].T
    return {"rows": keep, "labels": labels.tolist(), "dist": dist.tolist(), "k": k, "scores": scores,
            "groups": [int(g) for g in groups], "stability": [round(float(x), 3) for x in stab],
            "merged": merged_pairs, "k_fitted": len(C0),
            "model": {"vec": vec, "svd": svd, "fvec": fvec, "C": C.astype(np.float32), "dim": dim,
                      "has_fields": Fm.shape[1] > 0, "Z": Z.astype(np.float32), "ids": [r["id"] for r in keep]},
            "top": top, "xy": xy.tolist(), "n_rows": len(rows), "n_clustered": len(keep),
            "fit_rows": len(fit_idx), "nuforc_in_fit": min(len(nuf), NUFORC_FIT_SAMPLE),
            "seconds": round(time.monotonic() - t0, 1),
            "params": {"method": f"tf-idf of the words (1–2 grams, min_df 5, max_df 0.4, 30k features; places, "
                                 f"institutions and directions removed) -> truncated SVD ({dim} dims), then one-hot "
                                 f"fields (shape, part of day, duration, objects, sensors) added at weight "
                                 f"{FIELD_WEIGHT}, -> k-means on unit vectors; families whose centres are at cosine "
                                 f">= {MERGE_SIM} merged ({merged_pairs} merges, {len(C0)} -> {k}); grouped into "
                                 f"{min(k, N_GROUPS)} kinds by average linkage", "k": k, "seed": seed,
                       "k_chosen_by": "silhouette on an 8,000-report sample" if scores else "given",
                       "candidates": list(candidates) if scores else None, "min_tokens": MIN_TOKENS,
                       "nuforc_fit_sample": NUFORC_FIT_SAMPLE, "french": "GEIPAN mapped to English by lexicon",
                       "kept_out": "outcome, explanation, verdict sentences; Blue Book index lines"}}


def _median(xs: list[float]) -> float:
    s = sorted(xs)
    n = len(s)
    return 0.0 if not n else (s[n // 2] if n % 2 else (s[n // 2 - 1] + s[n // 2]) / 2)


def mark(res: dict) -> dict:
    """Typicality, outliers and the 'resembles explained reports' flags, plus per-family statistics."""
    from .web_trends import decade, explanation_family, outcome_norm, source_group, verdict, country_norm
    rows, labels, dist = res["rows"], res["labels"], res["dist"]
    by = defaultdict(list)
    for i, lab in enumerate(labels):
        by[lab].append(i)
    flags = [{} for _ in rows]
    stats = {}
    for lab, members in by.items():
        ds = [dist[i] for i in members]
        med = _median(ds)
        mad = _median([abs(d - med) for d in ds]) or 1e-9
        order = sorted(members, key=lambda i: dist[i])
        rank = {i: r for r, i in enumerate(order)}
        verdicts = Counter(verdict(outcome_norm(rows[i]["outcome"])) for i in members)
        adjudicated = sum(verdicts[v] for v in ("explained", "insufficient data", "unexplained"))
        explained_share = verdicts["explained"] / adjudicated if adjudicated else 0.0
        mostly_explained = adjudicated >= 30 and explained_share >= MOSTLY_EXPLAINED
        for i in members:
            flags[i] = {"typicality": 1 - rank[i] / max(1, len(members) - 1) if len(members) > 1 else 1.0,
                        "outlier": dist[i] > med + 3 * mad,
                        "resembles_explained": bool(mostly_explained and dist[i] <= med
                                                    and verdict(outcome_norm(rows[i]["outcome"])) == "unexplained")}
        expl = Counter(f for i in members if verdict(outcome_norm(rows[i]["outcome"])) == "explained"
                       for f in [explanation_family(rows[i]["explanation"])] if f)
        qs = [round(sorted(ds)[min(len(ds) - 1, int(q * (len(ds) - 1) / 20))], 4) for q in range(21)]
        stats[lab] = {
            **timeline(rows, members),
            "mad": round(mad, 4), "quantiles": qs,
            "sources": dict(Counter(source_group(rows[i]["coll"]) for i in members).most_common()),
            "collections": dict(Counter(rows[i]["coll"] for i in members).most_common(8)),
            "decades": dict(sorted(Counter(decade(rows[i]["year"]) or "undated" for i in members).items())),
            "countries": dict(Counter(country_norm(rows[i]["country"]) or "not stated" for i in members).most_common(6)),
            "verdicts": dict(verdicts), "adjudicated": adjudicated, "explained_share": round(explained_share, 3),
            "mostly_explained": mostly_explained, "explanations": dict(expl.most_common(6)),
            "median_distance": round(med, 4),
            "examples": [rows[i]["id"] for i in order[:10]],
            "n_outliers": sum(1 for i in members if flags[i]["outlier"]),
            "n_resembles": sum(1 for i in members if flags[i]["resembles_explained"])}
    res["flags"], res["stats"] = flags, stats
    _signatures(res)
    res["neighbors"] = explained_neighbors(res)
    return res


def _hour(t) -> int | None:
    m = re.match(r"\s*(\d{1,2})[:h.](\d{2})", str(t or ""))
    return int(m.group(1)) if m and int(m.group(1)) < 24 else None


def timeline(rows: list[dict], members: list[int]) -> dict:
    """When a family's reports happened: by year, month and hour of day, and its busiest single dates."""
    years, months, hours, dates = Counter(), Counter(), Counter(), Counter()
    for i in members:
        r = rows[i]
        if r.get("year"):
            years[int(r["year"])] += 1
        d = str(r.get("date") or "")
        if re.match(r"^\d{4}-\d{2}", d):
            months[int(d[5:7])] += 1
        if re.match(r"^\d{4}-\d{2}-\d{2}$", d):
            dates[d] += 1
        h = _hour(r.get("time_of_day"))
        if h is not None:
            hours[h] += 1
    return {"years": {str(k): v for k, v in sorted(years.items())}, "months": {str(k): v for k, v in sorted(months.items())},
            "hours": {str(k): v for k, v in sorted(hours.items())}, "top_dates": dates.most_common(5),
            "n_dated": sum(dates.values())}


# Known prosaic signatures, as dates: a family far above the all-reports baseline on these is worth reading with
# that cause in mind. Signs to check, never verdicts.
SIGNATURES = [
    ("after_2019", "since mid-2019 (Starlink satellite trains, launched from May 2019)",
     lambda d: d >= "2019-06-01"),
    ("lantern_nights", "on New Year's Eve/Day or the 4th of July (sky lanterns, fireworks)",
     lambda d: d[5:10] in ("12-31", "01-01", "07-04", "07-05")),
    ("since_2010", "since 2010 (consumer drones, lanterns, satellite constellations)",
     lambda d: d >= "2010-01-01"),
]


def _signatures(res: dict) -> None:
    """For each family, its share of dated reports matching each signature, against all dated reports."""
    rows, labels = res["rows"], res["labels"]
    dated = [(i, str(r.get("date") or "")) for i, r in enumerate(rows)]
    dated = [(i, d) for i, d in dated if re.match(r"^\d{4}-\d{2}-\d{2}$", d)]
    base = {key: (sum(1 for _, d in dated if f(d)) / len(dated) if dated else 0.0) for key, _, f in SIGNATURES}
    by = defaultdict(list)
    for i, d in dated:
        by[labels[i]].append(d)
    for lab, st in res["stats"].items():
        ds = by.get(lab, [])
        out = []
        for key, label, f in SIGNATURES:
            share = sum(1 for d in ds if f(d)) / len(ds) if ds else 0.0
            ratio = share / base[key] if base[key] else 0.0
            out.append({"key": key, "label": label, "share": round(share, 3), "baseline": round(base[key], 3),
                        "ratio": round(ratio, 2), "notable": len(ds) >= 30 and ratio >= 1.5})
        st["signatures"] = out


NEIGHBORS = 5


def explained_neighbors(res: dict) -> dict[int, list[tuple[int, float]]]:
    """For each report flagged 'resembles explained', its NEIGHBORS most similar explained reports in the same
    family (cosine on the feature vectors): {row index: [(row index, similarity)]}."""
    import numpy as np
    from .web_trends import outcome_norm, verdict
    Z = res["model"]["Z"]
    rows, labels, flags = res["rows"], res["labels"], res["flags"]
    lab = np.array(labels)
    explained = np.array([verdict(outcome_norm(r["outcome"])) == "explained" for r in rows])
    out = {}
    flagged = [i for i, f in enumerate(flags) if f.get("resembles_explained")]
    by = defaultdict(list)
    for i in flagged:
        by[labels[i]].append(i)
    for fam, idx in by.items():
        pool = np.where((lab == fam) & explained)[0]
        if not len(pool):
            continue
        sims = Z[idx] @ Z[pool].T
        for row, s_ in zip(idx, sims):
            best = np.argsort(-s_)[:NEIGHBORS]
            out[row] = [(int(pool[b]), round(float(s_[b]), 3)) for b in best]
    return out


NAME_PROMPT = """These {n} UFO/UAP reports were grouped together because they describe similar things. Name the \
group by what the reports describe — appearance, behaviour, setting — in at most 8 plain words (e.g. "groups of \
orange lights drifting slowly at night", "daytime metallic disc seen from a car"). Don't speculate about causes \
or say whether they were explained. Then one sentence describing what these reports have in common.

Most characteristic terms: {terms}

Most typical reports:
{examples}
{siblings}
Reply with JSON only: {{"name": "...", "description": "..."}}"""

SIBLINGS = """
Related groups (same broad kind), by their terms. Make the name say what sets THIS group apart from them, and
don't reuse another group's wording:
{lines}
"""

GROUP_PROMPT = """These report families form one broad kind of UFO/UAP report. Name the kind in at most 5 plain words by what is seen (e.g. "orange lights and orbs", "landings and occupants", "aircrew encounters"), and one sentence on what the families share. Don't speculate about causes.

Families:
{lines}

Reply with JSON only: {{"name": "...", "description": "..."}}"""


async def name_families(repo, res: dict, model: str = "small", concurrency: int = 4) -> dict[int, dict]:
    import asyncio
    from . import llm
    from .graph_tools import _json_object
    ref = await llm.resolve(repo, model)
    sem = asyncio.Semaphore(concurrency)
    by_id = {r["id"]: r for r in res["rows"]}
    out: dict[int, dict] = {}

    def readable(t: str) -> str:
        return t.replace("shape_", "shape: ").replace("part_", "part of day: ").replace("dur_", "duration: ") \
            .replace("obj_", "objects: ").replace("sensor_", "sensor: ").replace("_", " ")

    async def one(lab: int) -> None:
        st = res["stats"][lab]
        ex = "\n".join(f"- {re.sub(chr(10), ' ', by_id[i]['summary'] or '')[:220]}" for i in st["examples"])
        groups = res.get("groups") or []
        sib = [o for o in res["stats"] if o != lab and groups and groups[o] == groups[lab]]
        sib_text = SIBLINGS.format(lines="\n".join(f"- {', '.join(readable(t) for t in res['top'][o][:8])}"
                                                   for o in sib[:12])) if sib else ""
        prompt = NAME_PROMPT.format(n=sum(st["sources"].values()), terms=", ".join(readable(t) for t in res["top"][lab][:15]),
                                    examples=ex, siblings=sib_text)
        async with sem:
            try:
                raw = await llm._retry(lambda: llm.complete(ref, [{"role": "user", "content": prompt}], temperature=0,
                                                            max_tokens=4000, usage_meta=("families", None, None)),
                                       attempts=3, base=10)
                ans = _json_object(raw) if raw.strip() else {}
            except Exception as exc:
                ans = {"_error": f"{type(exc).__name__}: {exc}"}
        name = " ".join(str(ans.get("name") or "").split())[:90]
        if name:
            out[lab] = {"name": name, "description": " ".join(str(ans.get("description") or "").split())[:400],
                        "named_by": f"model ({ref.label})"}
        else:   # the model gave nothing usable: say so, and fall back to the terms, labelled as such
            out[lab] = {"name": " · ".join(readable(t) for t in res["top"][lab][:4]),
                        "description": "", "named_by": "top terms (the model gave no name"
                                                       + (f": {ans['_error']}" if ans.get("_error") else "") + ")"}

    await asyncio.gather(*(one(lab) for lab in res["stats"]))
    return out


async def name_groups(repo, res: dict, names: dict[int, dict], model: str = "small") -> dict[int, dict]:
    """Name each broad kind from the names (and sizes) of its families."""
    import asyncio
    from . import llm
    from .graph_tools import _json_object
    ref = await llm.resolve(repo, model)
    by = defaultdict(list)
    for lab, g in enumerate(res.get("groups") or []):
        if lab in res["stats"]:
            by[g].append(lab)
    out: dict[int, dict] = {}

    async def one(g: int, labs: list[int]) -> None:
        labs = sorted(labs, key=lambda l: -sum(res["stats"][l]["sources"].values()))
        lines = "\n".join(f"- {names.get(l, {}).get('name', '')} ({sum(res['stats'][l]['sources'].values()):,} reports)"
                          for l in labs)
        try:
            raw = await llm._retry(lambda: llm.complete(ref, [{"role": "user", "content": GROUP_PROMPT.format(lines=lines)}],
                                                        temperature=0, max_tokens=2000,
                                                        usage_meta=("families", None, None)), attempts=3, base=10)
            ans = _json_object(raw) if raw.strip() else {}
        except Exception:
            ans = {}
        name = " ".join(str(ans.get("name") or "").split())[:60]
        out[g] = ({"name": name, "description": " ".join(str(ans.get("description") or "").split())[:300],
                   "named_by": f"model ({ref.label})"} if name else
                  {"name": names.get(labs[0], {}).get("name", f"kind {g + 1}"), "description": "",
                   "named_by": "its largest family (the model gave no name)"})

    await asyncio.gather(*(one(g, labs) for g, labs in by.items()))
    return out


async def store(repo, res: dict, names: dict[int, dict], group_names: dict[int, dict] | None = None) -> int:
    """Replace the previous families with this run. Returns the run id."""
    await ensure_tables(repo)
    group_names = group_names or {}
    async with repo.db.acquire() as c:
        async with c.transaction():
            await c.execute("DELETE FROM sighting_family_neighbors")
            await c.execute("DELETE FROM sighting_family")
            await c.execute("DELETE FROM report_family_runs")       # families cascade
            run = await c.fetchval(
                "INSERT INTO report_family_runs(params,k,silhouette,n_rows,n_clustered,seconds,notes) "
                "VALUES($1::jsonb,$2,$3,$4,$5,$6,$7::jsonb) RETURNING id",
                json.dumps(res["params"]), res["k"], res["scores"].get(res["k"]) if res["scores"] else None,
                res["n_rows"], res["n_clustered"], res["seconds"],
                json.dumps({"silhouettes": {str(k): round(v, 4) for k, v in res["scores"].items()},
                            "fit_rows": res["fit_rows"], "nuforc_in_fit": res["nuforc_in_fit"],
                            "k_fitted": res.get("k_fitted"), "merged": res.get("merged", 0)}))
            groups = res.get("groups") or list(range(res["k"]))
            gsize = Counter()
            for lab, st in res["stats"].items():
                gsize[groups[lab]] += sum(st["sources"].values())
            for g in sorted(gsize):
                gn = group_names.get(g, {"name": f"kind {g + 1}", "description": "", "named_by": ""})
                await c.execute("INSERT INTO report_family_groups(run_id,idx,name,description,named_by,size) "
                                "VALUES($1,$2,$3,$4,$5,$6)", run, g, gn["name"], gn["description"], gn["named_by"],
                                gsize[g])
            fam_id = {}
            for lab, st in res["stats"].items():
                nm = names.get(lab, {"name": f"family {lab + 1}", "description": "", "named_by": ""})
                fam_id[lab] = await c.fetchval(
                    "INSERT INTO report_families(run_id,idx,name,description,named_by,size,top_terms,stats,x,y,method,"
                    "group_idx,stability) VALUES($1,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,$9,$10,$11::jsonb,$12,$13) "
                    "RETURNING id",
                    run, lab, nm["name"], nm["description"], nm["named_by"], sum(st["sources"].values()),
                    json.dumps(res["top"][lab]), json.dumps(st), float(res["xy"][lab][0]), float(res["xy"][lab][1]),
                    json.dumps(res["params"]), int(groups[lab]),
                    float(res["stability"][lab]) if res.get("stability") else None)
            await c.copy_records_to_table(
                "sighting_family", columns=["sighting_id", "family_id", "distance", "typicality", "outlier",
                                            "resembles_explained"],
                records=[(r["id"], fam_id[res["labels"][i]], float(res["dist"][i]), float(res["flags"][i]["typicality"]),
                          bool(res["flags"][i]["outlier"]), bool(res["flags"][i]["resembles_explained"]))
                         for i, r in enumerate(res["rows"])])
            nb = [(res["rows"][i]["id"], res["rows"][j]["id"], k + 1, float(sim))
                  for i, lst in (res.get("neighbors") or {}).items() for k, (j, sim) in enumerate(lst)]
            if nb:
                await c.copy_records_to_table("sighting_family_neighbors",
                                              columns=["sighting_id", "neighbor_id", "rank", "sim"], records=nb)
        dbname = await c.fetchval("SELECT current_database()")
    if res.get("model"):
        await save_model(dbname, run, res, fam_id)
    return run


MODEL_DIR = Path.home() / ".cache" / "dixie" / "families"


def model_path(dbname: str, run: int) -> Path:
    return MODEL_DIR / f"{dbname}-run{run}.joblib"


async def save_model(dbname: str, run: int, res: dict, fam_id: dict[int, int]) -> Path:
    """What placing a new report needs (the vectorisers, the centres) plus every report's vector, for neighbours."""
    import asyncio
    import joblib
    from .web_trends import outcome_norm, verdict
    m = dict(res["model"])
    m["family_ids"] = [fam_id[lab] for lab in range(len(m["C"]))]
    m["explained"] = [verdict(outcome_norm(r["outcome"])) == "explained" for r in res["rows"]]
    m["labels"] = list(res["labels"])
    MODEL_DIR.mkdir(parents=True, exist_ok=True)
    for old in MODEL_DIR.glob(f"{dbname}-run*.joblib"):
        old.unlink()
    path = model_path(dbname, run)
    await asyncio.to_thread(joblib.dump, m, path, 3)
    _models.clear()
    return path


_models: dict = {}


async def load_model(repo) -> tuple[int, dict] | None:
    """The latest run's saved model, cached per database: (run id, model) or None."""
    import asyncio
    import joblib
    async with repo.db.acquire() as c:
        run = await c.fetchval("SELECT max(id) FROM report_family_runs") if await c.fetchval(
            "SELECT to_regclass('report_family_runs') IS NOT NULL") else None
        dbname = await c.fetchval("SELECT current_database()")
    if not run:
        return None
    key = (dbname, run)
    if key not in _models:
        path = model_path(dbname, run)
        if not path.exists():
            return None
        _models.clear()
        _models[key] = await asyncio.to_thread(joblib.load, path)
    return run, _models[key]


def vectorise(m: dict, rows: list[dict]) -> tuple[list[dict], "object"]:
    """(the describable rows, their unit feature vectors) with a saved model's vectorisers."""
    import numpy as np
    from sklearn.preprocessing import normalize
    docs, keep = [], []
    for r in rows:
        d = document(r)
        if d:
            docs.append(d)
            keep.append(r)
    if not keep:
        return [], np.zeros((0, m["C"].shape[1]), dtype=np.float32)
    Zw = normalize(m["svd"].transform(m["vec"].transform([d[0] for d in docs])))
    if m["has_fields"]:
        Fm = m["fvec"].transform([d[1] or "" for d in docs]).toarray()
        Z = normalize(np.hstack([Zw, FIELD_WEIGHT * Fm]))
    else:
        Z = Zw
    return keep, Z.astype(np.float32)


def _typicality(dist: float, qs: list[float]) -> float:
    """1 at the family's centre, 0 at its edge: where dist falls among the family's distance quantiles."""
    if not qs:
        return 0.0
    below = sum(1 for q in qs if q < dist)
    return round(1 - below / max(1, len(qs) - 1), 3)


async def assign_new(repo, progress=None) -> dict:
    """Place reports added since the last build into the existing families (no refit): nearest centre, with the
    same outlier and 'resembles explained' tests the build used, and their explained neighbours."""
    import numpy as np
    from .web_trends import outcome_norm, verdict
    await ensure_tables(repo)
    got = await load_model(repo)
    if not got:
        return {"assigned": 0, "note": "no saved family model: rebuild the families first"}
    run, m = got
    async with repo.db.acquire() as c:
        rows = [dict(r) for r in await c.fetch(SQL.replace(
            "WHERE s.review IS DISTINCT FROM 'dropped'",
            "WHERE s.review IS DISTINCT FROM 'dropped' AND NOT EXISTS "
            "(SELECT 1 FROM sighting_family f WHERE f.sighting_id = s.id)"))]
        fams = {r["id"]: json.loads(r["stats"]) if isinstance(r["stats"], str) else r["stats"]
                for r in await c.fetch("SELECT id, stats FROM report_families WHERE run_id=$1", run)}
    keep, Z = vectorise(m, rows)
    if not keep:
        return {"assigned": 0, "considered": len(rows)}
    sims = Z @ m["C"].T
    labs = sims.argmax(axis=1)
    dist = np.sqrt(np.maximum(0.0, 2 - 2 * sims[np.arange(len(labs)), labs]))
    exp = np.array(m["explained"])
    mlabs = np.array(m["labels"])
    recs, nbs = [], []
    for r, lab, d, z in zip(keep, labs, dist, Z):
        fid = m["family_ids"][int(lab)]
        st = fams.get(fid) or {}
        med, mad = st.get("median_distance", 0.0), st.get("mad", 1e-9) or 1e-9
        unexplained = verdict(outcome_norm(r["outcome"])) == "unexplained"
        res_e = bool(st.get("mostly_explained") and d <= med and unexplained)
        recs.append((r["id"], fid, float(d), _typicality(float(d), st.get("quantiles") or []),
                     bool(d > med + 3 * mad), res_e, True))
        if res_e:
            pool = np.where((mlabs == lab) & exp)[0]
            if len(pool):
                s_ = m["Z"][pool] @ z
                for k, b in enumerate(np.argsort(-s_)[:NEIGHBORS]):
                    nbs.append((r["id"], int(m["ids"][pool[b]]), k + 1, float(s_[b])))
    async with repo.db.acquire() as c:
        async with c.transaction():
            await c.copy_records_to_table("sighting_family", records=recs, columns=[
                "sighting_id", "family_id", "distance", "typicality", "outlier", "resembles_explained", "assigned_later"])
            if nbs:
                await c.copy_records_to_table("sighting_family_neighbors", records=nbs,
                                              columns=["sighting_id", "neighbor_id", "rank", "sim"])
    if progress:
        await progress(f"families: {len(recs):,} new report(s) placed into run {run}'s families "
                       f"({len(rows) - len(keep):,} describe too little to place)")
    return {"assigned": len(recs), "considered": len(rows), "outliers": sum(1 for x in recs if x[4]),
            "resembles_explained": sum(1 for x in recs if x[5])}


async def similar_reports(repo, sighting_ids: list[int], n: int = 3) -> dict[int, dict]:
    """For each sighting: its family (and broad kind) and the n most similar other reports in that family."""
    import numpy as np
    got = await load_model(repo)
    if not got or not sighting_ids:
        return {}
    run, m = got
    async with repo.db.acquire() as c:
        rows = [dict(r) for r in await c.fetch(SQL.replace("WHERE s.review IS DISTINCT FROM 'dropped'",
                                                         "WHERE s.id = ANY($1::int[])"), sighting_ids)]
        fam = {r["sighting_id"]: dict(r) for r in await c.fetch(
            "SELECT f.sighting_id, f.family_id, rf.name, rf.idx, g.name AS kind FROM sighting_family f "
            "JOIN report_families rf ON rf.id = f.family_id LEFT JOIN report_family_groups g "
            "ON g.run_id = rf.run_id AND g.idx = rf.group_idx WHERE f.sighting_id = ANY($1::int[])", sighting_ids)}
    keep, Z = vectorise(m, rows)
    mlabs = np.array(m["labels"])
    ids = np.array(m["ids"])
    out, want = {}, {}
    for r, z in zip(keep, Z):
        f = fam.get(r["id"])
        if not f:
            continue
        pool = np.where((mlabs == f["idx"]) & (ids != r["id"]))[0]
        s_ = m["Z"][pool] @ z
        best = [int(ids[pool[b]]) for b in np.argsort(-s_)[:n]]
        out[r["id"]] = {"family_id": f["family_id"], "family": f["name"], "kind": f["kind"], "similar": best}
        for b in best:
            want[b] = None
    if want:
        async with repo.db.acquire() as c:
            info = {r["id"]: dict(r) for r in await c.fetch(
                "SELECT s.id, s.date, s.location, s.country, left(s.summary, 220) AS summary, s.document_id, "
                "s.page_idx, d.title FROM sightings s JOIN documents d ON d.id = s.document_id "
                "WHERE s.id = ANY($1::int[])", list(want))}
        for v in out.values():
            v["similar"] = [info[i] for i in v["similar"] if i in info]
    return out


async def build(repo, k: int | None = None, sample: int | None = None, model: str = "small", progress=None) -> dict:
    import asyncio

    async def say(m):
        if progress:
            await progress(m)
    rows = await load(repo)
    await say(f"{len(rows):,} reports loaded; vectorising and clustering…")
    res = await asyncio.to_thread(fit, rows, k, sample)
    res = await asyncio.to_thread(mark, res)
    await say(f"k={res['k']} families from {res['n_clustered']:,} describable reports in {res['seconds']} s"
              + (f" (silhouettes {', '.join(f'{a}: {b:.3f}' for a, b in sorted(res['scores'].items()))})"
                 if res["scores"] else "") + "; naming them…")
    names = await name_families(repo, res, model)
    group_names = await name_groups(repo, res, names, model) if res.get("groups") else {}
    run = await store(repo, res, names, group_names)
    sizes = sorted(((sum(st["sources"].values()), names[lab]["name"]) for lab, st in res["stats"].items()), reverse=True)
    await say("largest: " + "; ".join(f"{n} ({s:,})" for s, n in sizes[:5]))
    return {"run": run, "k": res["k"], "k_fitted": res.get("k_fitted"), "merged": res.get("merged", 0),
            "groups": len(set(res.get("groups") or [])), "n_rows": res["n_rows"], "n_clustered": res["n_clustered"],
            "seconds": res["seconds"], "scores": res["scores"],
            "outliers": sum(1 for f in res["flags"] if f["outlier"]),
            "resembles_explained": sum(1 for f in res["flags"] if f["resembles_explained"])}


# ------------------------------------------------------------------ reading back (web page, atlas)
async def families(repo) -> tuple[dict | None, list[dict]]:
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        run = await c.fetchrow("SELECT * FROM report_family_runs ORDER BY id DESC LIMIT 1")
        if run is None:
            return None, []
        fams = await c.fetch("SELECT id, idx, name, description, named_by, size, top_terms, stats, x, y, group_idx, "
                             "stability, (SELECT count(*) FROM sighting_family sf WHERE sf.family_id = rf.id) AS now_size "
                             "FROM report_families rf WHERE run_id=$1 ORDER BY size DESC", run["id"])
        groups = {g["idx"]: dict(g) for g in await c.fetch(
            "SELECT idx, name, description, named_by, size FROM report_family_groups WHERE run_id=$1", run["id"])}
        later = await c.fetchval("SELECT count(*) FROM sighting_family WHERE assigned_later")
    load_j = lambda v: json.loads(v) if isinstance(v, str) else v
    run = dict(run)
    run["params"], run["notes"] = load_j(run["params"]), load_j(run["notes"])
    run["groups"], run["assigned_later"] = groups, later
    return run, [{**dict(f), "top_terms": load_j(f["top_terms"]), "stats": load_j(f["stats"]),
                  "kind": (groups.get(f["group_idx"]) or {}).get("name")} for f in fams]


async def neighbors(repo, sighting_ids: list[int]) -> dict[int, list[dict]]:
    """The explained reports each flagged report most resembles, with their verdicts and explanations."""
    if not sighting_ids:
        return {}
    async with repo.db.acquire() as c:
        rows = await c.fetch(
            "SELECT n.sighting_id, n.rank, n.sim, s.id, s.date, s.year, s.location, s.country, s.outcome, s.explanation, "
            "left(s.summary, 200) AS summary, s.document_id, s.page_idx FROM sighting_family_neighbors n "
            "JOIN sightings s ON s.id = n.neighbor_id WHERE n.sighting_id = ANY($1::int[]) ORDER BY n.sighting_id, n.rank",
            sighting_ids)
    out: dict[int, list[dict]] = defaultdict(list)
    for r in rows:
        out[r["sighting_id"]].append(dict(r))
    return out


MEMBER_SQL = """
SELECT s.id, s.date, s.year, s.location, s.country, s.summary, s.outcome, s.explanation, s.document_id,
       s.page_idx, coalesce(c.name, '(no collection)') AS coll, f.distance, f.typicality, f.outlier,
       f.resembles_explained, f.family_id, rf.name AS family
FROM sighting_family f JOIN sightings s ON s.id = f.sighting_id JOIN documents d ON d.id = s.document_id
LEFT JOIN collections c ON c.id = d.collection_id JOIN report_families rf ON rf.id = f.family_id
WHERE {where} ORDER BY {order} LIMIT {limit} OFFSET {offset}"""


async def members(repo, family: int | None = None, flag: str = "", limit: int = 200,
                  offset: int = 0) -> tuple[int, list[dict]]:
    """Reports of one family (most typical first), or every report on one list: flag 'outliers' (furthest from
    their family first) or 'resembles' (by family, nearest the centre first)."""
    await ensure_tables(repo)
    cond, args = [], []
    if family:
        args.append(int(family))
        cond.append(f"f.family_id = ${len(args)}")
    if flag == "outliers":
        cond.append("f.outlier")
    elif flag == "resembles":
        cond.append("f.resembles_explained")
    where = " AND ".join(cond) or "true"
    order = {"outliers": "f.distance DESC", "resembles": "rf.size DESC, f.distance"}.get(flag, "f.typicality DESC")
    async with repo.db.acquire() as c:
        total = await c.fetchval(f"SELECT count(*) FROM sighting_family f WHERE {where}", *args)
        rows = await c.fetch(MEMBER_SQL.format(where=where, order=order, limit=int(limit), offset=int(offset)), *args)
    return total, [dict(r) for r in rows]


async def family_ids(repo, fam: int, which: str = "") -> list[int]:
    """Report ids for the atlas: one family, or one of its lists (which = 'outliers' | 'resembles')."""
    await ensure_tables(repo)
    cond = {"outliers": " AND outlier", "resembles": " AND resembles_explained"}.get(which, "")
    async with repo.db.acquire() as c:
        if fam:
            return [r["sighting_id"] for r in await c.fetch(
                f"SELECT sighting_id FROM sighting_family WHERE family_id=$1{cond}", fam)]
        return [r["sighting_id"] for r in await c.fetch(f"SELECT sighting_id FROM sighting_family WHERE true{cond}")]
