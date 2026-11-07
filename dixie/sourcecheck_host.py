"""Dixie's side of the vendored source-check package (dixie/sourcecheck, spec docs/sourcecheck/).

The package checks whether a page a sentence cites says what the sentence claims, by text matching
against the fetched page: no model in any verdict. It talks to its application only through the
``Host`` protocol, implemented here once:

- articles are Dixie's knowledge-base documents, matched by URL, so a page already in the library is
  checked against the stored text without a fetch;
- runs, captures and checks go to the package's six append-only tables in the profile's database;
- fetch routes: stored text, Bluesky's public API, a direct fetch behind the package's SSRF guard, and
  Bright Data when DIXIE_SOURCECHECK_BRIGHTDATA=1 (paid, off by default);
- the optional ``jev_paraphrase`` method reads with the local ``jev`` endpoint (JEV_API_BASE) using
  the OpenJev decision protocol; its reading is shown beside a verdict and never changes it.

Every check runs on its own thread with its own event loop and database engine. The package calls
``Host.jev`` synchronously, so a model call must never block the TUI's loop.
"""
from __future__ import annotations

import asyncio
import json
import math
import os
import re
from typing import Any, Dict, List, Optional

from .sourcecheck.fetchers import BlueskyFetcher, CallableFetcher, DirectFetcher, StoredFetcher
from .sourcecheck.host import ArticleRef

POLICIES = ("interactive_advisory", "open_web_research", "customer_report_strict")
DEFAULT_POLICY = "open_web_research"     # Dixie researches the open web; unknown URLs are not failures
MAX_CITATIONS = 60
_SCHEMA_READY: set[str] = set()


def _sa_dsn(dsn: str) -> str:
    return re.sub(r"^postgres(ql)?://", "postgresql+asyncpg://", dsn, count=1)


