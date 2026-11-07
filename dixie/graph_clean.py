"""Graph cleanup: delete junk entities, merge duplicates.

Three passes, each logged to <workspace>/graph/cleanup-<time>.jsonl:

1. junk      entities whose names are document furniture (classification markings, FOIA exemption codes such
             as 1.4(a), archive stamps such as NND 917033). Deleted with their relations.
2. exact     entities whose names differ only in case, spacing or punctuation ("Case #16814" / "Case 16814").
             Merged without asking.
3. review    likely duplicates that need judgement ("Wright Patterson AFB" / "Wright-Patterson Air Force Base",
             "AARO" / "All-domain Anomaly Resolution Office"). Candidate pairs come from shared rare words,
             string similarity and acronyms; a model confirms each pair before it is merged.

Merging keeps the best-connected entity and folds the others into it: relations and evidence move over and
the other names become aliases. Before applying anything the graph tables are saved to
<workspace>/graph/backup-<time>.json.gz. Run it while no graph extraction is running.
"""
from __future__ import annotations

import asyncio
import difflib
import gzip
import json
import re
from collections import defaultdict
from collections.abc import Awaitable, Callable
from datetime import datetime, timezone
from pathlib import Path

from .graph import GraphStore, entity_key, is_junk

Progress = Callable[[str], Awaitable[None]] | None

STOP = {"the", "of", "and", "for", "in", "on", "at", "to", "a", "an", "by", "with", "from", "or", "de", "la"}
EXPAND = {"afb": "air force base", "usaf": "united states air force", "usn": "united states navy",
          "dept": "department", "dod": "department of defense", "nasa": "nasa", "intl": "international",
          "natl": "national", "govt": "government", "us": "united states", "u s": "united states", "uk": "united kingdom",
          "mt": "mount", "st": "saint", "ft": "fort", "hq": "headquarters", "gen": "general", "col": "colonel",
          "lt": "lieutenant", "capt": "captain", "maj": "major", "dr": "doctor", "adm": "admiral", "sgt": "sergeant"}
SKIP_TYPES = {"claim", "date"}          # long statements and dates are not worth fuzzy matching
# Placeholder names stand for different things in different documents: never merge them.
PLACEHOLDER = re.compile(r"redact|illegible|\bname withheld|\bunnamed\b|\bunknown\b|\[\s*\]|\bxxx", re.I)
MAX_DF = 40                             # words shared by more entities than this are too common to block on

REVIEW_PROMPT = """You are cleaning a research knowledge graph built from UAP/UFO records and books.
For each numbered pair, decide whether both entries name the SAME real-world thing.

Say yes only when you are confident. NOT the same:
- different people who share a surname or a rank and surname; different initials (D. K. Ladd vs D. M. Ladd)
  unless one is plainly an OCR misreading of the other
- a thing and a part, division, office, report, case file, resolution or study of it
  ("Atmospheric Wakes" vs "Atmospheric Wakes Case Resolution"; "X Requirements" vs "X Requirements Division")
- a general term and a specific numbered, dated, located or owned item ("position papers" vs "24-30 Position
  Papers"; "security clearance process" vs "BAASS security clearance process"; "pinkish object" vs
  "pinkish-orange glowing object")
- a place and a different place inside or near it (a base vs the nearby city; a state vs a county)
- different documents, cases or incidents that share a number pattern or a title word
- organisations with similar names from different eras: the War Department (1789-1947) is NOT the
  Department of War (the 2025 name of the Department of Defense)
SAME: spelling variants and OCR misreadings (Harrsor / Harrison), abbreviations and acronyms, with or
without rank or title, "Project X" vs "X", "the X" vs "X", word order ("Oral History Project" / "Project Oral History").

{pairs}

Return ONLY JSON: {{"same": [<pair numbers that are the same thing>]}}"""


def _words(name: str) -> list[str]:
    s = re.sub(r"[^a-z0-9]+", " ", name.lower().replace("&", " and ")).strip()
    s = re.sub(r"\bu s\b", "us", s)
    out = []
    for w in s.split():
        out.extend(EXPAND.get(w, w).split())
    return out


def _norm(name: str) -> str:
    return " ".join(w for w in _words(name) if w not in STOP or w == "of")


