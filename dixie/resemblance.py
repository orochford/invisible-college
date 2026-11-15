"""Which unexplained reports resemble explained ones: a ranked review list, never a verdict.

A simple, inspectable model (regularised multinomial logistic regression) learns, from reports that a source
adjudicated, what separates each explanation family (balloon / lantern, aircraft / drone, star / planet / moon,
satellite / rocket, meteor, hoax, …) from "unexplained". Features: the description's words (the same French→English
lexicon and judgement-word filter as report families), shape, part of day, duration, number of objects, sensors,
the sky and context checks (bright planet or Venus up, meteor-shower peak, launch, weather-balloon window,
cloud, fog), country, decade and source.

Honest evaluation: cross-validation grouped by incident (retellings of one incident never sit on both sides), and
leave-one-source-out (train on the other sources, test on this one), reported per source with calibration.
Then every unexplained / insufficient-data report is scored ("resembles explained <family> reports, p=…") with
the features that pushed it there and its three most similar explained reports; unexplained reports that were
in the training set are scored out-of-fold, so the model never grades its own answers. The reverse list holds
explained reports that look unlike their stated explanation (possible mislabels).

The records carry selection effects (what got investigated, by whom, to what standard); a high score means
"looks like reports that were explained", for a human to check.
"""
from __future__ import annotations

import json
import pickle
import re
import time
from collections import Counter, defaultdict
from datetime import datetime
from pathlib import Path

MODEL_VERSION = "lr-1"
MIN_CLASS = 25            # explanation families with fewer training reports join "other"
MIN_TOKENS = 3            # fewer descriptive words than this and no fields: not scored
SEED = 42
MISLABEL_P = 0.15         # explained reports whose stated family gets less than this out-of-fold…
MISLABEL_OTHER = 0.5      # …while another class gets more than this

TABLES = """
CREATE TABLE IF NOT EXISTS resemblance_runs (
    id SERIAL PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL DEFAULT now(), model_version TEXT NOT NULL,
    params JSONB NOT NULL DEFAULT '{}'::jsonb, metrics JSONB NOT NULL DEFAULT '{}'::jsonb,
    importances JSONB NOT NULL DEFAULT '{}'::jsonb, n_train INTEGER NOT NULL DEFAULT 0, seconds REAL);
CREATE TABLE IF NOT EXISTS resemblance_scores (
    sighting_id INTEGER NOT NULL REFERENCES sightings(id) ON DELETE CASCADE,
    kind TEXT NOT NULL,                       -- resembles | mislabel
    run_id INTEGER REFERENCES resemblance_runs(id) ON DELETE CASCADE,
    family TEXT NOT NULL, p REAL NOT NULL, p_unexplained REAL, stated TEXT, model_version TEXT NOT NULL,
    top_features JSONB NOT NULL DEFAULT '[]'::jsonb, neighbours JSONB NOT NULL DEFAULT '[]'::jsonb,
    PRIMARY KEY (sighting_id, kind));
CREATE INDEX IF NOT EXISTS resemblance_scores_rank ON resemblance_scores(kind, p DESC);
"""

SQL = """
SELECT s.id, s.summary, s.shape, s.color, s.time_of_day, s.duration, s.object_count, s.sensors, s.outcome,
       s.explanation, s.country, s.year, s.date, s.location, s.document_id, s.page_idx,
       coalesce(c.name, '(no collection)') AS coll,
       k.data->>'basis' AS sky_basis, k.data->>'sun_alt' AS sun_alt, k.data->'bodies' AS sky_bodies,
       k.data->'moon' AS sky_moon, k.data->'showers' AS sky_showers, k.data->'launches' AS sky_launches,
       k.data->'fireballs' AS ctx_fb, k.data->'radiosondes' AS ctx_rs, k.data->'weather' AS ctx_wx,
       (SELECT min(es.event_id) FROM event_sightings es WHERE es.sighting_id = s.id) AS event_id
FROM sightings s JOIN documents d ON d.id = s.document_id LEFT JOIN collections c ON c.id = d.collection_id
LEFT JOIN sky_checks k ON k.sighting_id = s.id
WHERE s.review IS DISTINCT FROM 'dropped' AND s.outcome IS NOT NULL ORDER BY s.id"""


