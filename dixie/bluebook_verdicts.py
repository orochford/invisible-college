"""Read the Air Force's verdict for each Project Blue Book case from its record card.

Every case PDF in the Internet Archive item `bluebook` starts with the Project 10073 record card, whose
"Conclusion" box carries the verdict (ticked boxes such as "Was Balloon / Probably Aircraft / Insufficient Data
for Evaluation / Unknown", or a typed evaluation on later cards). The PDFs' text layer garbles the card, so
the card image is read by the vision model.

Only what is needed is downloaded, with ranged requests into the stored (uncompressed) zips: the start of
the PDF (local zip header and the first objects), the end (the cross-reference table), and the first page's
image object. About 60–100 KB per case instead of the 1.5–3 MB PDF. Each case's answer and its card image
are cached under <workspace>/catalogs/bluebook/verdicts/, so a run can stop and resume, and every answer can
be checked by eye.
"""
from __future__ import annotations

import asyncio
import io
import json
import re
import struct
import time
from pathlib import Path

HEAD = 24_000            # bytes from the case's local zip header: header + the PDF's first objects
TAIL = 12_000            # bytes from the end of the PDF: xref table + trailer
UA = {"User-Agent": "dixie-research/1.0 (catalog import)"}

PROMPT = """This is the first page of a US Air Force Project Blue Book case file, normally the "Project 10073 \
Record" card. Read its CONCLUSION (or EVALUATION) section only.

On older cards the conclusion is a list of boxes (Was / Probably / Possibly Balloon, Aircraft, Astronomical; \
Other; Insufficient Data for Evaluation; Unknown) and one or more are ticked or crossed. On later cards it may \
be typed text such as "Astro (METEOR)", "Aircraft", "Satellite", "Insufficient Data", "Unidentified", \
"Other (HOAX)".

Reply with JSON only:
{"card": true|false (is this a Project 10073 record card or similar summary card?),
 "verdict": "<the conclusion exactly as marked or typed, e.g. 'Probably Balloon', 'Astro (Meteor)', \
'Insufficient Data for Evaluation', 'Unknown'; empty if none is marked or you cannot read it>",
 "confidence": "high"|"low" (high only if the mark or text is clearly legible),
 "note": "<anything that matters, e.g. two boxes ticked, smudged>"}"""

FAMILIES = [
    ("hoax", r"hoax|fake|fabricat|prank"),
    ("balloon", r"balloon"),
    ("satellite", r"satellite|re-?entry|rocket|missile|launch"),
    ("astronomical", r"astro|meteor|fireball|star|planet|venus|jupiter|mars|moon|aurora|sirius|capella|comet"),
    ("aircraft", r"aircraft|airplane|plane|jet|helicopter|blimp|refuel|contrail|searchlight on a"),
    ("birds", r"bird"),
    ("light phenomenon", r"searchlight|reflection|mirage|inversion|sundog|parhelion|cloud|lenticular|light"),
    ("psychological", r"psych|hallucin|imagin|mental"),
    ("photographic", r"photo|film|defect|emulsion"),
    ("radar", r"radar"),
    ("other", r"other|debris|kite|chaff|flare|insect|weather|lightning|ball lightning|dust"),
]


def map_verdict(verdict: str) -> tuple[str | None, str | None]:
    """(outcome, explanation) from the verdict as written; (None, None) when it can't be read."""
    v = " ".join((verdict or "").split())
    low = v.lower()
    if not low or low in ("none", "n/a", "unreadable", "illegible"):
        return None, None
    if re.search(r"insufficient|not enough data|lack of data", low):
        return "insufficient data", None
    if re.search(r"\bunknown\b|unidentified|unexplained", low):
        return "unresolved", None
    qual = "possible" if "possib" in low else "probable" if "probab" in low else None
    fam = next((f for f, pat in FAMILIES if re.search(pat, low)), None)
    if fam is None:
        return "resolved", f"other ({v})"
    if fam == "hoax":
        return "hoax", "hoax" + (f" ({qual})" if qual else "")
    return "resolved", fam + (f" ({qual})" if qual else "") + ("" if fam != "other" else f": {v}")


