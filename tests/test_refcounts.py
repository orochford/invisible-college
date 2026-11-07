"""Reference counts: the versioned figures file and loading it."""
import json

import pytest

from dixie import refcounts as rc
from tests.test_analysis import _setup


def test_shipped_figures_are_cited():
    data = rc.read()
    assert data["counts"], "no figures"
    for c in data["counts"]:
        assert c["url"].startswith("http") and c["count"] >= 0 and c["kind"]
    canada = [c for c in data["counts"] if c["source"].startswith("Canadian UFO Survey")]
    assert {c["year"] for c in canada} >= set(range(1989, 2025))
    assert all(n["why"] for n in data["not_included"])


def test_rejects_uncited(tmp_path):
    p = tmp_path / "f.json"
    p.write_text(json.dumps({"counts": [{"source": "X", "year": 2020, "count": 5, "kind": "reports"}]}))
    with pytest.raises(ValueError, match="citation"):
        rc.read(p)


async def test_load_replaces(dsn, monkeypatch, tmp_path):
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        p = tmp_path / "f.json"
        figs = [{"source": "S", "year": y, "count": y - 2000, "kind": "reports", "url": "https://example.org/r",
                 "retrieved_at": "2026-11-07"} for y in (2020, 2021)]
        p.write_text(json.dumps({"counts": figs}))
        assert await rc.load(repo, p) == 2
        assert await rc.load(repo, p) == 2                     # loading again replaces, doesn't add
        rows = await rc.listing(repo)
        assert [(r["year"], r["count"]) for r in rows] == [(2020, 20), (2021, 21)]
        assert "S · reports: 2 figure(s), 2020–2021, total 41" in rc.describe(rows)
    finally:
        await db.close()
