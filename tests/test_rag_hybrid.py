"""Hybrid retrieval: keyword hits fused with embedding hits, the idf weighting, reranking and its failure path."""
import pytest

from dixie.config import settings
from dixie.db import Database
from dixie.models import Chunk
from dixie.rag import RAG, fuse
from dixie.repo import Repo

from test_collections import fake_embedder


@pytest.fixture
async def env(dsn, monkeypatch, tmp_path):
    fake_embedder(monkeypatch)
    RAG._lexeme_check = 0.0
    db = Database(dsn)
    await db.connect()
    repo = Repo(db)
    await repo.seed_defaults()
    rag = RAG(repo, tmp_path / "ws")
    for i in range(30):   # filler that shares the common words, so "ufo"/"report" are not rare
        await rag.ingest_text(f"filler {i}", f"mem://f{i}", f"UFO report number {i} about lights in the sky")
    await rag.ingest_text("halt", "mem://halt", "Lieutenant Colonel Halt wrote the Rendlesham memorandum")
    yield repo, rag
    await db.close()


def ch(i: int) -> Chunk:
    return Chunk(id=i, document_id=i, document_title=str(i), idx=0, content=str(i))


def test_fuse_rewards_rank_in_either_list_and_both():
    out = [c.id for c in fuse([[ch(1), ch(2), ch(3)], [ch(3), ch(4)]])]
    assert out[0] == 3                       # in both lists
    assert set(out) == {1, 2, 3, 4} and len(out) == 4


async def test_keyword_search_finds_rare_names_and_skips_common_terms(env):
    repo, rag = env
    await repo.rebuild_lexemes()
    [vec] = await __import__("dixie.llm", fromlist=["embed"]).embed("x", ["Rendlesham"])
    hits = await repo.keyword_chunks("Rendlesham memo by Halt", vec, 5)
    assert hits and hits[0].document_title == "halt"
    assert await repo.keyword_chunks("UFO report", vec, 5) == []      # only common terms: left to embeddings


async def test_hybrid_search_surfaces_keyword_hit_and_builds_weights(env):
    repo, rag = env
    hits = await rag.search("what did Halt say at Rendlesham", top_k=3, collections=[])
    assert "halt" in {h.document_title for h in hits}
    assert not await repo.lexemes_stale()                               # built on first use


async def test_reranker_orders_by_relevance(env, monkeypatch):
    repo, rag = env
    import dixie.rerank as rr
    monkeypatch.setattr(settings, "dixie_rerank_model", "fake")

    async def score(model, query, passages):
        return [0.9 if "Halt" in p else 0.1 for p in passages]
    monkeypatch.setattr(rr, "score", score)
    hits = await rag.search("the memorandum about lights in the sky", top_k=2, collections=[])
    assert hits[0].document_title == "halt" and hits[0].relevance == 0.9
    assert rag.last_rerank_error is None


async def test_reranker_failure_is_reported_not_silent(env, monkeypatch):
    repo, rag = env
    import dixie.rerank as rr
    monkeypatch.setattr(settings, "dixie_rerank_model", "no/such-model")
    monkeypatch.setattr(rr, "_encoder", lambda m: (_ for _ in ()).throw(ValueError("not supported")))
    hits = await rag.search("Rendlesham", top_k=2, collections=[])
    assert hits and all(h.relevance is None for h in hits)
    assert "not supported" in rag.last_rerank_error


def test_local_embed_prefix_routes_to_fastembed(monkeypatch):
    import asyncio
    import dixie.llm as llm
    import dixie.local_embed as le
    monkeypatch.setattr(le, "embed_sync", lambda name, texts: [[float(len(name))] for _ in texts])
    assert asyncio.run(llm._embed("fastembed/BAAI/bge-m3", ["a", "b"])) == [[11.0], [11.0]]
