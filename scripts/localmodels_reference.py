"""Local models agreement, Python side: the worker's fastembed embedder and reranker (dixie.local_embed,
dixie.rerank, the same calls /embed and /rerank make) over files the Go side (internal/localmodels
agreement_test.go) reads. No database, no server: run it in its own memory-capped scope, one model at a time.

    .venv/bin/python scripts/localmodels_reference.py embed --sample S.jsonl --queries Q.txt --out fe_embed.json
    .venv/bin/python scripts/localmodels_reference.py rerank --cands cands.json --out fe_rerank.json

embed: S.jsonl has {"id", "content"} per line; writes {"model", "chunks": {id: vector}, "queries": [vector]}.
rerank: cands.json is {"model", "queries": [{"query", "ids", "passages"}]}; writes {"model", "scores": [[...]]}.
ocr: RapidOCR (dixie.media.ocr_image_bytes, the worker's /ocr) on each page_*.png in DIR -> rapid_*.txt.
"""
import argparse
import json
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))


def main() -> None:
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)
    e = sub.add_parser("embed")
    e.add_argument("--sample", required=True)
    e.add_argument("--queries", required=True)
    e.add_argument("--model", default="BAAI/bge-m3")
    e.add_argument("--out", required=True)
    r = sub.add_parser("rerank")
    r.add_argument("--cands", required=True)
    r.add_argument("--out", required=True)
    o = sub.add_parser("ocr")
    o.add_argument("--dir", required=True)
    a = ap.parse_args()

    if a.cmd == "ocr":
        from dixie import media
        for png in sorted(Path(a.dir).glob("page_*.png")):
            t = time.time()
            text = media.ocr_image_bytes(png.read_bytes())
            (png.parent / png.name.replace("page_", "rapid_").replace(".png", ".txt")).write_text(text)
            print(f"{png.name}: {time.time() - t:.1f}s", flush=True)
        return

    if a.cmd == "embed":
        from dixie import local_embed
        rows = [json.loads(line) for line in open(a.sample, encoding="utf-8")]
        queries = [q.strip() for q in open(a.queries, encoding="utf-8") if q.strip()]
        t = time.time()
        qv = local_embed.embed_sync(a.model, queries)
        print(f"{len(queries)} queries in {time.time() - t:.1f}s", flush=True)
        chunks = {}
        t = time.time()
        for i in range(0, len(rows), 64):
            batch = rows[i:i + 64]
            for row, v in zip(batch, local_embed.embed_sync(a.model, [b["content"] for b in batch])):
                chunks[str(row["id"])] = v
            print(f"{i + len(batch)}/{len(rows)} chunks, {time.time() - t:.0f}s", flush=True)
        json.dump({"model": a.model, "chunks": chunks, "queries": qv}, open(a.out, "w"))
    else:
        from dixie import rerank
        c = json.load(open(a.cands, encoding="utf-8"))
        t = time.time()
        scores = [rerank.score_sync(c["model"], q["query"], q["passages"]) for q in c["queries"]]
        print(f"{len(scores)} queries reranked in {time.time() - t:.1f}s", flush=True)
        json.dump({"model": c["model"], "scores": scores}, open(a.out, "w"))


if __name__ == "__main__":
    main()
