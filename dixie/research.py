"""Deep research reports: plan, gather, read, write, verify, keep.

1. Plan       the big model turns a topic into research questions and web queries.
2. Gather     library passages (optionally limited to a #tag, e.g. one document drop) and web results;
              web pages chosen are imported into the library, tagged for this report, so they can be read,
              annotated and re-checked later.
3. Read       the small model pulls claims with verbatim quotes from each source. Quotes are located in
              the stored text; unlocated quotes are dropped. Located ones are saved as highlights.
4. Write      the big model writes a cited report from those notes only, marking each claim
              [FACT] / [INFERRED] / [HYPOTHESIS].
5. Verify     web citations are checked by sourcecheck; the verdicts are appended.
6. Keep       the report goes to <workspace>/reports/ and into the library; the graph is built from the
              highlights, so every entity points back to a primary source, not to the report.
Depth 'deep' adds a second round: the model lists gaps, new queries are run, the report is rewritten.
"""
from __future__ import annotations

import asyncio
import json
import re
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field
from datetime import datetime
from pathlib import Path
from urllib.parse import urlparse

from . import llm
from .repo import normalize_tags

Progress = Callable[[str], Awaitable[None]] | None

DEPTHS = {"quick": {"questions": 3, "sources": 6, "per_query": 5, "rounds": 1},
          "standard": {"questions": 5, "sources": 12, "per_query": 6, "rounds": 1},
          "deep": {"questions": 7, "sources": 20, "per_query": 8, "rounds": 2}}
PREFERRED = (".gov", ".mil", ".edu", "archives.", "congress.", "nasa.", "europa.eu", "who.int", "un.org",
             "reuters.", "apnews.", "bbc.", "nytimes.", "washingtonpost.", "theguardian.", "nature.com", "science.org",
             "arxiv.org", "jstor.", "wikipedia.org")
AVOID = ("youtube.com", "facebook.com", "instagram.com", "tiktok.com", "pinterest.", "x.com", "twitter.com",
         "linkedin.com", "amazon.", "quora.com")


@dataclass
class ResearchOptions:
    depth: str = "standard"
    library_tags: list[str] = field(default_factory=list)   # limit library search, e.g. ["nimitz"]
    library_collections: list[int] = field(default_factory=list)   # limit library search to these collections
    collection: str = "Research"          # where imported web sources and the report are kept
    use_web: bool = True
    use_library: bool = True
    plan_model: str = "big"
    read_model: str = "small"
    write_model: str = "big"
    graph: bool = True
    verify: bool = True
    created_by: str = "research"


@dataclass
class Source:
    n: int
    doc_id: int
    title: str
    url: str | None
    origin: str                   # web | library
    notes: list[dict] = field(default_factory=list)


@dataclass
class ResearchResult:
    topic: str
    report: str
    path: Path
    doc_id: int | None
    sources: list[Source]
    verification: str = ""
    tag: str = ""


def slugify(text: str, limit: int = 48) -> str:
    s = re.sub(r"[^a-z0-9]+", "-", text.lower()).strip("-")
    return s[:limit].rstrip("-") or "topic"


def _json(text: str):
    text = re.sub(r"^<think>[\s\S]*?</think>\s*", "", (text or "").strip(), flags=re.I)
    text = re.sub(r"^```(?:json)?|```$", "", text.strip(), flags=re.M).strip()
    m = re.search(r"[\[{][\s\S]*[\]}]", text)
    if not m:
        raise ValueError("no JSON in reply")
    return json.loads(m.group(0))


def rank_urls(results: list[tuple[str, str, str]], limit: int, per_domain: int = 2) -> list[tuple[str, str, str]]:
    """Prefer primary and established sources, skip social/video/shops, cap per domain."""
    def score(item):
        host = urlparse(item[1]).netloc.lower()
        return (0 if any(p in host for p in PREFERRED) else 1)
    seen, per, out = set(), {}, []
    for item in sorted(results, key=score):
        url = item[1].split("#")[0]
        host = urlparse(url).netloc.lower().removeprefix("www.")
        if url in seen or any(a in host for a in AVOID) or url.lower().endswith((".mp4", ".mp3", ".zip")):
            continue
        if per.get(host, 0) >= per_domain:
            continue
        seen.add(url)
        per[host] = per.get(host, 0) + 1
        out.append((item[0], url, item[2]))
        if len(out) >= limit:
            break
    return out


def parse_search(text: str) -> list[tuple[str, str, str]]:
    """web_search output -> [(title, url, snippet)]."""
    out = []
    for block in re.split(r"\n(?=\d+\. )", text):
        lines = [ln.strip() for ln in block.strip().splitlines()]
        if len(lines) >= 2 and lines[1].startswith("http"):
            out.append((re.sub(r"^\d+\.\s*", "", lines[0]), lines[1], " ".join(lines[2:])))
    return out