# ------------------------------------------------------------------ labels and features
def label(row: dict) -> str | None:
    """'unexplained', an explanation family, or None (not adjudicated, or explained without a usable cause)."""
    from .web_trends import explanation_family, geipan_family, outcome_norm, source_group, verdict
    v = verdict(outcome_norm(row.get("outcome")))
    if v == "unexplained":
        return "unexplained"
    if v != "explained":
        return None
    if (row.get("outcome") or "").strip().lower() == "hoax":
        return "hoax"
    expl = row.get("explanation")
    fam = geipan_family(expl) if source_group(row.get("coll")) == "GEIPAN" else explanation_family(expl)
    return fam


def _slug(s: str) -> str:
    return re.sub(r"[^a-z0-9]+", "_", (s or "").lower()).strip("_")


def field_tokens(row: dict) -> list[str]:
    """Structured fields, sky/context facts, country, decade and source as tokens."""
    from . import families as fm
    from .web_trends import country_norm, ctx_flags, sky_flags, source_group
    out = list(fm.feature_tokens(row))
    sky = sky_flags(row)
    if sky:
        out.append("sky_checked")
        out += ["sky_" + _slug(k) for k, v in sky["flags"].items() if v]
    ctx = ctx_flags(row)
    if ctx:
        out += ["ctx_" + _slug(k) for k, v in ctx["flags"].items() if v]
    c = country_norm(row.get("country"))
    if c:
        out.append("country_" + _slug(c))
    if row.get("year"):
        out.append(f"dec_{(int(row['year']) // 10) * 10}s")
    out.append("src_" + _slug(source_group(row.get("coll"))))
    return out


# Words that name a cause rather than describe what was seen. An explained report often states its explanation in
# its summary ("turned out to be a weather balloon"), which would teach the model the label, not the observation;
# so they are left out and the model has to work from what was described. (Kept in a constant so it can be checked.)
CAUSE_WORDS = re.compile(
    r"^(balloon|balloons|lantern|lanterns|venus|jupiter|saturn|mars|sirius|planet|planets|star|stars|moon|meteor|"
    r"meteors|meteorite|fireball|fireballs|bolide|comet|satellite|satellites|starlink|iss|rocket|rockets|booster|"
    r"debris|reentry|re-entry|spacecraft|aircraft|airplane|airplanes|plane|planes|jet|jets|helicopter|helicopters|"
    r"drone|drones|blimp|airship|flare|flares|searchlight|searchlights|spotlight|laser|lasers|bird|birds|insect|"
    r"insects|kite|kites|mirage|reflection|reflections|optical|hoax|hoaxes|prank|fabricated|fake|forgery|exposed|"
    r"astronomical|explanation|explained|identified|attributed|misidentified|misidentification|mistaken|"
    r"conventional|mundane|probably|probable|possibly|likely)$")


def description_words(row: dict) -> list[str]:
    from . import families as fm
    return [w for w in fm.text_tokens(row) if not CAUSE_WORDS.match(w)]


def document(row: dict) -> tuple[str, str] | None:
    from . import families as fm
    if not fm.describable(row):
        return None
    words = description_words(row)
    fields = field_tokens(row)
    if len(words) < MIN_TOKENS and len([f for f in fields if not f.startswith(("src_", "dec_", "country_"))]) < 2:
        return None
    return " ".join(words), " ".join(fields)


READABLE = (("shape_", "shape: "), ("part_", "part of day: "), ("dur_", "duration: "), ("obj_", "objects: "),
            ("sensor_", "sensor: "), ("sky_", "sky: "), ("ctx_", "context: "), ("country_", "country: "),
            ("dec_", "decade: "), ("src_", "source: "))


def readable(feature: str) -> str:
    if feature.startswith("w:"):
        return f'word "{feature[2:]}"'
    f = feature[2:] if feature.startswith("f:") else feature
    for a, b in READABLE:
        if f.startswith(a):
            return b + f[len(a):].replace("_", " ")
    return f


