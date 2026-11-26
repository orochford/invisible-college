"""usage.attach: every model call recorded to the database with its cost; a missing sink warns once."""
import logging

from tests.test_analysis import _setup


async def test_attach_records_with_cost(dsn, monkeypatch, tmp_path):
    from dixie import usage
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    monkeypatch.setattr(usage, "SINK", None)
    monkeypatch.setattr(usage, "PRICES", {})
    try:
        async with db.acquire() as c:
            await c.execute("INSERT INTO model_aliases(alias, model, price_in, price_out) VALUES('paidx', 'x/paid', 2.0, 10.0) "
                            "ON CONFLICT (alias) DO UPDATE SET price_in=2.0, price_out=10.0")
        await usage.attach(repo)
        assert usage.PRICES["x/paid"] == (2.0, 10.0)
        rec = usage.from_usage({"prompt_tokens": 1_000_000, "completion_tokens": 100_000}, "x/paid", "graph", None, None, 0.0)
        await usage.record(rec)
        async with db.acquire() as c:
            row = await c.fetchrow("SELECT kind, cost_usd FROM llm_usage WHERE model='x/paid'")
        assert row["kind"] == "graph" and abs(row["cost_usd"] - 3.0) < 1e-9
    finally:
        await db.close()


async def test_no_sink_warns_once(monkeypatch, caplog):
    from dixie import usage
    monkeypatch.setattr(usage, "SINK", None)
    monkeypatch.setattr(usage, "_warned", False)
    with caplog.at_level(logging.WARNING, logger="dixie.usage"):
        await usage.record(usage.UsageRecord(model="m", kind="chat"))
        await usage.record(usage.UsageRecord(model="m", kind="chat"))
    assert sum("not being recorded" in r.message for r in caplog.records) == 1