PLAN_PROMPT = """You are planning a research report.
Topic: {topic}
{library}
Write {n} research questions that together answer the topic well (who, what, when, evidence, competing
explanations, open issues), and {q} web search queries likely to find primary sources (official documents,
hearings, reports) and serious reporting. Return JSON only:
{{"title": "...", "questions": ["..."], "queries": ["..."]}}"""

READ_PROMPT = """Research questions:
{questions}

Source [{n}]: "{title}"
{text}

From this source only, extract up to {k} notes that help answer the questions. Each note: the question
number, a one-sentence claim in your words, and a VERBATIM quote of 1-3 sentences copied exactly from the
source text that supports it, plus the page label shown in [page ...] markers if any. Skip anything the
source does not say. Return JSON only:
{{"notes": [{{"q": 1, "claim": "...", "quote": "...", "page": "..."}}]}}"""

WRITE_PROMPT = """Write a research report in Markdown on: {topic}

Use ONLY the numbered notes below. Cite every factual sentence with the source number in square brackets,
e.g. "... in 2004 [3]." Put short verbatim quotes in double quotes where they matter. Mark each claim
[FACT] (stated by a source), [INFERRED] (follows necessarily from facts) or [HYPOTHESIS] (needs verification;
add "(basis: ...)"). Where sources disagree, say so and cite both. Do not invent sources, numbers or quotes.

Structure:
# {title}
_One-line scope and date of this report._
## Summary  (5-8 bullets)
## <one section per research question, as a heading in your words>
## Where sources disagree
## Timeline  (only if the notes contain dates; "- YYYY-MM-DD: event [n]")
## Gaps and open questions
(no Sources section: it is added automatically)

Research questions:
{questions}

Sources:
{sources}

Notes:
{notes}"""

GAPS_PROMPT = """Here is a draft research report on "{topic}". List what is missing or weakly supported, as up to
{q} web search queries that would fill the gaps (primary sources preferred). Return JSON only:
{{"queries": ["..."]}}

{report}"""