class DixieHost:
    def __init__(self, dsn: str, site: str):
        from sqlalchemy.ext.asyncio import async_sessionmaker, create_async_engine

        from .sourcecheck.store import SqlStore

        self.dsn = dsn
        self.site = site
        self.engine = create_async_engine(_sa_dsn(dsn), pool_size=4, max_overflow=2)
        self.sessions = async_sessionmaker(self.engine, expire_on_commit=False)
        self._store = SqlStore(self.sessions)

    # ── schema: the package's tables, append-only trigger and default policies ──
    async def ensure_schema(self) -> None:
        if self.dsn in _SCHEMA_READY:
            return
        import sqlalchemy as sa

        from .sourcecheck.store import APPEND_ONLY_TABLES, metadata

        async with self.engine.begin() as conn:
            await conn.run_sync(metadata.create_all)
            await conn.execute(sa.text("""
                CREATE OR REPLACE FUNCTION sourcecheck_refuse_change() RETURNS trigger AS $$
                BEGIN
                    RAISE EXCEPTION 'source check tables are append-only (%.%)', TG_TABLE_NAME, TG_OP;
                END;
                $$ LANGUAGE plpgsql"""))
            for t in APPEND_ONLY_TABLES:
                await conn.execute(sa.text(f"DROP TRIGGER IF EXISTS {t}_append_only ON {t}"))
                await conn.execute(sa.text(f"CREATE TRIGGER {t}_append_only BEFORE UPDATE OR DELETE ON {t} "
                                           f"FOR EACH ROW EXECUTE FUNCTION sourcecheck_refuse_change()"))
            for name, definition in (
                ("customer_report_strict", {"hold_on": ["contradicted", "unsupported", "unreachable"],
                                            "unchecked_holds": True, "allow_open_web": False}),
                ("interactive_advisory", {"hold_on": ["contradicted"], "unchecked_holds": False,
                                          "allow_open_web": False}),
                ("open_web_research", {"hold_on": ["contradicted", "unsupported"], "unchecked_holds": False,
                                       "allow_open_web": True}),
            ):
                await conn.execute(sa.text(
                    "INSERT INTO source_check_policies (name, definition, created_by) "
                    "SELECT CAST(:n AS text), CAST(:d AS json), 'dixie' "
                    "WHERE NOT EXISTS (SELECT 1 FROM source_check_policies WHERE name = CAST(:n AS text))"),
                    {"n": name, "d": json.dumps(definition)})
        _SCHEMA_READY.add(self.dsn)

    async def close(self) -> None:
        await self.engine.dispose()

    # ── articles: Dixie's knowledge base ──
    async def lookup_article(self, canonical_url: str, variants: List[str]) -> Optional[ArticleRef]:
        import sqlalchemy as sa

        urls = list(dict.fromkeys([canonical_url, *variants]))
        async with self.sessions() as s:
            row = (await s.execute(sa.text(
                "SELECT id, coalesce(url, source) AS url, title, published, (url = ANY(:v) OR source = ANY(:v)) AS direct "
                "FROM documents WHERE url = ANY(:v) OR source = ANY(:v) ORDER BY direct DESC, id DESC LIMIT 1"),
                {"v": urls})).mappings().first()
        if not row:
            return None
        return ArticleRef(id=int(row["id"]), url=row["url"], title=row["title"], published=row["published"],
                          matched_by="uri" if row["url"] in (canonical_url, *variants) else "alias")

    async def stored_text(self, article: ArticleRef) -> Optional[str]:
        import sqlalchemy as sa

        async with self.sessions() as s:
            rows = (await s.execute(sa.text("SELECT text FROM doc_pages WHERE document_id = :i ORDER BY idx"),
                                    {"i": int(article.id)})).scalars().all()
        return "\n\n".join(rows) if rows else None

    # ── storage, budget, settings ──
    def store(self):
        return self._store

    def reserve(self, provider: str) -> Optional[str]:
        if provider == "brightdata_web":
            if os.getenv("DIXIE_SOURCECHECK_BRIGHTDATA", "0").lower() not in ("1", "true", "yes"):
                return "Bright Data route is off (set DIXIE_SOURCECHECK_BRIGHTDATA=1 to allow paid fetches)"
            if not os.getenv("BRIGHTDATA_API_KEY"):
                return "BRIGHTDATA_API_KEY is not set (/key BRIGHTDATA_API_KEY)"
            if not os.getenv("BRIGHTDATA_ZONE"):
                return "BRIGHTDATA_ZONE is not set (your Web Unlocker zone name)"
        return None

    def setting(self, key: str, default: Any = None) -> Any:
        return os.getenv(key, default)

    # ── fetch routes ──
    def fetchers(self) -> List[Any]:
        async def brightdata(url: str) -> Dict[str, Any]:
            import httpx

            async with httpx.AsyncClient(timeout=60) as client:
                r = await client.post("https://api.brightdata.com/request",
                                      headers={"Authorization": f"Bearer {os.environ['BRIGHTDATA_API_KEY']}"},
                                      json={"zone": os.environ["BRIGHTDATA_ZONE"], "url": url, "format": "raw"})
            if r.status_code != 200 or not r.text.strip():
                return {"error": f"Bright Data HTTP {r.status_code}", "retryable": r.status_code >= 500}
            return {"status": 200, "html": r.text}

        return [StoredFetcher(self), BlueskyFetcher(), DirectFetcher(),
                CallableFetcher("brightdata", brightdata, provider="brightdata_web", host=self)]

    # ── optional model reader for jev_paraphrase (never part of a verdict) ──
    def jev(self, state: Dict[str, Any], questions: Dict[str, Dict[str, Any]], *, use_case: str) -> Optional[Dict[str, Any]]:
        base = os.getenv("JEV_API_BASE")
        if not base:
            return None
        import httpx

        from .tools import LABELS, decision_messages

        state_text = f"Claim:\n{state.get('claim', '')}\n\n" + "\n\n".join(
            f"sources[{i}] ({s.get('ref')}):\n{s.get('text', '')}" for i, s in enumerate(state.get("sources") or []))
        answers: Dict[str, Any] = {}
        with httpx.Client(timeout=120) as client:
            for key, q in questions.items():
                criteria = q.get("criteria") or {}
                names = list(criteria)
                options = [f"{n}: {criteria[n]}" for n in names]
                labels = LABELS[:len(options)]
                body = {"model": os.getenv("JEV_MODEL", "minicpm5-2b"),
                        "messages": decision_messages(state_text, q.get("instructions", key), options, "direct"),
                        "max_tokens": 1, "temperature": 1, "logprobs": True, "top_logprobs": 20,
                        "grammar": "root ::= " + " | ".join(f'"{l}"' for l in labels),
                        "chat_template_kwargs": {"enable_thinking": False}}
                r = client.post(f"{base.rstrip('/')}/chat/completions", json=body,
                                headers={"Authorization": f"Bearer {os.getenv('JEV_API_KEY', 'none')}"})
                r.raise_for_status()
                tops = r.json()["choices"][0]["logprobs"]["content"][0]["top_logprobs"]
                found = {}
                for t in tops:
                    tok = t["token"].strip()
                    if tok in labels and tok not in found:
                        found[tok] = t["logprob"]
                floor = min(t["logprob"] for t in tops) - 2.0
                logits = [found.get(l, floor) for l in labels]
                m = max(logits)
                ex = [math.exp(v - m) for v in logits]
                probs = {n: e / sum(ex) for n, e in zip(names, ex)}
                if q.get("type") == "noul":
                    answers[key] = {"noul": probs.get("true", 0.0)}
                else:
                    answers[key] = {"choice": max(probs, key=probs.get), "probabilities": probs}
        return {"answers": answers, "model": f"jev:{os.getenv('JEV_MODEL', 'minicpm5-2b')}"}


