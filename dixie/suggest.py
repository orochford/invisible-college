"""Reply suggestions: after each answer, offer the user's likely next messages, ranked by the local jev model.

Candidates come from two places:
  1. offers in the answer itself ("If you want, I can pull X, or trace Y" -> "Pull X", "Trace Y"), found by
     pattern, no model call;
  2. two or three follow-ups written by a generator model (default the `small` alias).
jev then ranks them by how likely the user is to send each next (option-letter logprobs, as the decide tool does)
and the top three are shown under the chat input.
"""
from __future__ import annotations

import json
import re

from . import llm

MAX_SHOWN = 3

_OFFER = re.compile(
    r"(?:(?:if|should) you(?:'d)? (?:want|like|wish)(?: to)?|if (?:it'?s )?(?:useful|helpful)|if that helps|"
    r"happy to|next,?)[^.?!\n]{0,40}?,?\s*I (?:can|could|'ll|will)(?: also)?\s+(?P<a>[^?!\n]+?)(?:[?!]|\.(?=\s+[A-Z]|\s*$)|$)"
    r"|(?:want|would you like|do you want) me to\s+(?P<b>[^?\n]+?)\?"
    r"|(?:shall|should) I\s+(?P<c>[^?\n]+?)\?"
    r"|\bI can also\s+(?P<d>[^?!\n]+?)(?:[!]|\.(?=\s+[A-Z]|\s*$)|$)",
    re.I)

GEN_PROMPT = """You suggest what a researcher might type next in a chat with their research assistant.

The researcher's last message:
{question}

The assistant's answer (may be cut):
{answer}

Write {n} short next messages in the researcher's own voice (imperative or question, at most 18 words each). \
Make them specific to this answer: name the document, person, claim or page they would follow up on. Vary them: \
one that digs deeper into the strongest point, one that tests or sources a claim, one that widens or contrasts. \
Do not repeat what the assistant already offered: {offers}

Reply with JSON only: {{"replies": ["...", "..."]}}"""

RANK_QUESTION = "Which of these will the researcher most likely send next?"


def _split_alternatives(clause: str) -> list[str]:
    """'pull X (aside), or trace Y' -> ['pull X', 'trace Y'], splitting on ', or ' / '; or ' outside brackets."""
    parts, depth, cur, i = [], 0, [], 0
    while i < len(clause):
        ch = clause[i]
        depth += ch in "([" and 1 or (ch in ")]" and -1 or 0)
        m = re.match(r",?\s+or\s+(?=[a-z]+\b)|;\s*(?:or\s+)?", clause[i:]) if depth == 0 and ch in ",; " else None
        if m and cur:
            parts.append("".join(cur))
            cur, i = [], i + m.end()
            continue
        cur.append(ch)
        i += 1
    parts.append("".join(cur))
    return [p for p in (x.strip() for x in parts) if p]


def _user_voice(text: str) -> str:
    """Turn the assistant's offer into what the user would type: drop asides, flip 'you' to 'me'."""
    t = re.sub(r"\s*\([^()]*\)", "", text)
    t = re.sub(r"[*_`]+", "", t).strip(" ,;:—-")
    t = re.sub(r"\byour\b", "my", t, flags=re.I)
    t = re.sub(r"\byourself\b", "myself", t, flags=re.I)
    t = re.sub(r"\byou\b", "me", t, flags=re.I)
    return (t[:1].upper() + t[1:]).rstrip(".") if t else ""


_LIST_LEAD = re.compile(r"(?:next steps?|options?|i (?:can|could)(?: also)?(?: take| do| try)?|want me to|"
                        r"possible follow-?ups?|where (?:we|i) could go)[^\n]{0,60}:\s*$", re.I)
_ITEM = re.compile(r"^\s*(?:\d+[.)]|[-*•])\s+(.+)$")


