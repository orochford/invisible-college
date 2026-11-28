"""Flaps: bursts of reports close in place and time, against each place's usual rate."""
import random
from datetime import date, timedelta

import httpx

from dixie import flaps as fp
from tests.test_analysis import _setup


def _rows():
    rng = random.Random(1)
    rows, k = [], 0

    def add(lat, lon, d, coll="NUFORC", doc=1, cat=True):
        nonlocal k
        k += 1
        rows.append({"id": k, "date": d.isoformat(), "day": d.toordinal(), "lat": lat, "lon": lon, "location": "X",
                     "region": "", "country": "USA", "shape": "light", "outcome": None, "explanation": None,
                     "summary": "a light", "document_id": doc, "coll": coll, "catalogue": cat, "event_id": None})
    start = date(2000, 1, 1)
    for i in range(3000):                      # a busy city: steady background, ~1 report a day, no burst
        add(40.0 + rng.uniform(-.2, .2), -100.0 + rng.uniform(-.2, .2), start + timedelta(days=rng.randrange(2190)))
    for i in range(300):                       # a quiet town: sparse background
        add(35.0 + rng.uniform(-.2, .2), -90.0 + rng.uniform(-.2, .2), start + timedelta(days=rng.randrange(2190)))
    burst = date(2003, 6, 10)
    for i in range(25):                        # ... and a burst there, from two sources
        add(35.0 + rng.uniform(-.1, .1), -90.0 + rng.uniform(-.1, .1), burst + timedelta(days=rng.randrange(3)),
            coll="NUFORC" if i % 3 else "UFO books", doc=1 if i % 3 else 2, cat=bool(i % 3))
    return rows


def test_scan_finds_the_burst_not_the_busy_city():
    rows = _rows()
    res = fp.scan(rows)
    assert len(res["flaps"]) == 1
    f = res["flaps"][0]
    d = fp.describe(f, res["source_days"])
    assert abs(d["lat"] - 35.0) < .3 and d["start"].startswith("2003-06")
    assert d["n_reports"] >= 25 and d["kind"] == "multi-source" and f["ratio"] > 10
    assert len(d["typical"]) == 10 and all(0 < t <= 1 for t in d["typicality"].values())


def test_kind_rules():
    rows = [{"id": i, "lat": 1.0, "lon": 1.0, "day": 700000, "location": "A", "region": "", "country": "",
             "shape": "", "outcome": None, "explanation": None, "summary": "", "document_id": 7, "coll": "UFO books",
             "catalogue": False, "event_id": 3 if i < 4 else None} for i in range(6)]
    f = {"members": rows, "d0": 700000, "d1": 700000}
    d = fp.describe(f, {})
    assert d["kind"] == "one document" and d["n_incidents"] == 3          # four retellings of one incident + 2
    for r in rows:
        r["catalogue"] = True
    assert fp.describe(f, {})["kind"] == "single source"                   # a catalogue files separate reports


