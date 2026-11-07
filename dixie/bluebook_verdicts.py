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

PROMPT = """This is one page of a US Air Force Project Blue Book case file (1947-1969). Identify the form and read \
the Air Force's evaluation of the sighting.

Forms you may see:
- "10073": the Project 10073 Record (Card), with a CONCLUSION / CONCLUSIONS box: tick boxes (Was / Probably / \
Possibly Balloon, Aircraft, Astronomical; Other; Insufficient Data for Evaluation; Unknown) or typed text such \
as "Astro (METEOR)", "Satellite", "Insufficient Data", "Unidentified".
- "ATIC 329": the "Temporary ATIC Form 329" incident card (fields like ATIC No., Date of Info, Location, \
Source, Type of Observation). It has no conclusion box; the evaluation is often a short, faint handwritten \
note near the bottom or bottom right of the card, e.g. "Balloon", "Astro (meteor)", "Insuff Info", \
"Insuff Data", "Aircraft", "Hoax". Look for it carefully.
- "other": a letter, report, photo, form or anything else.

Reply with JSON only:
{"form": "10073"|"ATIC 329"|"other",
 "box_verdict": "<the 10073 conclusion exactly as ticked or typed; empty if there is no conclusion box or \
nothing in it is marked>",
 "box_confidence": "high"|"low",
 "handwritten": "<a handwritten evaluation note on the page, exactly as written, e.g. 'Balloon', \
'Astro (meteor)'; empty if none. Do not report crossed-out, ambiguous or unrelated scribbles, initials or \
dates>",
 "handwritten_confidence": "high"|"low",
 "date": "<the sighting date exactly as printed in DATE, DATE-TIME GROUP, DATE OF SIGHTING or DATE OF INFO, \
e.g. '15 April 66'; empty if none>",
 "time": "<the time exactly as printed (local or Z/GMT), e.g. '16/0355Z', '2130 local'; empty if none>",
 "note": "<anything that matters, e.g. two boxes ticked, smudged, the card looks like page 2>"}"""

DATE_PROMPT = """This is a page of a US Air Force Project Blue Book case file (a Project 10073 Record card, a \
Temporary ATIC Form 329 incident card, or another page). Read the sighting's date and time exactly as printed \
in fields such as DATE, DATE-TIME GROUP, DATE OF SIGHTING or DATE OF INFO.

Reply with JSON only: {"date": "<as printed, e.g. '15 April 66'; empty if none>", "time": "<as printed, e.g. \
'16/0355Z', '2130 local'; empty if none>"}"""

ZOOM_PROMPT = """These are two enlarged parts (upper and lower) of the right half of a page from a Project Blue \
Book case file (1947-69), usually a Temporary ATIC Form 329 incident card. Officers wrote a short evaluation by \
hand on these cards, usually near the bottom right, e.g. "Balloon", "JAH Balloon", "Prob Meteor", "Fireball", \
"Insuff Info", "Insuff Data", "A/C", "Astro", "Hoax", "Unidentified". Ignore typed form text, stamps \
(UNCLASSIFIED, RESTRICTED), dates, numbers, signatures and crossed-out words.

Reply with JSON only: {"note": "<the handwritten evaluation exactly as written; empty if there is none>", \
"confidence": "high"|"low"}"""


