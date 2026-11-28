"""RAG parity, Python side: run dixie.rag.RAG.search over fixed queries against a real database, read-only, and
write the ranked chunk ids as JSON for the Go side (internal/rag parity_test.go) to compare.

    DIXIE_WORKER_URL=http://127.0.0.1:8770 .venv/bin/python scripts/rag_parity.py \
        --dsn postgresql://dixie:dixie@127.0.0.1:5433/dixie --out /tmp/rag_parity_py.json

The connection is opened with default_transaction_read_only=on and plan_cache_mode=force_custom_plan: asyncpg's
cached prepared statements otherwise switch to Postgres' generic plan after five runs on a connection, and for the
vector search that plan is an exact sequential scan instead of the HNSW index, so which neighbours a query gets
would depend on the connection's history (the Go side plans every query with its values, as here). Also, migrations are not run, usage is not recorded
and the keyword-weight rebuild is refused (it would write): a stale chunk_lexemes table is reported instead.
By default each query runs once with top_k=20, which returns every reranked candidate: with top_k <= rag_candidates
the pipeline is the same (20 candidates fused and reranked) and the configured top_k (5) is its prefix, so one
pass compares both the head and the whole candidate order. --passes default,wide also runs the configured top_k.
"""
import argparse
import asyncio
import json
import os
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))


async def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--dsn", required=True)
    ap.add_argument("--queries", default=str(Path(__file__).with_name("rag_parity_queries.txt")))
    ap.add_argument("--out", required=True)
    ap.add_argument("--wide", type=int, default=20, help="top_k of the wide pass")
    ap.add_argument("--passes", default="wide", help="comma list of default, wide")
    a = ap.parse_args()
    if not os.environ.get("DIXIE_WORKER_URL"):
        sys.exit("set DIXIE_WORKER_URL (the worker runs the embedder and reranker)")

    import asyncpg
    from pgvector.asyncpg import register_vector

    from dixie import rag as ragmod
    from dixie.config import settings
    from dixie.repo import Repo

    class DB:
        def __init__(self, pool):
            self.pool = pool

        def acquire(self):
            return self.pool.acquire()

    pool = await asyncpg.create_pool(a.dsn, min_size=1, max_size=4, init=register_vector,
                                     server_settings={"default_transaction_read_only": "on",
                                                      "plan_cache_mode": "force_custom_plan"})
    repo = Repo(DB(pool))

    async def no_rebuild():
        raise RuntimeError("chunk_lexemes needs a rebuild (a write); refusing in the read-only parity run")
    repo.rebuild_lexemes = no_rebuild

    r = ragmod.RAG(repo)
    queries = [q.strip() for q in Path(a.queries).read_text().splitlines() if q.strip()]
    cfg = await r.config()
    out = {"config": cfg, "embedding_model": settings.dixie_embedding_model, "runs": []}
    part = Path(a.out + ".partial")
    if part.exists():                       # resume after a crash (the worker can be OOM-killed on a busy box)
        out["runs"] = json.loads(part.read_text())["runs"]
    done = {(r["query"], r["top_k"]) for r in out["runs"]}
    passes = {"default": None, "wide": a.wide}
    for top_k in [passes[p] for p in a.passes.split(",")]:
        for q in queries:
            if (q, top_k or cfg["top_k"]) in done:
                continue
            t0 = time.monotonic()
            chunks = await r.search(q, top_k)
            out["runs"].append({
                "query": q, "top_k": top_k or cfg["top_k"], "rerank_error": r.last_rerank_error,
                "ms": int((time.monotonic() - t0) * 1000),
                "chunks": [{"id": c.id, "document_id": c.document_id, "title": c.document_title, "where": c.where,
                            "score": c.score, "relevance": c.relevance} for c in chunks]})
            part.write_text(json.dumps(out))
            print(f"{top_k or cfg['top_k']:>3} {len(chunks):>2} {out['runs'][-1]['ms']:>6}ms  {q}", file=sys.stderr)
    Path(a.out).write_text(json.dumps(out, indent=1))
    part.unlink(missing_ok=True)
    await pool.close()


if __name__ == "__main__":
    asyncio.run(main())