# ------------------------------------------------------------------ training
def _vectorise(docs: list[tuple[str, str]], vecs=None):
    from scipy.sparse import hstack
    from sklearn.feature_extraction.text import CountVectorizer, TfidfVectorizer
    from sklearn.preprocessing import normalize
    if vecs is None:
        wv = TfidfVectorizer(token_pattern=r"[a-z][a-z'-]+", min_df=min(3, max(1, len(docs) // 100)), max_df=0.5,
                             max_features=20_000, sublinear_tf=True, ngram_range=(1, 2))
        fv = CountVectorizer(token_pattern=r"[a-z0-9_]+", binary=True, min_df=1)
        W = wv.fit_transform([d[0] for d in docs])
        try:
            F = fv.fit_transform([d[1] or "" for d in docs])
        except ValueError:
            fv = None
            F = None
        vecs = (wv, fv)
    else:
        wv, fv = vecs
        W = wv.transform([d[0] for d in docs])
        F = fv.transform([d[1] or "" for d in docs]) if fv is not None else None
    X = hstack([W, normalize(F) if F is not None else W[:, :0]]).tocsr()
    names = [f"w:{t}" for t in wv.get_feature_names_out()] + \
            ([f"f:{t}" for t in fv.get_feature_names_out()] if fv is not None else [])
    return X, vecs, names


def _model(C: float = 1.0):
    from sklearn.linear_model import LogisticRegression
    # no class weighting: the probabilities keep the real proportions, so p means what it says (checked by the
    # calibration plot); the ranking within a family is what the list uses
    return LogisticRegression(C=C, max_iter=3000, random_state=SEED)


def prepare(rows: list[dict]) -> dict:
    """Training rows (adjudicated, with a usable label and description) and the rows to score."""
    train, score = [], []
    for r in rows:
        d = document(r)
        if d is None:
            continue
        lab = label(r)
        from .web_trends import outcome_norm, verdict
        v = verdict(outcome_norm(r.get("outcome")))
        if lab is not None:
            train.append((r, d, lab))
        if v in ("unexplained", "insufficient data"):
            score.append((r, d))
    counts = Counter(lab for _, _, lab in train)
    merged = {lab for lab, n in counts.items() if n < MIN_CLASS and lab not in ("unexplained", "other")}
    train = [(r, d, "other" if lab in merged else lab) for r, d, lab in train]
    return {"train": train, "score": score, "merged_into_other": sorted(merged)}


def _groups(rows: list[dict]) -> list[str]:
    return [f"e{r['event_id']}" if r.get("event_id") else f"s{r['id']}" for r in rows]


def evaluate(X, y, rows, classes: list[str], folds: int = 5) -> tuple[dict, "object"]:
    """Out-of-fold probabilities (folds grouped by incident) and the metrics; leave-one-source-out too."""
    import numpy as np
    from sklearn.metrics import f1_score, roc_auc_score
    from sklearn.model_selection import GroupKFold
    from .web_trends import source_group
    y = np.asarray(y)
    groups = np.asarray(_groups(rows))
    src = np.asarray([source_group(r.get("coll")) for r in rows])
    oof = np.zeros((len(y), len(classes)))
    k = max(2, min(folds, len(set(groups))))
    for tr, te in GroupKFold(n_splits=k).split(X, y, groups):
        m = _model().fit(X[tr], y[tr])
        p = m.predict_proba(X[te])
        oof[np.ix_(te, [classes.index(c) for c in m.classes_])] = p
    ui = classes.index("unexplained") if "unexplained" in classes else None

    def block(mask, probs) -> dict:
        n = int(mask.sum())
        if not n:
            return {"n": 0}
        yt, pp = y[mask], probs[mask]
        pred = np.asarray(classes)[pp.argmax(axis=1)]
        out = {"n": n, "accuracy": round(float((pred == yt).mean()), 3),
               "macro_f1": round(float(f1_score(yt, pred, average="macro", zero_division=0)), 3),
               "classes": dict(Counter(yt.tolist()))}
        if ui is not None:
            is_expl = (yt != "unexplained").astype(int)
            p_expl = 1 - pp[:, ui]
            out["brier_explained"] = round(float(((p_expl - is_expl) ** 2).mean()), 3)
            if 0 < is_expl.sum() < n:
                out["auc_explained_vs_unexplained"] = round(float(roc_auc_score(is_expl, p_expl)), 3)
        return out

    metrics = {"grouped_cv": {"folds": k, "all": block(np.ones(len(y), bool), oof),
                              "by_source": {s: block(src == s, oof) for s in sorted(set(src))}}}
    # leave one source out: does what was learned from the other sources carry over?
    loso = {}
    for s in sorted(set(src)):
        te, tr = src == s, src != s
        if te.sum() < 20 or len(set(y[tr])) < 2:
            continue
        m = _model().fit(X[tr], y[tr])
        p = np.zeros((int(te.sum()), len(classes)))
        p[:, [classes.index(c) for c in m.classes_]] = m.predict_proba(X[te])
        full = np.zeros((len(y), len(classes)))
        full[te] = p
        loso[s] = block(te, full)
    metrics["leave_one_source_out"] = loso
    # calibration of "explained" (1 - p(unexplained)), out of fold
    if ui is not None:
        p_expl = 1 - oof[:, ui]
        is_expl = (y != "unexplained")
        bins = []
        for lo in np.arange(0, 1, 0.1):
            m_ = (p_expl >= lo) & (p_expl < lo + 0.1 + (1e-9 if lo >= 0.9 else 0))
            if m_.sum():
                bins.append({"from": round(float(lo), 1), "n": int(m_.sum()),
                             "predicted": round(float(p_expl[m_].mean()), 3),
                             "observed": round(float(is_expl[m_].mean()), 3)})
        metrics["calibration"] = bins
    return metrics, oof


def importances(model, names: list[str], top: int = 10) -> dict:
    import numpy as np
    out = {}
    for i, c in enumerate(model.classes_):
        coef = model.coef_[i]
        idx = np.argsort(-coef)[:top]
        out[str(c)] = [{"feature": names[j], "label": readable(names[j]), "weight": round(float(coef[j]), 3)}
                       for j in idx if coef[j] > 0]
    return out


def train(rows: list[dict]) -> dict:
    """Fit, evaluate and return everything needed to score and to show the method. Pure computation."""
    import numpy as np
    t0 = time.monotonic()
    prep = prepare(rows)
    tr = prep["train"]
    if len(tr) < 50 or len({lab for *_, lab in tr}) < 2:
        raise ValueError(f"only {len(tr)} adjudicated report(s) with a description: too few to train on")
    trows = [r for r, _, _ in tr]
    X, vecs, names = _vectorise([d for _, d, _ in tr])
    y = [lab for *_, lab in tr]
    classes = sorted(set(y))
    metrics, oof = evaluate(X, y, trows, classes)
    model = _model().fit(X, np.asarray(y))
    from .web_trends import source_group
    sizes: dict = defaultdict(Counter)
    for r, _, lab in tr:
        sizes[source_group(r.get("coll"))][lab] += 1
    return {"model": model, "vecs": vecs, "names": names, "classes": classes, "X": X, "y": y, "rows": trows,
            "oof": oof, "metrics": metrics, "importances": importances(model, names), "score": prep["score"],
            "merged_into_other": prep["merged_into_other"],
            "sizes": {s: dict(c) for s, c in sizes.items()}, "seconds": round(time.monotonic() - t0, 1)}


# ------------------------------------------------------------------ scoring
def _contrib(model, x, names: list[str], fam: str, top: int = 5) -> list[dict]:
    """Features that push this report toward `fam` rather than toward 'unexplained'."""
    import numpy as np
    cls = list(model.classes_)
    w = model.coef_[cls.index(fam)] - (model.coef_[cls.index("unexplained")] if "unexplained" in cls else 0)
    xr = x.toarray().ravel()
    c = xr * w
    idx = [j for j in np.argsort(-c)[:top] if c[j] > 0]
    return [{"feature": names[j], "label": readable(names[j]), "push": round(float(c[j]), 3)} for j in idx]


def _neighbours(S_row, train_rows, train_labels, fam: str | None, n: int = 3) -> list[dict]:
    import numpy as np
    order = np.argsort(-S_row)
    out = []
    for j in order:
        if fam and train_labels[j] != fam:
            continue
        r = train_rows[j]
        out.append({"id": r["id"], "family": train_labels[j], "similarity": round(float(S_row[j]), 3),
                    "date": r.get("date") or (str(r["year"]) if r.get("year") else None),
                    "place": ", ".join(x for x in (r.get("location"), r.get("country")) if x) or None,
                    "coll": r.get("coll"), "explanation": r.get("explanation"),
                    "summary": (r.get("summary") or "")[:240], "document_id": r.get("document_id"),
                    "page_idx": r.get("page_idx")})
        if len(out) >= n:
            break
    return out


def score(t: dict, limit_neighbours: int = 3) -> list[dict]:
    """Scores for the unexplained / insufficient-data reports, and the possible-mislabel list."""
    import numpy as np
    from sklearn.preprocessing import normalize
    model, classes = t["model"], t["classes"]
    expl_classes = [c for c in classes if c != "unexplained"]
    ui = classes.index("unexplained") if "unexplained" in classes else None
    y = np.asarray(t["y"])
    train_idx = {r["id"]: i for i, r in enumerate(t["rows"])}
    srows = [r for r, _ in t["score"]]
    Xs, _, _ = _vectorise([d for _, d in t["score"]], t["vecs"])
    P = np.zeros((len(srows), len(classes)))
    P[:, [classes.index(c) for c in model.classes_]] = model.predict_proba(Xs)
    for i, r in enumerate(srows):           # in the training set: use the out-of-fold answer instead
        j = train_idx.get(r["id"])
        if j is not None:
            P[i] = t["oof"][j]
    expl_mask = y != "unexplained"
    E = normalize(t["X"][expl_mask])
    erows = [r for r, m in zip(t["rows"], expl_mask) if m]
    elabels = y[expl_mask].tolist()
    out = []
    Sn = normalize(Xs)
    for start in range(0, len(srows), 2000):
        S = (Sn[start:start + 2000] @ E.T).toarray()
        for k, i in enumerate(range(start, min(start + 2000, len(srows)))):
            p = P[i]
            best = max(expl_classes, key=lambda c: p[classes.index(c)])
            r = srows[i]
            out.append({"sighting_id": r["id"], "kind": "resembles", "family": best,
                        "p": float(p[classes.index(best)]),
                        "p_unexplained": float(p[ui]) if ui is not None else None,
                        "stated": label(r) or "insufficient data",
                        "top_features": _contrib(model, Xs[i], t["names"], best),
                        "neighbours": _neighbours(S[k], erows, elabels, best, limit_neighbours)})
    # reverse list: explained reports whose stated family the model (out of fold) finds unlikely
    O = t["oof"]
    Xn = normalize(t["X"])
    for j, r in enumerate(t["rows"]):
        stated = t["y"][j]
        if stated == "unexplained" or stated not in classes:
            continue
        ps = O[j][classes.index(stated)]
        other = max((c for c in classes if c != stated), key=lambda c: O[j][classes.index(c)])
        po = O[j][classes.index(other)]
        if ps < MISLABEL_P and po > MISLABEL_OTHER:
            s_row = (Xn[j] @ E.T).toarray().ravel()
            out.append({"sighting_id": r["id"], "kind": "mislabel", "family": other, "p": float(po),
                        "p_unexplained": float(O[j][ui]) if ui is not None else None, "stated": stated,
                        "top_features": (_contrib(model, t["X"][j], t["names"], other) if other != "unexplained"
                                         else []),
                        "neighbours": [nb for nb in _neighbours(s_row, erows, elabels,
                                                                other if other != "unexplained" else None, 4)
                                       if nb["id"] != r["id"]][:limit_neighbours]})
    return out


# ------------------------------------------------------------------ storage
async def ensure_tables(repo) -> None:
    async with repo.db.acquire() as c:
        await c.execute(TABLES)


async def load(repo) -> list[dict]:
    async with repo.db.acquire() as c:
        return [dict(r) for r in await c.fetch(SQL)]


def model_path(ws: Path, run_id: int) -> Path:
    return ws / "models" / f"resemblance-{MODEL_VERSION}-run{run_id}.pkl"


async def build(repo, ws: Path, progress=None) -> dict:
    """Train, evaluate, score and store. Returns a summary."""
    async def say(m):
        if progress:
            await progress(m)
    await ensure_tables(repo)
    rows = await load(repo)
    await say(f"{len(rows):,} report(s) with an outcome; training…")
    t = train(rows)
    await say(f"trained on {len(t['rows']):,} report(s) in {t['seconds']} s; scoring {len(t['score']):,}…")
    t0 = time.monotonic()
    scored = score(t)
    params = {"model": "multinomial logistic regression, C=1, no class weighting",
              "features": "tf-idf of description words (1–2 grams, ≤20k, families.py lexicon and judgement-word "
                          "filter, words that name a cause left out) + binary fields: shape, part of day, duration, "
                          "objects, sensors, sky and context facts, country, decade, source",
              "cv": "5-fold grouped by incident (events), plus leave-one-source-out",
              "min_class": MIN_CLASS, "merged_into_other": t["merged_into_other"],
              "mislabel_rule": f"out-of-fold p(stated) < {MISLABEL_P} and another class > {MISLABEL_OTHER}",
              "sizes": t["sizes"], "classes": t["classes"], "n_scored": len(t["score"]),
              "score_seconds": round(time.monotonic() - t0, 1)}
    async with repo.db.acquire() as c:
        async with c.transaction():
            run_id = await c.fetchval(
                "INSERT INTO resemblance_runs(model_version, params, metrics, importances, n_train, seconds) "
                "VALUES($1,$2::jsonb,$3::jsonb,$4::jsonb,$5,$6) RETURNING id", MODEL_VERSION, json.dumps(params),
                json.dumps(t["metrics"]), json.dumps(t["importances"]), len(t["rows"]), t["seconds"])
            await c.execute("DELETE FROM resemblance_scores")
            # reports can disappear while this runs (an import replacing its rows): store only those still there
            alive = {r["id"] for r in await c.fetch("SELECT id FROM sightings WHERE id = ANY($1::int[])",
                                                    list({s["sighting_id"] for s in scored}))}
            gone = sum(1 for s in scored if s["sighting_id"] not in alive)
            scored = [s for s in scored if s["sighting_id"] in alive]
            await c.copy_records_to_table(
                "resemblance_scores",
                columns=["sighting_id", "kind", "run_id", "family", "p", "p_unexplained", "stated", "model_version",
                         "top_features", "neighbours"],
                records=[(s["sighting_id"], s["kind"], run_id, s["family"], s["p"], s["p_unexplained"], s["stated"],
                          MODEL_VERSION, json.dumps(s["top_features"]), json.dumps(s["neighbours"]))
                         for s in scored])
            # keep the three newest runs
            await c.execute("DELETE FROM resemblance_runs WHERE id NOT IN (SELECT id FROM resemblance_runs "
                            "ORDER BY id DESC LIMIT 3) AND id <> $1", run_id)
    path = model_path(ws, run_id)
    path.parent.mkdir(parents=True, exist_ok=True)
    with open(path, "wb") as f:
        pickle.dump({"model": t["model"], "vecs": t["vecs"], "names": t["names"], "classes": t["classes"],
                     "run_id": run_id, "created_at": datetime.now().isoformat()}, f)
    n_res = sum(1 for s in scored if s["kind"] == "resembles")
    if gone:
        await say(f"{gone} scored report(s) were removed while this ran (an import replacing rows); skipped")
    return {"run_id": run_id, "n_train": len(t["rows"]), "n_scored": n_res, "skipped_gone": gone,
            "n_mislabel": len(scored) - n_res, "seconds": t["seconds"] + params["score_seconds"],
            "metrics": t["metrics"], "sizes": t["sizes"], "importances": t["importances"]}


async def rescore(repo, ws: Path, progress=None) -> dict:
    """Score again with the newest saved model (no retraining): the out-of-fold answers aren't available, so
    reports that were in the training set keep their stored score and only the others are refreshed."""
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        run = await c.fetchrow("SELECT id FROM resemblance_runs ORDER BY id DESC LIMIT 1")
    if not run or not model_path(ws, run["id"]).exists():
        raise ValueError("no saved model: run `resemblance --train` first")
    with open(model_path(ws, run["id"]), "rb") as f:
        saved = pickle.load(f)        # our own file, written by build()
    rows = await load(repo)
    prep = prepare(rows)
    trained = {r["id"] for r, _, _ in prep["train"]}
    todo = [(r, d) for r, d in prep["score"] if r["id"] not in trained]
    if not todo:
        return {"rescored": 0}
    import numpy as np
    Xs, _, _ = _vectorise([d for _, d in todo], saved["vecs"])
    model, classes = saved["model"], saved["classes"]
    P = np.zeros((len(todo), len(classes)))
    P[:, [classes.index(c) for c in model.classes_]] = model.predict_proba(Xs)
    ui = classes.index("unexplained") if "unexplained" in classes else None
    expl = [c for c in classes if c != "unexplained"]
    recs = []
    for i, (r, _) in enumerate(todo):
        best = max(expl, key=lambda c: P[i][classes.index(c)])
        recs.append((r["id"], "resembles", run["id"], best, float(P[i][classes.index(best)]),
                     float(P[i][ui]) if ui is not None else None, label(r) or "insufficient data", MODEL_VERSION,
                     json.dumps(_contrib(model, Xs[i], saved["names"], best)), "[]"))
    async with repo.db.acquire() as c:
        await c.executemany(
            "INSERT INTO resemblance_scores(sighting_id,kind,run_id,family,p,p_unexplained,stated,model_version,"
            "top_features,neighbours) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10::jsonb) ON CONFLICT "
            "(sighting_id, kind) DO UPDATE SET run_id=EXCLUDED.run_id, family=EXCLUDED.family, p=EXCLUDED.p, "
            "p_unexplained=EXCLUDED.p_unexplained, top_features=EXCLUDED.top_features", recs)
    return {"rescored": len(recs)}


# ------------------------------------------------------------------ reading back
async def latest_run(repo) -> dict | None:
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        r = await c.fetchrow("SELECT * FROM resemblance_runs ORDER BY id DESC LIMIT 1")
    if not r:
        return None
    d = dict(r)
    for k in ("params", "metrics", "importances"):
        if isinstance(d[k], str):
            d[k] = json.loads(d[k])
    return d


LIST_SQL = """
SELECT r.sighting_id AS id, r.family, r.p, r.p_unexplained, r.stated, r.top_features, r.neighbours,
       s.date, s.year, s.location, s.country, s.summary, s.outcome, s.explanation, s.document_id, s.page_idx,
       coalesce(c.name, '(no collection)') AS coll
FROM resemblance_scores r JOIN sightings s ON s.id = r.sighting_id JOIN documents d ON d.id = s.document_id
LEFT JOIN collections c ON c.id = d.collection_id
WHERE r.kind = $1 AND ($2::text = '' OR r.family = $2) AND ($3::text = '' OR r.stated = $3)
ORDER BY r.p DESC, r.sighting_id LIMIT $4 OFFSET $5"""


async def ranked(repo, kind: str = "resembles", family: str = "", stated: str = "", limit: int = 100,
                 offset: int = 0) -> tuple[int, list[dict]]:
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        total = await c.fetchval("SELECT count(*) FROM resemblance_scores WHERE kind=$1 AND ($2::text='' OR "
                                 "family=$2) AND ($3::text='' OR stated=$3)", kind, family, stated)
        rows = [dict(r) for r in await c.fetch(LIST_SQL, kind, family, stated, limit, offset)]
    for r in rows:
        for k in ("top_features", "neighbours"):
            if isinstance(r[k], str):
                r[k] = json.loads(r[k])
    return total, rows


async def family_counts(repo, kind: str = "resembles", threshold: float = 0.5) -> list[dict]:
    await ensure_tables(repo)
    async with repo.db.acquire() as c:
        return [dict(r) for r in await c.fetch(
            "SELECT family, count(*) AS n, count(*) FILTER (WHERE p >= $2) AS strong FROM resemblance_scores "
            "WHERE kind=$1 GROUP BY family ORDER BY strong DESC, n DESC", kind, threshold)]