def _list_offers(tail: str) -> tuple[list[str], str]:
    """Offers written as a list after a lead-in ("Next steps I could take:" then "1. Trace the Minot primary.
    The report…"): each item's bold title or first sentence. Returns (offers, text with that block removed)."""
    lines = tail.splitlines()
    out: list[str] = []
    for i, line in enumerate(lines):
        if not _LIST_LEAD.search(re.sub(r"[*_`#>]+", "", line).strip()):   # "**Next steps I can take:**"
            continue
        items, j = [], i + 1
        while j < len(lines) and (not lines[j].strip() or _ITEM.match(lines[j]) or
                                  (items and lines[j].startswith((" ", "\t")))):
            if (m := _ITEM.match(lines[j])):
                items.append(m.group(1))
            j += 1
        if not items:
            continue
        for it in items:
            bold = re.match(r"\*\*(.+?)\*\*", it)
            first = bold.group(1) if bold else re.split(r"(?<=[a-z0-9\)])[.:;—]\s|\s—\s", it, maxsplit=1)[0]
            first = first.strip(" .:*")
            if 2 <= len(first.split()) <= 25:
                out.append(first)
        tail = "\n".join(lines[:i] + lines[j:])
        break
    return out, tail


def extract_offers(answer: str, tail: int = 1500) -> list[str]:
    """Offers the assistant made near the end of its answer, rewritten as the user's reply."""
    listed, rest = _list_offers(answer[-max(tail, 2500):])
    text = re.sub(r"\s+", " ", rest[-tail:])
    out: list[str] = [_user_voice(x) for x in listed]
    for m in _OFFER.finditer(text):
        clause = next(g for g in m.groups() if g)
        for alt in _split_alternatives(clause):
            s = _user_voice(alt)
            if 3 <= len(s.split()) <= 60 and s.lower() not in {o.lower() for o in out}:
                out.append(s)
    return out[:4]


def _json_list(text: str) -> list[str]:
    text = re.sub(r"<think>[\s\S]*?</think>", "", text or "", flags=re.I)
    m = re.search(r"\{[\s\S]*\}", text)
    if not m:
        return []
    try:
        data = json.loads(m.group(0))
    except ValueError:
        return []
    return [str(r).strip() for r in data.get("replies", []) if str(r).strip()]


async def generate_followups(repo, question: str, answer: str, offers: list[str], n: int = 3,
                             model: str = "small") -> list[str]:
    ref = await llm.resolve(repo, model)
    prompt = GEN_PROMPT.format(question=question[-1500:], answer=answer[-6000:], n=n,
                               offers="; ".join(offers) or "(none)")
    text = await llm.complete(ref, [{"role": "user", "content": prompt}], temperature=0.6, max_tokens=3000,
                              timeout=60, usage_meta=("suggest", None, None))
    return [r for r in _json_list(text) if len(r.split()) <= 30][:n]


async def rank(repo, question: str, answer: str, candidates: list[str], model: str = "jev") -> list[tuple[str, float]]:
    """Candidates with jev's probability that each is the next message, best first. Unranked (in order,
    equal weight) when jev can't be reached."""
    from .tools import _decide_direct, decision_messages
    if len(candidates) < 2:
        return [(c, 1.0) for c in candidates]
    state = f"Researcher asked: {question[-800:]}\n\nAssistant answered (end): {answer[-2500:]}"
    try:
        ref = await llm.resolve(repo, model)
        probs = await _decide_direct(ref, decision_messages(state, RANK_QUESTION, candidates, "direct"),
                                     len(candidates), ("suggest", None, None))
    except Exception:
        probs = None
    if not probs:
        return [(c, 1.0 / len(candidates)) for c in candidates]
    return sorted(zip(candidates, probs), key=lambda x: -x[1])


async def suggest(repo, question: str, answer: str, generator: str = "small", ranker: str = "jev",
                  shown: int = MAX_SHOWN) -> list[tuple[str, float]]:
    """The top suggestions for the user's next message. Offers are kept even if the generator fails."""
    offers = extract_offers(answer)
    try:
        extra = await generate_followups(repo, question, answer, offers, 3, generator)
    except Exception:
        extra = []
    seen, cands = set(), []
    for c in offers + extra:
        if c.lower() not in seen:
            seen.add(c.lower())
            cands.append(c)
    if not cands:
        return []
    return (await rank(repo, question, answer, cands[:8], ranker))[:shown]
