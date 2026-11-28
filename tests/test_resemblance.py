"""Which unexplained reports resemble explained ones: training, scoring, storage and the web page."""
import random

import httpx

from tests.test_analysis import _setup


def _rows():
    """Synthetic adjudicated reports: GEIPAN balloons and planets (French), documents with unexplained craft."""
    rng = random.Random(1)
    rows, i = [], 0

    def add(coll, summary, outcome, expl, shape=None, tod=None, event=None, country="France"):
        nonlocal i
        i += 1
        rows.append({"id": i, "summary": summary, "shape": shape, "color": None, "time_of_day": tod, "duration": "5 min",
                     "object_count": "1", "sensors": [], "outcome": outcome, "explanation": expl, "country": country,
                     "year": 1990 + rng.randint(0, 20), "date": None, "location": f"place {i}", "document_id": i,
                     "page_idx": 0, "coll": coll, "sky_basis": None, "event_id": event})
    for k in range(70):
        add("GEIPAN", "Une boule orange lumineuse silencieuse monte lentement puis disparait dans le ciel nocturne.",
            "resolved", "Ballon de type lanterne thaïlandaise", "sphere", "22:00", event=1000 + k // 2)
        add("GEIPAN", "Point lumineux tres brillant fixe bas sur l'horizon a l'ouest au crepuscule, scintille.",
            "resolved", "Planète Vénus", "light", "19:00")
    for k in range(80):
        add("UFO books", "A huge metallic disc-shaped craft hovered silently over the field then shot away at "
            "incredible speed, witnesses felt heat and the car engine stalled.", "unresolved", None, "disc",
            "afternoon", country="United States")
    for k in range(10):    # to be scored: unexplained, but described like the lanterns
        add("GEIPAN", "Une boule orange lumineuse silencieuse monte lentement et disparait, ciel nocturne.",
            "insufficient data", None, "sphere", "23:00")
    return rows


def test_train_and_score_pure():
    from dixie import resemblance as rs
    rows = _rows()
    assert rs.label(rows[0]) == "balloon / lantern" and rs.label(rows[1]) == "star / planet / moon"
    assert rs.label(rows[150]) == "unexplained" and rs.label(rows[-1]) is None
    assert "balloon" not in rs.description_words({"summary": "it turned out to be a weather balloon, orange glow",
                                                  "coll": "UFO books"})
    t = rs.train(rows)
    assert set(t["classes"]) == {"balloon / lantern", "star / planet / moon", "unexplained"}
    cv = t["metrics"]["grouped_cv"]["all"]
    assert cv["n"] == 220 and cv["accuracy"] > 0.8 and cv["auc_explained_vs_unexplained"] > 0.8
    assert "GEIPAN" in t["metrics"]["grouped_cv"]["by_source"] and t["metrics"]["calibration"]
    scored = rs.score(t)
    res = {s["sighting_id"]: s for s in scored if s["kind"] == "resembles"}
    lanterns_like = [res[r["id"]] for r in rows[-10:]]
    assert all(s["family"] == "balloon / lantern" and s["p"] > 0.5 for s in lanterns_like)
    nb = lanterns_like[0]["neighbours"]
    assert len(nb) == 3 and all(n["family"] == "balloon / lantern" for n in nb)
    assert lanterns_like[0]["top_features"] and lanterns_like[0]["stated"] == "insufficient data"
    # the unexplained discs were in training: scored out of fold, and they don't look like lanterns
    disc = res[rows[150]["id"]]
    assert disc["p_unexplained"] > 0.5


