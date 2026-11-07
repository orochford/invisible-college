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

MIN_TOKENS = 4          # fewer descriptive words than this: not clustered
MOSTLY_EXPLAINED = 0.6  # a family is "mostly explained" when this share of its adjudicated reports is explained
NUFORC_FIT_SAMPLE = 25_000
K_CANDIDATES = (24, 32, 40, 48, 64)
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
    words = _WORD.findall(_fold(text))
    return [w.strip("'-") for w in words if w not in STOP and w not in JUDGEMENT and len(w.strip("'-")) > 2]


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
    C = normalize(km.cluster_centers_)
    sims = Z @ C.T
    labels = sims.argmax(axis=1)
    dist = np.sqrt(np.maximum(0.0, 2 - 2 * sims[np.arange(len(labels)), labels]))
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
            "top": top, "xy": xy.tolist(), "n_rows": len(rows), "n_clustered": len(keep),
            "fit_rows": len(fit_idx), "nuforc_in_fit": min(len(nuf), NUFORC_FIT_SAMPLE),
            "seconds": round(time.monotonic() - t0, 1),
            "params": {"method": f"tf-idf of the words (1–2 grams, min_df 5, max_df 0.4, 30k features) -> truncated "
                                 f"SVD ({dim} dims), then one-hot fields (shape, part of day, duration, objects, "
                                 f"sensors) added at weight {FIELD_WEIGHT}, -> k-means on unit vectors", "k": k, "seed": seed,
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
        stats[lab] = {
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
    return res


NAME_PROMPT = """These {n} UFO/UAP reports were grouped together because they describe similar things. Name the \
group by what the reports describe — appearance, behaviour, setting — in at most 8 plain words (e.g. "groups of \
orange lights drifting slowly at night", "daytime metallic disc seen from a car"). Don't speculate about causes \
or say whether they were explained. Then one sentence describing what these reports have in common.

Most characteristic terms: {terms}

Most typical reports:
{examples}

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
        prompt = NAME_PROMPT.format(n=sum(st["sources"].values()), terms=", ".join(readable(t) for t in res["top"][lab][:15]),
                                    examples=ex)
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


async def store(repo, res: dict, names: dict[int, dict]) -> int:
    """Replace the previous families with this run. Returns the run id."""
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        async with c.transaction():
            await c.execute("DELETE FROM sighting_family")
            await c.execute("DELETE FROM report_family_runs")       # families cascade
            run = await c.fetchval(
                "INSERT INTO report_family_runs(params,k,silhouette,n_rows,n_clustered,seconds,notes) "
                "VALUES($1::jsonb,$2,$3,$4,$5,$6,$7::jsonb) RETURNING id",
                json.dumps(res["params"]), res["k"], res["scores"].get(res["k"]) if res["scores"] else None,
                res["n_rows"], res["n_clustered"], res["seconds"],
                json.dumps({"silhouettes": {str(k): round(v, 4) for k, v in res["scores"].items()},
                            "fit_rows": res["fit_rows"], "nuforc_in_fit": res["nuforc_in_fit"]}))
            fam_id = {}
            for lab, st in res["stats"].items():
                nm = names.get(lab, {"name": f"family {lab + 1}", "description": "", "named_by": ""})
                fam_id[lab] = await c.fetchval(
                    "INSERT INTO report_families(run_id,idx,name,description,named_by,size,top_terms,stats,x,y,method) "
                    "VALUES($1,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,$9,$10,$11::jsonb) RETURNING id",
                    run, lab, nm["name"], nm["description"], nm["named_by"], sum(st["sources"].values()),
                    json.dumps(res["top"][lab]), json.dumps(st), float(res["xy"][lab][0]), float(res["xy"][lab][1]),
                    json.dumps(res["params"]))
            await c.copy_records_to_table(
                "sighting_family", columns=["sighting_id", "family_id", "distance", "typicality", "outlier",
                                            "resembles_explained"],
                records=[(r["id"], fam_id[res["labels"][i]], float(res["dist"][i]), float(res["flags"][i]["typicality"]),
                          bool(res["flags"][i]["outlier"]), bool(res["flags"][i]["resembles_explained"]))
                         for i, r in enumerate(res["rows"])])
    return run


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
    run = await store(repo, res, names)
    sizes = sorted(((sum(st["sources"].values()), names[lab]["name"]) for lab, st in res["stats"].items()), reverse=True)
    await say("largest: " + "; ".join(f"{n} ({s:,})" for s, n in sizes[:5]))
    return {"run": run, "k": res["k"], "n_rows": res["n_rows"], "n_clustered": res["n_clustered"],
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
        fams = await c.fetch("SELECT id, idx, name, description, named_by, size, top_terms, stats, x, y "
                             "FROM report_families WHERE run_id=$1 ORDER BY size DESC", run["id"])
    load_j = lambda v: json.loads(v) if isinstance(v, str) else v
    run = dict(run)
    run["params"], run["notes"] = load_j(run["params"]), load_j(run["notes"])
    return run, [{**dict(f), "top_terms": load_j(f["top_terms"]), "stats": load_j(f["stats"])} for f in fams]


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