# ------------------------------------------------------------------ partial PDF reading
class CaseReader:
    """Fetches the record-card image of one case with ranged requests. Counts bytes."""

    def __init__(self, client, url: str, entry: dict) -> None:
        self.c, self.url, self.e = client, url, entry
        self.bytes = 0
        self.requests = 0

    def _get(self, a: int, b: int) -> bytes:
        for attempt in range(5):
            try:
                r = self.c.get(self.url, headers={"Range": f"bytes={a}-{b}"})
            except Exception:                    # timeouts: back off and retry
                if attempt == 4:
                    raise
                time.sleep(10 * (attempt + 1))
                continue
            self.requests += 1
            if r.status_code in (429, 503):
                time.sleep(min(120, int(r.headers.get("retry-after") or 30)))
                continue
            if r.status_code >= 500:             # archive.org's intermittent 500s: back off and retry
                time.sleep(5 * (attempt + 1))
                continue
            if r.status_code != 206:
                raise IOError(f"HTTP {r.status_code}")
            self.bytes += len(r.content)
            return r.content
        raise IOError("archive.org kept asking to slow down")

    def card_image(self) -> tuple[bytes, str]:
        """(image bytes, filter) of the first page's largest image."""
        off, size = self.e["offset"], self.e["csize"]
        head = self._get(off, off + HEAD - 1)
        if head[:4] != b"PK\x03\x04":
            raise IOError("not a zip local header")
        n, m = struct.unpack("<HH", head[26:30])
        start = off + 30 + n + m
        pdf_head = head[30 + n + m:]
        end = start + size
        tail = self._get(max(start, end - TAIL), end - 1)
        sx = re.findall(rb"startxref\s+(\d+)", tail)
        if not sx:
            raise IOError("no startxref")
        xpos = int(sx[-1])
        tail_start = max(0, size - TAIL)
        if xpos < tail_start:                    # big xref table: fetch it from its start
            tail = self._get(start + xpos, end - 1)
            tail_start = xpos
        xref = tail[xpos - tail_start:]
        offsets = _parse_xref(xref)
        root = re.search(rb"/Root\s+(\d+)\s+0\s+R", xref)
        if not offsets or not root:
            raise IOError("cross-reference stream (not supported) or no root")

        def obj(num: int, extra: int = 4000) -> bytes:
            o = offsets.get(num)
            if o is None:
                raise IOError(f"object {num} missing")
            if o + 600 < len(pdf_head):
                return pdf_head[o:o + extra]
            return self._get(start + o, min(end - 1, start + o + extra - 1))

        def ref(data: bytes, key: bytes) -> int | None:
            mm = re.search(rb"/" + key + rb"\s+(\d+)\s+0\s+R", data)
            return int(mm.group(1)) if mm else None

        cat = obj(int(root.group(1)))
        page = obj(ref(cat, b"Pages"))
        for _ in range(8):                       # walk down nested page trees to the first page
            head_dict = page.split(b"stream")[0]
            if not re.search(rb"/Type\s*/Pages\b", head_dict):
                break
            kids = re.search(rb"/Kids\s*\[\s*(\d+)\s+0\s+R", head_dict)
            if not kids:
                raise IOError("page tree without kids")
            page = obj(int(kids.group(1)))
        res = page
        rr = ref(page, b"Resources")
        if rr:
            res = obj(rr)
        xo = re.search(rb"/XObject\s*<<(.*?)>>", res, re.S)
        if not xo:
            xr = ref(res, b"XObject")
            xo_body = obj(xr) if xr else b""
        else:
            xo_body = xo.group(1)
        imgs = [int(x) for x in re.findall(rb"/\w+\s+(\d+)\s+0\s+R", xo_body)]
        if not imgs:
            raise IOError("no image on page 1")
        best = None
        for num in imgs[:4]:
            d = obj(num, 700)
            ln = re.search(rb"/Length\s+(\d+)(\s+0\s+R)?", d)
            if not ln or ln.group(2):
                continue
            if best is None or int(ln.group(1)) > best[1]:
                best = (num, int(ln.group(1)), d)
        if best is None:
            raise IOError("image length not found")
        num, length, d = best
        filt = (re.search(rb"/Filter\s*/(\w+)", d) or re.search(rb"/Filter\s*\[\s*/(\w+)", d))
        filt = filt.group(1).decode() if filt else ""
        s = d.find(b"stream")
        o = offsets[num] + s + len(b"stream")
        # skip the EOL after 'stream'
        o += 2 if d[s + 6:s + 8] == b"\r\n" else 1
        data = (pdf_head[o:o + length] if o + length <= len(pdf_head)
                else self._get(start + o, start + o + length - 1))
        return data, filt


def _parse_xref(x: bytes) -> dict[int, int]:
    if not x.startswith(b"xref"):
        return {}
    out: dict[int, int] = {}
    lines = x.split(b"\n")
    i = 1
    while i < len(lines):
        head = lines[i].strip().split()
        if not head or head[0] == b"trailer":
            break
        if len(head) == 2 and head[0].isdigit():
            first, count = int(head[0]), int(head[1])
            for k in range(count):
                e = lines[i + 1 + k].strip().split()
                if len(e) >= 3 and e[2] == b"n":
                    out[first + k] = int(e[0])
            i += 1 + count
        else:
            i += 1
    return out