def _initials(name: str) -> set[str]:
    """Acronym candidates: initials of the words, with hyphenated words split and not split."""
    out = set()
    for split_hyphen in (False, True):
        s = name.replace("-", " ") if split_hyphen else name
        ws = [w for w in re.findall(r"[A-Za-z][A-Za-z']*", s)]
        for drop_stop in (True, False):
            letters = "".join(w[0] for w in ws if not (drop_stop and w.lower() in STOP)).lower()
            if len(letters) >= 3:
                out.add(letters)
    return out


def _is_acronym(name: str) -> bool:
    n = name.replace(".", "").replace(" ", "")
    return 3 <= len(n) <= 7 and n.isupper() and n.isalpha()


class _UF:
    def __init__(self) -> None:
        self.p: dict[int, int] = {}

    def find(self, x: int) -> int:
        self.p.setdefault(x, x)
        while self.p[x] != x:
            self.p[x] = self.p[self.p[x]]
            x = self.p[x]
        return x

    def union(self, a: int, b: int) -> None:
        self.p[self.find(a)] = self.find(b)


async def _entities(db) -> list[dict]:
    async with db.acquire() as c:
        rows = await c.fetch(
            "SELECT e.id, e.name, e.type, e.aliases, e.description, "
            "(SELECT count(*) FROM relations r WHERE r.src_id=e.id OR r.dst_id=e.id) AS degree, "
            "(SELECT count(*) FROM evidence v WHERE v.entity_id=e.id) AS ev FROM entities e")
    return [dict(r) for r in rows]


def junk_entities(ents: list[dict]) -> list[dict]:
    return [e for e in ents if is_junk(e["name"], e["type"])]


def exact_groups(ents: list[dict]) -> list[list[dict]]:
    """Entities sharing a matching key (case, spacing and punctuation ignored), any type."""
    by: dict[str, list[dict]] = defaultdict(list)
    for e in ents:
        if PLACEHOLDER.search(e["name"]):
            continue
        k = entity_key(e["name"])
        if len(k) >= 3:
            by[k].append(e)
    return [g for g in by.values() if len(g) > 1]


TITLES = {"the", "a", "an", "dr", "mr", "mrs", "ms", "prof", "professor", "col", "colonel", "maj", "major", "capt", "captain", "lt",
          "gen", "general", "sgt", "rev", "sir", "dame", "adm", "admiral", "cdr", "commander", "sen", "senator"}


def _person_parts(name: str) -> tuple[str, str] | None:
    """('edward', 'condon') from 'Dr. Edward U. Condon'; ('', 'condon') from 'Dr. Condon'."""
    raw = re.findall(r"[A-Za-zÀ-ÿ]+", name)
    if not raw or not raw[-1][:1].isupper():
        return None                    # "Condon investigator": a description, not a surname
    words = [w.lower() for w in raw if w.lower() not in TITLES]
    if not words or len(words) > 4:
        return None
    return (words[0] if len(words) > 1 else ""), words[-1]