def zoom_tiles(jpg: bytes) -> list[bytes]:
    """The right half of the page in two overlapping, enlarged, contrast-stretched tiles."""
    from PIL import Image, ImageOps
    with Image.open(io.BytesIO(jpg)) as im:
        im = ImageOps.autocontrast(im.convert("L"), cutoff=1)
        w, h = im.size
        out = []
        for a, b in ((0.0, 0.55), (0.45, 1.0)):
            c = im.crop((w // 2, int(h * a), w, int(h * b)))
            c = c.resize((c.size[0] * 3 // 2, c.size[1] * 3 // 2))
            buf = io.BytesIO()
            c.save(buf, "JPEG", quality=90)
            out.append(buf.getvalue())
        return out


def same_reading(a: str, b: str) -> bool:
    """Two reads of a handwritten note agree when they map to the same outcome and explanation family."""
    oa, ea = map_verdict(a)
    ob, eb = map_verdict(b)
    fam = lambda e: (e or "").split(" (")[0].split(":")[0]
    return oa is not None and oa == ob and fam(ea) == fam(eb)


MONTHS = {m: i for i, ms in enumerate([("jan", "january"), ("feb", "february"), ("mar", "march"), ("apr", "april"),
                                        ("may",), ("jun", "june"), ("jul", "july"), ("aug", "august"),
                                        ("sep", "sept", "september"), ("oct", "october"), ("nov", "november"),
                                        ("dec", "december")], 1) for m in ms}


def parse_date(text: str, year: int | None, month: int | None) -> tuple[str | None, str]:
    """('YYYY-MM-DD' or None, status): status 'ok', 'mismatch' (disagrees with the index's year/month) or
    'unreadable'. Day-month-year with a month name ("15 April 66", "3 February, 1950"), or numeric m/d/y."""
    t = " ".join((text or "").replace(",", " ").split()).lower()
    if not t:
        return None, "unreadable"
    d = mo = y = None
    m = re.search(r"\b(\d{1,2})(?:st|nd|rd|th)?\s*[-/ ]?\s*([a-z]{3,9})\.?\s*[-/ ]?\s*(\d{4}|\d{2})\b", t)
    if m and m.group(2) in MONTHS:
        d, mo, y = int(m.group(1)), MONTHS[m.group(2)], m.group(3)
    else:
        m = re.search(r"\b([a-z]{3,9})\.?\s+(\d{1,2})(?:st|nd|rd|th)?\s+(\d{4}|\d{2})\b", t)   # "April 15 1966"
        if m and m.group(1) in MONTHS:
            mo, d, y = MONTHS[m.group(1)], int(m.group(2)), m.group(3)
        else:
            m = re.search(r"\b(\d{1,2})/(\d{1,2})/(\d{2}|\d{4})\b", t)                       # US m/d/y
            if m:
                mo, d, y = int(m.group(1)), int(m.group(2)), m.group(3)
    if not (d and mo and y):
        return None, "unreadable"
    y = int(y) + (1900 if len(y) == 2 else 0)
    if not (1 <= d <= 31 and 1 <= mo <= 12):
        return None, "unreadable"
    import datetime as _dt
    try:
        _dt.date(y, mo, d)
    except ValueError:
        return None, "unreadable"
    if (year and y != year) or (month and mo != month):
        return f"{y}-{mo:02d}-{d:02d}", "mismatch"
    return f"{y}-{mo:02d}-{d:02d}", "ok"


def clean_time(text: str) -> str | None:
    """The time as printed, minus a date-time group's day prefix ("16/0355Z" -> "0355Z"); None if no time."""
    t = " ".join((text or "").split())
    if not re.search(r"\d{3,4}", t):
        return None
    t = re.sub(r"^\d{1,2}\s*/\s*(?=\d{3,4})", "", t)
    return t[:40]

FAMILIES = [
    ("hoax", r"hoax|fake|fabricat|prank"),
    ("balloon", r"balloon|radiosonde|rawin"),
    ("satellite", r"satellite|re-?entry|rocket|missile|launch"),
    ("astronomical", r"astro|met(e)?or|fireball|star|planet|venus|jupiter|mars|moon|aurora|sirius|capella|comet"),
    ("aircraft", r"aircraft|airplane|plane|jet|helicopter|blimp|refuel|contrail|\ba/?c\b|searchlight on a"),
    ("birds", r"bird"),
    ("light phenomenon", r"searchlight|reflection|mirage|inversion|sundog|parhelion|cloud|lenticular|light"),
    ("psychological", r"psych|hallucin|imagin|mental"),
    ("photographic", r"photo|film|defect|emulsion"),
    ("radar", r"radar"),
    ("other", r"other|debris|kite|chaff|flare|insect|weather|lightning|ball lightning|dust"),
]


NOT_A_VERDICT = re.compile(r"^(no case|case missing|missing|unclassified|restricted|confidential|secret|"
                           r"see \d|see case|duplicate|dup\b)")


def map_verdict(verdict: str) -> tuple[str | None, str | None]:
    """(outcome, explanation) from the verdict as written; (None, None) when it can't be read."""
    v = " ".join((verdict or "").split())
    low = v.lower()
    if not low or low in ("none", "n/a", "unreadable", "illegible"):
        return None, None
    if NOT_A_VERDICT.search(low) or (len(v) > 60 and not low.startswith("other")):
        return None, None
    if re.search(r"insuff|not enough (data|info)|lack of (data|info)", low):
        return "insufficient data", None
    if re.search(r"\bunknown\b|unidentified|unexplained", low):
        return "unresolved", None
    qual = "possible" if re.search(r"\bposs", low) else "probable" if re.search(r"\bprob", low) else None
    fam = next((f for f, pat in FAMILIES if re.search(pat, low)), None)
    if fam is None:
        # a bare abbreviation or initials ("SAH", "Prob HC") or a long description is not a verdict we can use
        core = re.sub(r"\b(prob(ably|able)?|poss(ibly|ible)?|was)\b\.?", "", low).strip(" .:()")
        if len(core) <= 4 or (len(v) > 60 and "other" not in low) or re.fullmatch(r"identified\.?", core) \
                or re.match(r"^[A-Z]{2,3}\b", v):           # reviewer's initials ("JAH ...") with nothing usable
            return ("resolved", "identified (unspecified)") if re.fullmatch(r"identified\.?", core) else (None, None)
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

    def _open(self) -> None:
        """Fetch the start and the cross-reference table once; later pages reuse them."""
        if getattr(self, "offsets", None) is not None:
            return
        off, size = self.e["offset"], self.e["csize"]
        head = self._get(off, off + HEAD - 1)
        if head[:4] != b"PK\x03\x04":
            raise IOError("not a zip local header")
        n, m = struct.unpack("<HH", head[26:30])
        self.start = off + 30 + n + m
        self.pdf_head = head[30 + n + m:]
        self.end = self.start + size
        tail = self._get(max(self.start, self.end - TAIL), self.end - 1)
        sx = re.findall(rb"startxref\s+(\d+)", tail)
        if not sx:
            raise IOError("no startxref")
        xpos = int(sx[-1])
        tail_start = max(0, size - TAIL)
        if xpos < tail_start:                    # big xref table: fetch it from its start
            tail = self._get(self.start + xpos, self.end - 1)
            tail_start = xpos
        xref = tail[xpos - tail_start:]
        self.offsets = _parse_xref(xref)
        root = re.search(rb"/Root\s+(\d+)\s+0\s+R", xref)
        if not self.offsets or not root:
            raise IOError("cross-reference stream (not supported) or no root")
        self.root = int(root.group(1))
        self.objcache: dict[int, bytes] = {}

    def obj(self, num: int, extra: int = 4000) -> bytes:
        if num in self.objcache and len(self.objcache[num]) >= min(extra, 600):
            return self.objcache[num]
        o = self.offsets.get(num)
        if o is None:
            raise IOError(f"object {num} missing")
        if o + 600 < len(self.pdf_head):
            data = self.pdf_head[o:o + extra]
        else:
            data = self._get(self.start + o, min(self.end - 1, self.start + o + extra - 1))
        self.objcache[num] = data
        return data

    @staticmethod
    def _ref(data: bytes, key: bytes) -> int | None:
        mm = re.search(rb"/" + key + rb"\s+(\d+)\s+0\s+R", data)
        return int(mm.group(1)) if mm else None

    def _page(self, n: int) -> bytes:
        """The dictionary of page n (0-based), walking the page tree by its /Count entries."""
        node = self.obj(self._ref(self.obj(self.root), b"Pages"))
        for _ in range(12):
            d = node.split(b"stream")[0]
            if not re.search(rb"/Type\s*/Pages\b", d):
                if n == 0:
                    return node
                raise IOError("page not found")
            kids = re.search(rb"/Kids\s*\[([^\]]*)\]", d)
            if not kids:
                raise IOError("page tree without kids")
            for k in (int(x) for x in re.findall(rb"(\d+)\s+0\s+R", kids.group(1))):
                kd = self.obj(k)
                kh = kd.split(b"stream")[0]
                if re.search(rb"/Type\s*/Pages\b", kh):
                    cnt = int((re.search(rb"/Count\s+(\d+)", kh) or [0, b"1"])[1])
                    if n < cnt:
                        node = kd
                        break
                    n -= cnt
                else:
                    if n == 0:
                        return kd
                    n -= 1
            else:
                raise IOError("page beyond the end")
        raise IOError("page tree too deep")

    def card_image(self, page_no: int = 0) -> tuple[bytes, str]:
        """(image bytes, filter) of page page_no's largest image (0 = the first page)."""
        self._open()
        obj, ref = self.obj, self._ref
        page = self._page(page_no)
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
            raise IOError(f"no image on page {page_no + 1}")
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
        o = self.offsets[num] + s + len(b"stream")
        o += 2 if d[s + 6:s + 8] == b"\r\n" else 1          # the EOL after 'stream'
        if o + length <= len(self.pdf_head):
            return self.pdf_head[o:o + length], filt
        return self._get(self.start + o, self.start + o + length - 1), filt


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


def for_model(jpg: bytes) -> bytes:
    """Faint scans: stretch the contrast before the vision model reads them."""
    from PIL import Image, ImageOps
    with Image.open(io.BytesIO(jpg)) as im:
        im = ImageOps.autocontrast(im.convert("L"), cutoff=1)
        buf = io.BytesIO()
        im.save(buf, "JPEG", quality=90)
        return buf.getvalue()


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


def pick_date(pages: list[dict], verdict_page: int | None, ym: tuple | None) -> dict:
    """Date and time from the page the verdict came from, else the first page that prints a date."""
    year, month = ym or (None, None)
    order = sorted(pages, key=lambda p: p["page"] != verdict_page)
    for p in order:
        if p.get("date"):
            date, status = parse_date(p["date"], year, month)
            return {"date_printed": p["date"], "time_printed": p.get("time") or "", "date_status": status,
                    "date_page": p["page"], "date_read": date if status == "ok" else None,
                    "time_read": clean_time(p.get("time") or "") if status == "ok" else None,
                    "date_method": "vision OCR of the printed date field"}
    return {"date_status": "unreadable", "date_read": None, "time_read": None,
            "date_method": "vision OCR of the printed date field"}


async def store_date(repo, sid: int, rec: dict) -> None:
    """Full date (and time) into the row only when the card agrees with the index's year and month."""
    if rec.get("date_status") != "ok" or not rec.get("date_read"):
        return
    async with repo.db.acquire() as c:
        await c.execute("UPDATE sightings SET date=$2, time_of_day=COALESCE($3, time_of_day) WHERE id=$1",
                        sid, rec["date_read"], rec.get("time_read"))


def choose(pages: list[dict]) -> dict:
    """The verdict to use: a 10073 conclusion box (page 1, else page 2), else a clear handwritten note
    (high confidence only). Records which form and how it was read."""
    for p in pages:
        if p["form"] == "10073" and p["box_verdict"]:
            return {"verdict": p["box_verdict"], "confidence": p["box_confidence"] or "low",
                    "method": "vision OCR of the Project 10073 conclusion box", "form": "10073", "page": p["page"],
                    "card": True}
    for p in pages:
        if p["handwritten"] and p["handwritten_confidence"] == "high":
            form = {"ATIC 329": "Temporary ATIC Form 329", "10073": "Project 10073 record"}.get(p["form"], "page")
            return {"verdict": p["handwritten"], "confidence": "high", "page": p["page"], "form": p["form"],
                    "method": f"handwritten note on {form}, read by vision OCR", "card": p["form"] != "other"}
    first = pages[0] if pages else {}
    return {"verdict": "", "confidence": "low", "method": "not found", "form": first.get("form", ""),
            "page": None, "card": first.get("form") in ("10073", "ATIC 329")}


# ------------------------------------------------------------------ the run
async def read_verdicts(repo, ws: Path, limit: int | None = None, concurrency: int = 3, redo: bool = False,
                        in_order: bool = False, progress=None) -> dict:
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
        rows = await c.fetch("SELECT id, case_ref, year, date FROM sightings WHERE model='catalog: bluebook' "
                             "ORDER BY id")
    entries_ym = {r["case_ref"].split()[-1]: (r["year"], int(r["date"][5:7]) if r["date"] and len(r["date"]) >= 7
                                                else None) for r in rows}
    todo = []
    for r in rows:
        num = r["case_ref"].split()[-1]
        if num not in entries:
            continue
        f = cache / f"{num}.json"
        if redo or not f.exists():
            todo.append((r["id"], num))
            continue
        old = json.loads(f.read_text())
        if not old.get("outcome") and "pages" not in old:      # unread by the one-page reader: try again
            todo.append((r["id"], num))
    if limit and in_order:
        todo = todo[:limit]
    elif limit and limit < len(todo):        # spread over all years, so a pilot is representative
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
                    pages = []
                    for pno in (0, 1):
                        img_path = cache / (f"{num}.jpg" if pno == 0 else f"{num}-p{pno + 1}.jpg")
                        if img_path.exists():
                            jpg = img_path.read_bytes()
                        else:
                            try:
                                data, filt = await asyncio.to_thread(rd.card_image, pno)
                            except IOError:
                                if pno == 0:
                                    raise
                                break                          # no page 2 (or no image on it)
                            jpg = await asyncio.to_thread(to_jpeg, data, filt)
                            img_path.write_bytes(jpg)
                        seen = await asyncio.to_thread(for_model, jpg)
                        raw = await llm._retry(lambda: vision(opts, PROMPT, [seen], max_tokens=700),
                                               attempts=3, base=10)
                        ans = _json_object(raw)
                        pages.append({"page": pno + 1, **{k: str(ans.get(k) or "").strip() for k in
                                      ("form", "box_verdict", "box_confidence", "handwritten",
                                       "handwritten_confidence", "date", "time", "note")}})
                        if pages[-1]["form"] == "10073" and pages[-1]["box_verdict"]:
                            break                              # a conclusion box answer: no need for page 2
                stats["bytes"] += rd.bytes
                stats["requests"] += rd.requests
                rec["bytes"] = rec.get("bytes", 0) + rd.bytes
                rec.update(pages=pages, **choose(pages))
                if rec["method"].startswith("handwritten"):
                    # handwriting is where the model errs (misses and invented words): accept a note only when a
                    # second, zoomed read of the same page agrees
                    pg = rec["page"]
                    img = cache / (f"{num}.jpg" if pg == 1 else f"{num}-p{pg}.jpg")
                    tiles = await asyncio.to_thread(zoom_tiles, img.read_bytes())
                    raw = await llm._retry(lambda: vision(opts, ZOOM_PROMPT, tiles, max_tokens=300), attempts=3,
                                           base=10)
                    z = _json_object(raw)
                    rec["zoom_read"] = str(z.get("note") or "").strip()
                    if same_reading(rec["verdict"], rec["zoom_read"]):
                        rec["method"] += "; confirmed by a second, zoomed read"
                    else:
                        rec["unconfirmed_note"] = rec["verdict"]
                        rec.update(verdict="", confidence="low",
                                   method="handwritten note not confirmed by a second read (left unstated)")
                rec.update(pick_date(pages, rec.get("page"), entries_ym.get(num)))
            except Exception as exc:
                rec.update(error=f"{type(exc).__name__}: {exc}")
                stats["failed"] += 1
        if "error" not in rec:
            outcome, expl = map_verdict(rec["verdict"]) if rec["verdict"] else (None, None)
            rec.update(outcome=outcome, explanation=expl)
            stats["read" if outcome else "unreadable"] += 1
            verdict_txt = (f"Air Force verdict: \"{rec['verdict']}\" ({rec['method']}, page {rec['page']}, "
                           f"{rec['confidence']} confidence)" if outcome else
                           "Air Force verdict not found on the first two pages")
            await store_date(repo, sid, rec)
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
    stats["remapped"] = (await remap(repo, ws))["changed"]
    return stats


async def read_dates(repo, ws: Path, limit: int | None = None, concurrency: int = 6, progress=None) -> dict:
    """For cases cached before the reader took dates: read the date and time from the cached card image of the
    verdict's page (or page 1). Model calls only, no downloads. Resumable: done cases carry date_status."""
    from . import llm
    from .graph_tools import _json_object
    from .media import MediaOptions, vision
    cache = ws / "catalogs" / "bluebook" / "verdicts"
    async with repo.db.acquire() as c:
        rows = await c.fetch("SELECT id, case_ref, year, date FROM sightings WHERE model='catalog: bluebook'")
    by_num = {r["case_ref"].split()[-1]: r for r in rows}
    todo = []
    for f in sorted(cache.glob("*.json")):
        if f.name.endswith(".failed.json"):
            continue
        rec = json.loads(f.read_text())
        if "date_status" in rec or rec.get("case") not in by_num:
            continue
        todo.append((f, rec))
    if limit:
        todo = todo[:limit]
    opts = MediaOptions()
    opts.repo = repo
    sem = asyncio.Semaphore(concurrency)
    stats = {"asked": len(todo), "ok": 0, "mismatch": 0, "unreadable": 0, "failed": 0}

    async def one(f: Path, rec: dict) -> None:
        r = by_num[rec["case"]]
        page = rec.get("page") or 1
        img = cache / (f"{rec['case']}.jpg" if page == 1 else f"{rec['case']}-p{page}.jpg")
        if not img.exists():
            img = cache / f"{rec['case']}.jpg"
            page = 1
        if not img.exists():
            stats["failed"] += 1
            return
        async with sem:
            try:
                seen = await asyncio.to_thread(for_model, img.read_bytes())
                raw = await llm._retry(lambda: vision(opts, DATE_PROMPT, [seen], max_tokens=200),
                                       attempts=3, base=10)
                ans = _json_object(raw)
            except Exception as exc:
                stats["failed"] += 1
                rec["date_error"] = f"{type(exc).__name__}: {exc}"
                f.write_text(json.dumps(rec))
                return
        ym = (r["year"], int(r["date"][5:7]) if r["date"] and len(r["date"]) >= 7 else None)
        rec.update(pick_date([{"page": page, "date": str(ans.get("date") or "").strip(),
                               "time": str(ans.get("time") or "").strip()}], page, ym))
        rec["date_method"] += " (separate pass over the cached card image)"
        stats[rec["date_status"]] += 1
        await store_date(repo, r["id"], rec)
        f.write_text(json.dumps(rec))
        done = sum(stats[k] for k in ("ok", "mismatch", "unreadable", "failed"))
        if progress and (done % 50 == 0 or done == len(todo)):
            await progress(f"  dates {done}/{len(todo)} · ok {stats['ok']}, mismatch {stats['mismatch']}, "
                           f"unreadable {stats['unreadable']}, failed {stats['failed']}")

    await asyncio.gather(*(one(f, rec) for f, rec in todo))
    return stats


async def remap(repo, ws: Path) -> dict:
    """Apply map_verdict again to every cached answer (after the mapping changed). No model calls."""
    cache = ws / "catalogs" / "bluebook" / "verdicts"
    async with repo.db.acquire() as c:
        ids = {r["case_ref"].split()[-1]: r["id"] for r in await c.fetch(
            "SELECT id, case_ref FROM sightings WHERE model='catalog: bluebook'")}
    changed = 0
    for f in cache.glob("*.json"):
        if f.name.endswith(".failed.json"):
            continue
        rec = json.loads(f.read_text())
        outcome, expl = map_verdict(rec.get("verdict") or "") if rec.get("verdict") else (None, None)
        if (outcome, expl) == (rec.get("outcome"), rec.get("explanation")) or rec.get("case") not in ids:
            continue
        rec.update(outcome=outcome, explanation=expl)
        f.write_text(json.dumps(rec))
        txt = (f"Air Force verdict: \"{rec['verdict']}\" ({rec.get('method', 'vision OCR')}, page {rec.get('page')}, "
               f"{rec.get('confidence')} confidence)" if outcome else
               f"Air Force verdict not found on the first two pages" + (f" (card reads \"{rec['verdict']}\", not a "
                                                                        f"verdict)" if rec.get("verdict") else ""))
        async with repo.db.acquire() as c:
            await c.execute("UPDATE sightings SET outcome=$2, explanation=$3, summary=regexp_replace(summary, "
                            "' (Verdict not in the index\\.|Air Force verdict.*)$', '') || ' ' || $4 WHERE id=$1",
                            ids[rec["case"]], outcome, expl, txt + ".")
        changed += 1
    return {"changed": changed}