# ── citations from free text (ported from the monolith's chat hook) ───────────

# [title](url), also with one level of brackets in the title, as in numbered citations [[3]](url)
_LINK_RE = re.compile(r"\[((?:[^\[\]\n]|\[[^\[\]\n]*\])+)\]\((https?://[^)\s]+)\)")
_SENT_RE = re.compile(r"(?<=[.!?])\s+(?=[A-Z0-9\"'*(\[])")


def sentences(text: str) -> List[str]:
    text = re.sub(r"^#+.*$", "", text or "", flags=re.M)
    text = re.sub(r"\*\*|__", "", text)
    out: List[str] = []
    for para in re.split(r"\n\s*\n", text):
        para = " ".join(para.split())
        if not para:
            continue
        para = re.sub(r"([.!?])\s*(\((?:\[[^\]]+\]\([^)]+\)[,;\s]*)+\))", r" \2\1", para)
        out.extend(s for s in _SENT_RE.split(para) if s.strip())
    return out


def citations_from_text(content: str, *, own_hosts: Optional[List[str]] = None,
                        max_citations: int = MAX_CITATIONS) -> List[Dict[str, Any]]:
    """Every sentence with a markdown link becomes one citation per link: {ref, url, claim, title}."""
    from .sourcecheck.urls import host_of

    own = own_hosts or []
    out: List[Dict[str, Any]] = []
    seen = set()
    for sent in sentences(content):
        links = _LINK_RE.findall(sent)
        if not links:
            continue
        claim = re.sub(r"\(\s*(?:\[[^\]\n]+\]\([^)\s]+\)[,;\s]*)+\)", "", sent)
        claim = _LINK_RE.sub(lambda m: m.group(1), claim)
        claim = re.sub(r"\(\s*\)", "", claim)
        claim = re.sub(r"\[(?:\d+(?:\s*,\s*\d+)*|FACT|INFERRED|HYPOTHESIS)\]", "", claim)   # citation and evidence marks
        claim = re.sub(r"\s+([.,;])", r"\1", " ".join(claim.split())).strip()
        if len(claim) < 25:
            continue
        for title, url in links:
            if any(host_of(url).endswith(h) for h in own):
                continue
            if (url, claim) in seen:
                continue
            seen.add((url, claim))
            out.append({"ref": f"L{len(out) + 1}", "url": url, "claim": claim, "title": title.strip()})
            if len(out) >= max_citations:
                return out
    return out


# ── entry points: each runs on its own thread and loop ────────────────────────

def _in_thread(coro_fn, *args, **kwargs):
    return asyncio.to_thread(lambda: asyncio.run(coro_fn(*args, **kwargs)))


async def _check(dsn: str, site: str, citations: List[Dict[str, Any]], policy: str, methods: Optional[List[str]],
                 document_ref: str, trigger: str, triggered_by: str, deadline_s: float) -> Dict[str, Any]:
    import dataclasses

    from .sourcecheck.runner import check_document, resolve_policy
    from .sourcecheck.types import Budget, Citation, Document

    host = DixieHost(dsn, site)
    try:
        await host.ensure_schema()
        cits = [Citation(ref=str(c.get("ref") or f"C{i}"), url=str(c["url"]).strip(),
                         claim_text=str(c["claim"]).strip(),
                         printed_title=(str(c["title"]).strip() if c.get("title") else None),
                         quote=(str(c["quote"]).strip() if c.get("quote") else None))
                for i, c in enumerate(citations, 1)]
        pol = await resolve_policy(policy, host.store())
        if methods:
            pol = dataclasses.replace(pol, name=f"{pol.name}+custom", methods=list(methods))
        doc = Document(caller="dixie", document_ref=document_ref, site=site, citations=cits, policy=pol,
                       budget=Budget(deadline_s=deadline_s), trigger_kind=trigger, triggered_by=triggered_by)
        res = await check_document(doc, host=host)
        return res.to_dict()
    finally:
        await host.close()