def candidate_pairs(ents: list[dict], limit: int = 4000,
                    reviewed: set[tuple[int, int]] | None = None) -> list[tuple[float, dict, dict, str]]:
    """Likely duplicates for review: (score, a, b, why), best first. Pairs already decided are skipped."""
    reviewed = reviewed or set()
    pool = [e for e in ents if e["type"] not in SKIP_TYPES and len(e["name"]) <= 90
            and not PLACEHOLDER.search(e["name"])]
    norm = {e["id"]: _norm(e["name"]) for e in pool}
    toks = {e["id"]: set(w for w in norm[e["id"]].split() if len(w) >= 3 and w not in STOP) for e in pool}
    index: dict[str, list[int]] = defaultdict(list)
    for e in pool:
        for w in toks[e["id"]]:
            index[w].append(e["id"])
    byid = {e["id"]: e for e in pool}
    seen: set[tuple[int, int]] = set()
    out: list[tuple[float, dict, dict, str]] = []

    def consider(a: int, b: int, why: str | None = None) -> None:
        key = (min(a, b), max(a, b))
        if a == b or key in seen or key in reviewed:
            return
        seen.add(key)
        ea, eb = byid[a], byid[b]
        if entity_key(ea["name"]) == entity_key(eb["name"]):
            return                                  # the exact pass handles these
        if re.findall(r"\d+", ea["name"]) != re.findall(r"\d+", eb["name"]) and \
                re.search(r"\d", ea["name"]) and re.search(r"\d", eb["name"]):
            return                                  # "Table 14" vs "Table 17", "Case 12" vs "Case 13": different
        na, nb = norm[a], norm[b]
        if why:
            out.append((0.9, ea, eb, why))
            return
        ratio = difflib.SequenceMatcher(None, na, nb).ratio()
        ta, tb = toks[a], toks[b]
        small, big = (ta, tb) if len(ta) <= len(tb) else (tb, ta)
        if na == nb:
            out.append((1.0, ea, eb, "same words"))
        elif ratio >= 0.86:
            out.append((ratio, ea, eb, f"similar {ratio:.2f}"))
        elif len(small) >= 2 and small <= big and len(big) - len(small) <= 2:
            out.append((0.8, ea, eb, "words contained"))
        elif ea["type"] == eb["type"] and ea["type"] in ("org", "program") and len(ta) <= 3 and len(tb) <= 3 \
                and any(len(w) >= 4 for w in ta & tb):
            out.append((0.7, ea, eb, "short names, same type, shared word"))   # Condon committee / Commission

    # People by surname, however common, when the first names agree or one is missing:
    # "Edward U. Condon", "Ed Condon", "Dr. Condon", "Edward Uhler Condon".
    by_surname: dict[str, list[tuple[int, str]]] = defaultdict(list)
    for e in pool:
        if e["type"] == "person" and (parts := _person_parts(e["name"])) and len(parts[1]) >= 3:
            by_surname[parts[1]].append((e["id"], parts[0]))
    for sur, people in by_surname.items():
        if len(people) > 60:
            continue
        for i in range(len(people)):
            for j in range(i + 1, len(people)):
                (a, fa), (b, fb) = people[i], people[j]
                if not fa or not fb or fa[0] == fb[0]:
                    consider(a, b, f"same surname {sur}")
    for w, ids in index.items():
        if len(ids) > MAX_DF:
            continue
        for i in range(len(ids)):
            for j in range(i + 1, len(ids)):
                consider(ids[i], ids[j])
    # A word too common to block on overall ("Condon" in hundreds of claims) still blocks within one type:
    # "Condon committee" against "Condon Commission", not against every claim that names him.
    for w, ids in index.items():
        if len(ids) <= MAX_DF:
            continue
        by_type: dict[str, list[int]] = defaultdict(list)
        for i in ids:
            if len(toks[i]) <= 5:
                by_type[byid[i]["type"]].append(i)
        for typ, tids in by_type.items():
            if len(tids) > 300:
                continue
            for i in range(len(tids)):
                for j in range(i + 1, len(tids)):
                    a, b = tids[i], tids[j]
                    if byid[a]["type"] == "person":
                        continue          # people: the surname rule above decides
                    short = len(toks[a]) <= 3 and len(toks[b]) <= 3 and byid[a]["type"] in ("org", "program", "place")
                    consider(a, b, f"both '{w}' {typ}s" if short else None)
    # acronyms: "AARO" against multi-word names whose initials spell it
    by_initials: dict[str, list[int]] = defaultdict(list)
    for e in pool:
        if len(e["name"].split()) >= 3:
            for ini in _initials(e["name"]):
                by_initials[ini].append(e["id"])
    for e in pool:
        if _is_acronym(e["name"]):
            for other in by_initials.get(e["name"].replace(".", "").replace(" ", "").lower(), [])[:6]:
                consider(e["id"], other, "acronym")
    out.sort(key=lambda t: -t[0])
    return out[:limit]


def _card(e: dict) -> str:
    al = ", ".join((e.get("aliases") or [])[:4])
    desc = (e.get("description") or "")[:110]
    return f'"{e["name"]}" ({e["type"]}{"; aka " + al if al else ""}{"; " + desc if desc else ""})'