def to_jpeg(data: bytes, filt: str) -> bytes:
    """The card image as a JPEG for the vision model (JPX and DCT handled by Pillow)."""
    from PIL import Image
    if filt not in ("JPXDecode", "DCTDecode"):
        raise IOError(f"image filter {filt or 'none'} not supported")
    with Image.open(io.BytesIO(data)) as im:
        im = im.convert("L")
        if max(im.size) > 2000:
            im.thumbnail((2000, 2000))
        buf = io.BytesIO()
        im.save(buf, "JPEG", quality=88)
        return buf.getvalue()


# ------------------------------------------------------------------ the run
async def read_verdicts(repo, ws: Path, limit: int | None = None, concurrency: int = 3, redo: bool = False,
                        progress=None) -> dict:
    """Fetch and read the verdict of each case not yet done (cached); write outcome/explanation/summary."""
    import httpx
    from . import llm
    from .graph_tools import _json_object
    from .media import MediaOptions, vision
    base = ws / "catalogs" / "bluebook"
    cache = base / "verdicts"
    cache.mkdir(parents=True, exist_ok=True)
    zips = {}
    for z in ("1940s", "1950s", "1960s", "19XXs"):
        f = base / f"{z}.json"
        if not f.exists():
            raise FileNotFoundError(f"{f} missing: run `catalog bluebook --verdicts` once online to write it")
        zips[z] = json.loads(f.read_text())
    entries = {}
    for z, d in zips.items():
        for e in d["files"]:
            m = re.match(r"^[^/]+/[^-]+-[^-]+-(\d+)", e["name"])
            if m:
                entries[m.group(1)] = (d["url"], e)
    async with repo.db.acquire() as c:
        rows = await c.fetch("SELECT id, case_ref FROM sightings WHERE model='catalog: bluebook' ORDER BY id")
    todo = []
    for r in rows:
        num = r["case_ref"].split()[-1]
        if num in entries and (redo or not (cache / f"{num}.json").exists()):
            todo.append((r["id"], num))
    if limit and limit < len(todo):          # spread over all years, so a pilot is representative
        step = len(todo) / limit
        todo = [todo[int(i * step)] for i in range(limit)]
    opts = MediaOptions()
    opts.repo = repo
    sem = asyncio.Semaphore(concurrency)
    stats = {"asked": len(todo), "read": 0, "unreadable": 0, "failed": 0, "bytes": 0, "requests": 0}
    t0 = time.monotonic()

    async def one(sid: int, num: str) -> None:
        url, e = entries[num]
        rec = {"case": num, "file": e["name"]}
        async with sem:
            try:
                with httpx.Client(timeout=300, headers=UA, follow_redirects=True) as client:
                    rd = CaseReader(client, url, e)
                    data, filt = await asyncio.to_thread(rd.card_image)
                stats["bytes"] += rd.bytes
                stats["requests"] += rd.requests
                rec["bytes"] = rd.bytes
                jpg = await asyncio.to_thread(to_jpeg, data, filt)
                (cache / f"{num}.jpg").write_bytes(jpg)
                raw = await llm._retry(lambda: vision(opts, PROMPT, [jpg], max_tokens=600), attempts=3, base=10)
                ans = _json_object(raw)
                rec.update(card=bool(ans.get("card")), verdict=str(ans.get("verdict") or "").strip(),
                           confidence=str(ans.get("confidence") or "low"), note=str(ans.get("note") or ""),
                           method="vision OCR (record card image)")
            except Exception as exc:
                rec.update(error=f"{type(exc).__name__}: {exc}")
                stats["failed"] += 1
        if "error" not in rec:
            outcome, expl = map_verdict(rec["verdict"]) if rec["card"] else (None, None)
            rec.update(outcome=outcome, explanation=expl)
            stats["read" if outcome else "unreadable"] += 1
            verdict_txt = (f"Air Force verdict: \"{rec['verdict']}\" (read from the record card by vision OCR, "
                           f"{rec['confidence']} confidence)" if outcome else
                           "Air Force verdict not legible on the record card")
            async with repo.db.acquire() as c:
                await c.execute(
                    "UPDATE sightings SET outcome=$2, explanation=$3, summary=regexp_replace(summary, "
                    "' (Verdict not in the index\\.|Air Force verdict.*)$', '') || ' ' || $4 WHERE id=$1",
                    sid, outcome, expl, verdict_txt + ".")
        if "error" not in rec:
            (cache / f"{num}.json").write_text(json.dumps(rec))
        else:
            (cache / f"{num}.failed.json").write_text(json.dumps(rec))
        done = stats["read"] + stats["unreadable"] + stats["failed"]
        if progress and (done % 25 == 0 or done == len(todo)):
            el = time.monotonic() - t0
            await progress(f"  {done}/{len(todo)} · read {stats['read']}, unreadable {stats['unreadable']}, "
                           f"failed {stats['failed']} · {stats['bytes'] / 1e6:.1f} MB · {el / 60:.1f} min")

    await asyncio.gather(*(one(sid, num) for sid, num in todo))
    stats["seconds"] = round(time.monotonic() - t0)
    return stats