async def check_citations(dsn: str, site: str, citations: List[Dict[str, Any]], *, policy: str = DEFAULT_POLICY,
                          methods: Optional[List[str]] = None, document_ref: str = "dixie", trigger: str = "tool",
                          triggered_by: str = "dixie", deadline_s: float = 90.0) -> Dict[str, Any]:
    if not citations:
        raise ValueError("no citations to check")
    if len(citations) > MAX_CITATIONS:
        raise ValueError(f"at most {MAX_CITATIONS} citations per check")
    for i, c in enumerate(citations, 1):
        if not str(c.get("url") or "").startswith(("http://", "https://")) or not str(c.get("claim") or "").strip():
            raise ValueError(f"citation {i}: an http(s) url and a claim are required")
    if policy not in POLICIES:
        raise ValueError(f"policy must be one of {', '.join(POLICIES)}")
    return await _in_thread(_check, dsn, site, citations, policy, methods, document_ref, trigger, triggered_by,
                            deadline_s)


async def _page(dsn: str, site: str, url: str, fresh: bool) -> Dict[str, Any]:
    from .sourcecheck.pages import check_page
    from .sourcecheck.types import Budget

    host = DixieHost(dsn, site)
    try:
        await host.ensure_schema()
        rec = await check_page(url, host=host, budget=Budget(fresh=fresh))
        return rec.to_dict()
    finally:
        await host.close()


async def check_page_url(dsn: str, site: str, url: str, *, fresh: bool = False) -> Dict[str, Any]:
    if not url.startswith(("http://", "https://")):
        raise ValueError("an http(s) url is required")
    return await _in_thread(_page, dsn, site, url, fresh)


# ── presentation ─────────────────────────────────────────────────────────────

VERDICT_MARK = {"verified": "✅", "partial": "🟡", "unsupported": "❌", "unreachable": "⛔", "unchecked": "❔",
                "contradicted": "❌"}


def summarize(result: Dict[str, Any]) -> Dict[str, Any]:
    """The compact shape tools return to models (mirrors the MCP check_sources output)."""
    keep = ("quote", "match", "found", "missing", "outside_body", "printed", "page_title", "status", "final_url",
            "probabilities", "chunk_text")
    return {
        "run_id": result.get("run_id"), "verdict": result.get("verdict"),
        "policy": (result.get("policy") or {}).get("name"),
        "sentences": [{"claim": s["claim_text"], "verdict": s["verdict"], "why": s["why"]}
                      for s in result.get("sentences", [])],
        "citations": [{"ref": c["ref"], "url": c["url"], "verdict": c["verdict"], "why": c["why"],
                       "findings": [{"check": f["check"], "outcome": f["outcome"], "why": f["why"],
                                     "evidence": {k: v for k, v in (f.get("evidence") or {}).items() if k in keep}}
                                    for f in c.get("findings", [])
                                    if not (f["check"] == "paraphrase" and f["outcome"] == "not_requested")]}
                      for c in result.get("citations", [])],
        "pages": [{"url": p["url"], "liveness": p.get("liveness"), "quality": p.get("quality"),
                   "identity": p.get("identity"), "page_title": p.get("page_title"),
                   "fetched_via": (p.get("capture") or {}).get("method")} for p in result.get("pages", [])],
        "skipped": result.get("skipped"),
    }


def render_markdown(result: Dict[str, Any]) -> str:
    s = summarize(result)
    lines = [f"**Source check: {s['verdict']}** · policy `{s['policy']}` · run {s['run_id']}", ""]
    for c in s["citations"]:
        lines.append(f"- {VERDICT_MARK.get(c['verdict'], '•')} **{c['verdict']}** [{c['ref']}] {c['url']}")
        lines.append(f"  {c['why']}")
        para = next((f for f in c["findings"] if f["check"] == "paraphrase"), None)
        if para:
            lines.append(f"  _jev reading (not part of the verdict): {para['outcome']}_")
    pages = {p["url"]: p for p in s["pages"]}
    if pages:
        lines.append("")
        lines.append("Pages: " + "; ".join(f"{u} → {p['liveness']}, {p['quality']} via {p['fetched_via'] or '-'}"
                                           for u, p in pages.items()))
    return "\n".join(lines)