async def review_pairs(repo, pairs: list[tuple[float, dict, dict, str]], model: str = "small",
                       batch: int = 30, concurrency: int = 6, progress: Progress = None,
                       decided: list | None = None) -> list[tuple[dict, dict]]:
    """Ask a model which candidate pairs are the same thing. Returns the confirmed pairs; every decision from a
    batch that answered is appended to `decided` as (a_id, b_id, same)."""
    from . import llm
    from .graph_tools import _json_object
    ref = await llm.resolve(repo, model)
    sem = asyncio.Semaphore(concurrency)
    confirmed: list[tuple[dict, dict]] = []
    done = 0

    async def one(chunk):
        nonlocal done
        text = "\n".join(f"{i}. {_card(a)}  vs  {_card(b)}" for i, (_, a, b, _w) in enumerate(chunk, 1))
        async with sem:
            try:
                raw = await llm.complete(ref, [{"role": "user", "content": REVIEW_PROMPT.format(pairs=text)}],
                                         temperature=0, max_tokens=6000, usage_meta=("graph_clean", None, None))
                same = {int(n) for n in (_json_object(raw).get("same") or []) if str(n).isdigit()}
                answered = True
            except Exception:
                same, answered = set(), False
        confirmed.extend((chunk[n - 1][1], chunk[n - 1][2]) for n in sorted(same) if 1 <= n <= len(chunk))
        if answered and decided is not None:
            decided.extend((a["id"], b["id"], i in same) for i, (_, a, b, _w) in enumerate(chunk, 1))
        done += 1
        if progress and done % 10 == 0:
            await progress(f"reviewed {done * batch}/{len(pairs)} pairs, {len(confirmed)} confirmed")

    await asyncio.gather(*(one(pairs[i:i + batch]) for i in range(0, len(pairs), batch)))
    return confirmed


async def backup_graph(db, path: Path) -> int:
    path.parent.mkdir(parents=True, exist_ok=True)
    n = 0
    async with db.acquire() as c:
        data = {}
        for t in ("entities", "relations", "evidence"):
            rows = await c.fetch(f"SELECT * FROM {t}")
            data[t] = [dict(r) for r in rows]
            n += len(rows)
    with gzip.open(path, "wt") as f:
        json.dump(data, f, default=str)
    return n