async def run_research(repo, rag, workspace: Path, topic: str, opts: ResearchOptions | None = None,
                       progress: Progress = None, task_id: int | None = None) -> ResearchResult:
    from .tools import execute, locate_quote, web_search
    from .importer import operator_ctx

    opts = opts or ResearchOptions()
    cfg = DEPTHS.get(opts.depth, DEPTHS["standard"])
    slug = slugify(topic)
    tag = f"research-{slug}"[:60]
    meta = ("research", opts.created_by, task_id)

    async def say(m: str) -> None:
        if progress:
            await progress(m)

    plan_ref = await llm.resolve(repo, opts.plan_model)
    read_ref = await llm.resolve(repo, opts.read_model)
    write_ref = await llm.resolve(repo, opts.write_model)
    ctx = operator_ctx(repo, rag, workspace, opts.created_by)
    home = await repo.ensure_collection(opts.collection, "research",
                                        "Research reports and the web sources they imported")

    # 1. plan
    lib_hint = ""
    if opts.use_library:
        try:
            hits = await rag.search(topic, top_k=8, tags=opts.library_tags or None,
                                    collections=opts.library_collections or None)
            titles = list(dict.fromkeys(c.document_title for c in hits))[:8]
            if titles:
                lib_hint = "The library already holds: " + "; ".join(titles)
        except Exception:
            pass
    await say(f"planning ({opts.depth})…")
    raw = await llm.complete(plan_ref, [{"role": "user", "content": PLAN_PROMPT.format(
        topic=topic, library=lib_hint, n=cfg["questions"], q=cfg["questions"] + 3)}], temperature=0.3,
        max_tokens=1500, usage_meta=meta)
    try:
        plan = _json(raw)
    except ValueError:
        plan = {}
    questions = [str(q) for q in (plan.get("questions") or [topic])][:cfg["questions"]]
    queries = [str(q) for q in (plan.get("queries") or [topic])][:cfg["questions"] + 3]
    title = str(plan.get("title") or topic)
    await say("questions:\n" + "\n".join(f"{i}. {q}" for i, q in enumerate(questions, 1)))

    sources: list[Source] = []
    by_doc: dict[int, Source] = {}

    def add_source(doc_id: int, title_: str, url: str | None, origin: str) -> Source:
        if doc_id in by_doc:
            return by_doc[doc_id]
        s = Source(len(sources) + 1, doc_id, title_, url, origin)
        sources.append(s)
        by_doc[doc_id] = s
        return s

    async def gather(qs: list[str], budget: int) -> list[Source]:
        new: list[Source] = []
        if opts.use_library:
            for q in questions:
                try:
                    for c in await rag.search(q, top_k=4, tags=opts.library_tags or None,
                                              collections=opts.library_collections or None):
                        if c.document_id not in by_doc and c.score > 0.35:
                            doc = await repo.get_document(c.document_id)
                            url = doc[0].url if doc else None
                            new.append(add_source(c.document_id, c.document_title, url, "library"))
                except Exception as exc:
                    await say(f"library search failed: {type(exc).__name__}")
                    break
        if opts.use_web and budget > 0:
            found: list[tuple[str, str, str]] = []
            for q in qs:
                try:
                    found += parse_search(await web_search(ctx, q, cfg["per_query"]))
                except Exception as exc:
                    await say(f"search '{q}' failed: {type(exc).__name__}")
                await asyncio.sleep(1.0)        # DuckDuckGo throttles bursts
            known = {s.url for s in sources if s.url}
            picks = [p for p in rank_urls(found, budget * 2) if p[1] not in known]
            sem = asyncio.Semaphore(3)

            async def fetch(item):
                async with sem:
                    try:
                        doc_id, _, t = await rag.ingest_target(item[1], [tag], opts.created_by, home.id)
                        return (doc_id, t or item[0], item[1]) if doc_id else None
                    except Exception:
                        return None
            got = [g for g in await asyncio.gather(*(fetch(p) for p in picks)) if g][:budget]
            for doc_id, t, url in got:
                new.append(add_source(doc_id, t, url, "web"))
            await say(f"web: {len(got)} source(s) imported from {len(picks)} candidates")
        return new

    async def read(batch: list[Source]) -> None:
        qtext = "\n".join(f"{i}. {q}" for i, q in enumerate(questions, 1))
        sem = asyncio.Semaphore(3)

        async def one(s: Source):
            pages = await repo.get_pages(s.doc_id)
            text = ""
            for idx, label, body in pages:
                text += f"\n[page {label}]\n{body}"
                if len(text) > 24000:
                    break
            async with sem:
                try:
                    out = await llm.complete(read_ref, [{"role": "user", "content": READ_PROMPT.format(
                        questions=qtext, n=s.n, title=s.title, text=text[:24000], k=8)}],
                        temperature=0.1, max_tokens=2500, usage_meta=meta)
                    notes = _json(out).get("notes") or []
                except Exception:
                    return
            for note in notes:
                quote = str(note.get("quote") or "").strip()
                if len(quote) < 12:
                    continue
                loc = locate_quote(pages, quote)
                if not loc:
                    continue
                idx, start, end = loc
                exact = next(b for i, _, b in pages if i == idx)[start:end]
                label = next(lb for i, lb, _ in pages if i == idx)
                try:
                    q = int(note.get("q") or 0)
                except (TypeError, ValueError):
                    q = 0
                if any(n["quote"] == exact for n in s.notes):
                    continue
                s.notes.append({"q": q, "claim": str(note.get("claim") or "")[:400], "quote": exact,
                                "page": label})
                existing = {a.quote for a in await repo.list_annotations(s.doc_id, tag=tag)}
                if exact in existing:
                    continue
                await repo.add_annotation(s.doc_id, idx, exact, note=str(note.get("claim") or "")[:400],
                                          tags=[tag] + ([f"q{q}"] if q else []), created_by=opts.created_by,
                                          start=start, end=end)
        await asyncio.gather(*(one(s) for s in batch))
        # (annotations are de-duplicated per document by quote below)
        await say(f"read {len(batch)} source(s): {sum(len(s.notes) for s in batch)} located quote(s)")

    async def write() -> str:
        used = [s for s in sources if s.notes]
        src_lines = "\n".join(f"[{s.n}] {s.title}" + (f" — {s.url}" if s.url else f" — library doc {s.doc_id}")
                              for s in used)
        note_lines = "\n".join(f"[{s.n}] (Q{n['q']}, p. {n['page']}) {n['claim']} | \"{n['quote']}\""
                               for s in used for n in s.notes)
        await say(f"writing from {sum(len(s.notes) for s in used)} note(s) across {len(used)} source(s)…")
        return await llm.complete(write_ref, [{"role": "user", "content": WRITE_PROMPT.format(
            topic=topic, title=title, questions="\n".join(f"{i}. {q}" for i, q in enumerate(questions, 1)),
            sources=src_lines, notes=note_lines[:60000])}], temperature=0.3, max_tokens=6000, usage_meta=meta)

    # 2-4. gather, read, write; deep adds a gap round
    await read(await gather(queries, cfg["sources"]))
    if not any(s.notes for s in sources):
        raise RuntimeError("no usable sources: nothing found or nothing quotable (try another topic wording, "
                           "or --library-only with a tag that has documents)")
    report = await write()
    for _ in range(cfg["rounds"] - 1):
        try:
            gaps = _json(await llm.complete(plan_ref, [{"role": "user", "content": GAPS_PROMPT.format(
                topic=topic, q=4, report=report[:20000])}], temperature=0.3, max_tokens=800, usage_meta=meta))
            extra = [str(q) for q in gaps.get("queries") or []][:4]
        except Exception:
            extra = []
        if not extra:
            break
        await say("second round for gaps: " + "; ".join(extra))
        await read(await gather(extra, max(4, cfg["sources"] // 2)))
        report = await write()

    report = re.sub(r"^<think>[\s\S]*?</think>\s*", "", report.strip())
    # Make [n] citations real links where the source has a URL, so sourcecheck can verify them.
    urls = {s.n: s.url for s in sources if s.url}

    def link(m):
        nums = [int(x) for x in re.findall(r"\d+", m.group(0))]
        return " ".join(f"[[{n}]]({urls[n]})" if n in urls else f"[{n}]" for n in nums)
    report = re.sub(r"\[(\d+(?:\s*,\s*\d+)*)\](?!\()", link, report)
    used = [s for s in sources if s.notes]
    report += "\n\n## Sources\n" + "\n".join(
        f"{s.n}. {s.title}" + (f" — <{s.url}>" if s.url else "") + f" (library doc {s.doc_id}, "
        f"{len(s.notes)} quote(s) highlighted, tag #{tag})" for s in used)

    # 5. verify
    verification = ""
    if opts.verify and any(s.url for s in used):
        await say("checking citations…")
        verification = await verify_report(repo, report, opts.created_by)
        report += "\n\n## Verification\n" + verification + (
            "\n\nVerified means the quoted words were found on the cited page; partial means the claim's "
            "names, figures or dates were found without a quote; unsupported means neither was found.")

    # 6. keep
    out_dir = workspace / "reports"
    out_dir.mkdir(parents=True, exist_ok=True)
    path = out_dir / f"{slug}-{datetime.now():%Y%m%d-%H%M}.md"
    path.write_text(report)
    from .sources import Page, Source as Src
    doc_id, _ = await rag.ingest_source(Src(title=f"Report: {title}", kind="report", pages=[Page("report", report)],
                                            published=datetime.now().date().isoformat(),
                                            meta={"topic": topic, "depth": opts.depth, "sources": len(used),
                                                  "path": str(path)}),
                                        f"report:{path.name}", normalize_tags([tag, "report"]), opts.created_by,
                                        home.id)
    if opts.graph:
        await say("building the graph from the highlighted quotes…")
        for s in used:
            await execute(ctx, "graph_extract", {"document_id": s.doc_id, "scope": "marks", "model": opts.read_model})
    await say(f"report saved: {path}" + (f" (library doc {doc_id})" if doc_id else ""))
    return ResearchResult(topic, report, path, doc_id, sources, verification, tag)


async def verify_report(repo, report: str, who: str = "research") -> str:
    """Check the report's linked citations with sourcecheck; a short summary with the weak ones listed."""
    from collections import Counter

    from . import sourcecheck_host as sch
    cits = sch.citations_from_text(report)
    if not cits:
        return "(no linked citations to check)"
    dsn = repo.db.dsn
    try:
        res = await sch.check_citations(dsn, dsn.rsplit("/", 1)[-1].split("?")[0], cits, document_ref=f"report:{who}",
                                        triggered_by=who, trigger="research", deadline_s=240)
    except Exception as exc:
        return f"(citation check failed: {type(exc).__name__}: {exc})"
    s = sch.summarize(res)
    counts = Counter(c["verdict"] for c in s["citations"])
    lines = [f"**Citation check:** {s['verdict']} · " + ", ".join(f"{k} {v}" for k, v in counts.most_common())
             + f" (of {len(cits)} linked sentences{'; first 60 checked' if len(cits) >= sch.MAX_CITATIONS else ''})"]
    for c in s["citations"]:
        if c["verdict"] in ("unsupported", "unreachable"):
            claim = next((x["claim"] for x in cits if x["ref"] == c["ref"]), "")
            lines.append(f"- {sch.VERDICT_MARK.get(c['verdict'], '•')} {c['verdict']}: \"{claim[:140]}\" → {c['url']}")
    return "\n".join(lines[:25])
