"""The citation layer: one claim against one page record.

title → passage → datapoints → citation verdict. All of it is text matching
against the stored page: exact quote, normalised figures, names by word
form, dates by day. Nothing here calls a model; the output being checked
came from one, and a second model's opinion of it is not evidence.
"""
from __future__ import annotations

from typing import Any, Dict, List, Optional

from dixie.sourcecheck.checks import Datapoints, Paraphrase, Passage, Title
from dixie.sourcecheck.types import Citation, CitationResult, Finding, PageRecord

#: Liveness outcomes that settle a citation as unreachable when no usable text exists.
GONE = frozenset({"dead", "soft_404", "redirect_home"})


def verdict_for(findings: List[Finding], rec: PageRecord, *, allow_open_web: bool) -> (str, str):  # type: ignore[syntax]
    """The citation verdict, from the code checks alone.

    verified     the quoted passage is in the article body (exact text, recorded match kind)
    partial      no quote, but every figure, name and date in the sentence is in the body;
                 or the quote is found but only stored text was read; or a name is missing
    unsupported  the printed title belongs to neither the page nor our record of the article;
                 a figure, date or pattern (CVE id, version, amount) the sentence asserts is not in
                 the body; or the quote is not
    unreachable  no usable body text from any route
    unchecked    a required check could not run, or the policy does not cover open-web URLs

    No model is consulted here. A policy may enable a model method, whose reading is recorded
    as the separate ``paraphrase`` finding; this function does not read it, so the verdict is
    reproducible: the same sentence against the same stored page gives the same answer every
    run, and the replay command proves it (owner, 25 Oct 2026).
    """
    by = {f.check: f for f in findings}
    live, quality, identity = rec.liveness, rec.quality, rec.identity
    if not rec.usable():
        if quality == "unchecked" or live == "unchecked":
            return "unchecked", "The page could not be checked (fetch budget or deadline spent, or a route refused)."
        if live in GONE:
            return "unreachable", f"The page is {live.replace('_', ' ')} and no usable text is held."
        return "unreachable", f"No usable text could be obtained (page {live}, text {quality})."
    if identity == "unknown" and not allow_open_web:
        return "unchecked", "The URL is not one of our articles and this policy does not check open-web sources."

    p, d, t = by.get("passage"), by.get("datapoints"), by.get("title")
    title_bad = t is not None and t.outcome == "mismatch"
    stale = rec.capture is not None and rec.capture.method == "stored" and live in ("stored_only",)
    passage_ok = p is not None and p.outcome == "found"
    passage_missing = p is not None and p.outcome in ("not_found", "found_in_title", "found_in_links",
                                                      "found_outside_body", "found_in_furniture")
    found = list((d.evidence.get("found") or []) if d is not None else [])
    gaps = list((d.evidence.get("missing") or []) + (d.evidence.get("outside_body") or [])) if d is not None else []
    hard_gaps = [g for g in gaps if g.get("kind") in Datapoints.HARD_KINDS]

    if title_bad:
        return "unsupported", "The printed title is neither the page's headline nor the title we hold for this article."
    if passage_ok:
        if stale:
            return "partial", "The quote is in stored text only; the page was not fetched."
        return "verified", "The body carries the quote."
    if passage_missing:
        return "unsupported", "The quote attributed to the page is not in its body."
    if d is None or d.outcome == "unchecked":
        return "unchecked", "The datapoints could not be checked."
    if hard_gaps:
        what = "; ".join(f"{g['kind']} {g['text']!r}" for g in hard_gaps[:4])
        return "unsupported", f"The body does not carry a figure or date the sentence asserts ({what})."
    if d.outcome == "no_datapoints":
        return "partial", "No quote and nothing checkable in the sentence; the page is live and holds the article."
    if gaps:
        what = "; ".join(f"name {g['text']!r}" for g in gaps[:4])
        return "partial", f"The sentence's figures and dates are in the body but a name is not ({what})."
    return "partial", "Every figure, name and date is in the body; no quote was given to verify the wording."


async def check_citation(cit: Citation, rec: PageRecord, *, host=None, allow_open_web: bool = False,
                         methods: Optional[List[str]] = None, patterns: Optional[Dict[str, str]] = None,
                         **_ignored) -> CitationResult:
    """Title, passage and datapoints against the page record, then the verdict,
    with the finders and validators the policy enables (``methods``). The
    verdict is computed from deterministic methods only. If the policy enables
    a model method, its reading is a fourth finding, ``paraphrase``, recorded
    beside the verdict and never in it."""
    findings: List[Finding] = [Title().run(cit, rec), Passage().run(cit, rec, methods=methods),
                               Datapoints().run(cit, rec, methods=methods, patterns=patterns),
                               Paraphrase().run(cit, rec, methods=methods, host=host)]
    verdict, why = verdict_for(findings, rec, allow_open_web=allow_open_web)
    return CitationResult(ref=cit.ref, url=cit.url, canonical_url=rec.canonical_url, article_id=rec.article_id,
                          capture_id=rec.capture_id, verdict=verdict, findings=findings, claim_hash=cit.claim_hash, why=why)