async def clean_graph(repo, workspace: Path, apply: bool = False, review: bool = True, model: str = "small",
                      max_pairs: int = 8000, progress: Progress = None) -> dict:
    """Run the three passes. Without apply, only report what would change (the review pass still asks the
    model, so the report is accurate; nothing is written)."""
    async def say(m: str) -> None:
        if progress:
            await progress(m)

    db = repo.db
    g = GraphStore(db)
    stamp = datetime.now(timezone.utc).strftime("%Y%m%d-%H%M%S")
    gdir = workspace / "graph"
    gdir.mkdir(parents=True, exist_ok=True)
    log_path = gdir / f"cleanup-{stamp}{'' if apply else '-dryrun'}.jsonl"
    log = log_path.open("w")

    def note(**kw) -> None:
        log.write(json.dumps(kw, default=str) + "\n")

    ents = await _entities(db)
    report = {"entities_before": len(ents), "junk": 0, "junk_relations": 0, "exact_groups": 0, "exact_merged": 0,
              "candidates": 0, "confirmed": 0, "review_merged": 0, "log": str(log_path), "backup": None}
    if apply:
        backup = gdir / f"backup-{stamp}.json.gz"
        rows = await backup_graph(db, backup)
        report["backup"] = str(backup)
        await say(f"backup: {rows} rows in {backup}")

    junk = junk_entities(ents)
    report["junk"], report["junk_relations"] = len(junk), sum(e["degree"] for e in junk)
    await say(f"junk: {len(junk)} entities ({report['junk_relations']} relations)")
    for e in junk:
        note(action="delete", id=e["id"], name=e["name"], type=e["type"], relations=e["degree"])
        if apply:
            await g.delete(e["id"])
    junk_ids = {e["id"] for e in junk}
    ents = [e for e in ents if e["id"] not in junk_ids]

    uf = _UF()
    groups = exact_groups(ents)
    report["exact_groups"] = len(groups)
    for grp in groups:
        for e in grp[1:]:
            uf.union(e["id"], grp[0]["id"])

    confirmed: list[tuple[dict, dict]] = []
    if review:
        async with db.acquire() as c:
            await c.execute("CREATE TABLE IF NOT EXISTS graph_reviews (a INTEGER NOT NULL, b INTEGER NOT NULL, "
                            "same BOOLEAN NOT NULL, at TIMESTAMPTZ NOT NULL DEFAULT now(), PRIMARY KEY (a, b))")
            reviewed = {(r["a"], r["b"]) for r in await c.fetch("SELECT a, b FROM graph_reviews")}
        pairs = candidate_pairs(ents, max_pairs, reviewed)
        report["candidates"] = len(pairs)
        report["skipped_reviewed"] = len(reviewed)
        await say(f"review: {len(pairs)} candidate pairs for the model ({len(reviewed)} decided earlier, skipped)")
        decided: list = []
        confirmed = await review_pairs(repo, pairs, model, progress=progress, decided=decided)
        # earlier "same" decisions still apply (a join the guard held back last time is reconsidered)
        byid_all = {e["id"]: e for e in ents}
        async with db.acquire() as c:
            prior = [(byid_all[r["a"]], byid_all[r["b"]]) for r in await c.fetch(
                "SELECT a, b FROM graph_reviews WHERE same") if r["a"] in byid_all and r["b"] in byid_all]
        confirmed = prior + confirmed
        report["prior_same"] = len(prior)
        if apply and decided:
            async with db.acquire() as c:
                await c.executemany("INSERT INTO graph_reviews(a, b, same) VALUES($1,$2,$3) ON CONFLICT (a, b) DO "
                                    "UPDATE SET same=EXCLUDED.same, at=now()",
                                    [(min(a, b), max(a, b), same) for a, b, same in decided])
        report["confirmed"] = len(confirmed)
        report["blocked"] = 0
        firsts: dict[int, set[str]] = {}          # component root -> first names of the people in it
        for e in ents:
            if e["type"] == "person" and (parts := _person_parts(e["name"])) and parts[0] and len(parts[0]) > 1:
                firsts.setdefault(uf.find(e["id"]), set()).add(parts[0])
        for a, b in confirmed:
            ra, rb = uf.find(a["id"]), uf.find(b["id"])
            fa, fb = firsts.get(ra, set()), firsts.get(rb, set())
            if fa and fb and any(x[0] != y[0] for x in fa for y in fb):
                # "Armstrong" may be Neil or Mary Lou, but not both: never chain two different people together
                report["blocked"] += 1
                note(action="blocked", a=a["name"], b=b["name"], why=f"first names {sorted(fa)} vs {sorted(fb)}")
                continue
            uf.union(a["id"], b["id"])
            root = uf.find(a["id"])
            firsts[root] = fa | fb
            note(action="same", a=a["name"], a_type=a["type"], b=b["name"], b_type=b["type"])

    byid = {e["id"]: e for e in ents}
    comps: dict[int, list[dict]] = defaultdict(list)
    for eid in list(uf.p):
        comps[uf.find(eid)].append(byid[eid])
    exact_ids = {e["id"] for grp in groups for e in grp}
    for members in comps.values():
        if len(members) < 2:
            continue
        keep = max(members, key=lambda e: (e["degree"] + e["ev"], -e["id"]))
        for e in members:
            if e["id"] == keep["id"]:
                continue
            kind = "exact" if e["id"] in exact_ids and keep["id"] in exact_ids and \
                entity_key(e["name"]) == entity_key(keep["name"]) else "review"
            report[f"{kind}_merged"] += 1
            note(action="merge", kind=kind, keep=keep["name"], keep_id=keep["id"], keep_type=keep["type"],
                 merge=e["name"], merge_id=e["id"], merge_type=e["type"])
            if apply:
                try:
                    await g.merge(keep["id"], e["id"])
                except Exception as exc:          # merged or deleted meanwhile (an agent editing the graph)
                    report["skipped_merges"] = report.get("skipped_merges", 0) + 1
                    note(action="skip", keep_id=keep["id"], merge_id=e["id"], why=f"{type(exc).__name__}: {exc}")
    log.close()
    async with db.acquire() as c:
        report["entities_after"] = await c.fetchval("SELECT count(*) FROM entities")
    await say(f"{'done' if apply else 'dry run'}: {report['junk']} junk deleted, {report['exact_merged']} exact and "
              f"{report['review_merged']} reviewed duplicates merged; log {log_path}")
    return report
