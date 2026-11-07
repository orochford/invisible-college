"""Book metadata: ISBNs and copyright years found in the text, EPUB OPF fields, Open Library lookups.

Stored on the document: author and published (year) columns, the rest in meta["book"]:
{isbn, publisher, language, subjects, series, edition, description, openlibrary, copyright_year}.
Lookups only fill empty fields; differences are reported, and applied only when asked to overwrite.
"""
from __future__ import annotations

import os
import re

_ISBN_RE = re.compile(r"ISBN(?:-1[03])?:?\s*((?:97[89][-\s]?)?(?:\d[-\s]?){9}[\dXx])\b|\b(97[89][-\s]?(?:\d[-\s]?){9}\d)\b")
_COPYRIGHT_RE = re.compile(r"(?:copyright|©|\(c\))\s*(?:©\s*)?(?:by\s+)?[^\n\d]{0,40}?(1[5-9]\d\d|20\d\d)", re.I)


def isbn_valid(raw: str) -> str | None:
    """Normalised ISBN-13 or ISBN-10 if the checksum holds, else None."""
    s = re.sub(r"[^0-9Xx]", "", raw).upper()
    if len(s) == 13 and s.isdigit():
        total = sum(int(d) * (1 if i % 2 == 0 else 3) for i, d in enumerate(s[:12]))
        return s if (10 - total % 10) % 10 == int(s[12]) else None
    if len(s) == 10 and s[:9].isdigit():
        total = sum((10 - i) * int(d) for i, d in enumerate(s[:9])) + (10 if s[9] == "X" else int(s[9]) if s[9].isdigit() else -999)
        return s if total % 11 == 0 else None
    return None


def find_isbns(text: str) -> list[str]:
    out = []
    for m in _ISBN_RE.finditer(text):
        v = isbn_valid(m.group(1) or m.group(2) or "")
        if v and v not in out:
            out.append(v)
    return out


def copyright_year(text: str) -> str | None:
    years = [int(m.group(1)) for m in _COPYRIGHT_RE.finditer(text)]
    return str(min(years)) if years else None


def hints_from_pages(pages_text: list[str]) -> dict:
    """ISBN and copyright year from the front and back matter of a book."""
    front = "\n".join(pages_text[:10])
    back = "\n".join(pages_text[-3:]) if len(pages_text) > 10 else ""
    out: dict = {}
    isbns = find_isbns(front + "\n" + back)
    if isbns:
        out["isbn"] = isbns[0]
        if len(isbns) > 1:
            out["other_isbns"] = isbns[1:5]
    year = copyright_year(front)
    if year:
        out["copyright_year"] = year
    return out


def epub_metadata(book) -> dict:
    """Book fields from an ebooklib EpubBook's OPF."""
    def all_dc(name: str) -> list[str]:
        return [v[0].strip() for v in book.get_metadata("DC", name) if v and v[0] and v[0].strip()]
    out: dict = {}
    for ident in book.get_metadata("DC", "identifier"):
        value, attrs = ident[0] or "", ident[1] or {}
        scheme = " ".join(str(v) for v in attrs.values()).lower()
        v = isbn_valid(value.replace("urn:isbn:", ""))
        if v and ("isbn" in scheme or "isbn" in value.lower() or len(re.sub(r"\D", "", value)) in (10, 13)):
            out["isbn"] = v
            break
    for key, name in (("publisher", "publisher"), ("language", "language"), ("description", "description")):
        vals = all_dc(name)
        if vals:
            out[key] = re.sub(r"<[^>]+>", " ", vals[0]).strip()[:1000]
    subjects = all_dc("subject")
    if subjects:
        out["subjects"] = subjects[:12]
    creators = all_dc("creator")
    if len(creators) > 1:
        out["authors"] = creators
    for meta in book.get_metadata("OPF", None) or []:
        attrs = meta[1] or {}
        if attrs.get("name") == "calibre:series":
            out["series"] = attrs.get("content")
        if attrs.get("name") == "calibre:series_index":
            out["series_index"] = attrs.get("content")
    return out


# ------------------------------------------------------------ Open Library
def _ua() -> dict:
    contact = os.environ.get("DIXIE_CONTACT", "").strip()
    return {"User-Agent": "dixie-flatline/0.1 (personal research)" + (f" {contact}" if contact else "")}


async def openlibrary_lookup(isbn: str | None = None, title: str | None = None, author: str | None = None,
                             limit: int = 3) -> list[dict]:
    """Candidate records: {title, author, year, publisher, isbn, subjects, language, pages, key}."""
    import httpx
    out = []
    async with httpx.AsyncClient(timeout=25, follow_redirects=True, headers=_ua()) as c:
        if isbn:
            r = await c.get(f"https://openlibrary.org/isbn/{isbn}.json")
            if r.status_code == 200:
                e = r.json()
                authors = []
                for a in e.get("authors", [])[:4]:
                    ar = await c.get(f"https://openlibrary.org{a['key']}.json")
                    if ar.status_code == 200:
                        authors.append(ar.json().get("name"))
                subjects = []
                work = (e.get("works") or [{}])[0].get("key")
                if work:
                    wr = await c.get(f"https://openlibrary.org{work}.json")
                    if wr.status_code == 200:
                        subjects = wr.json().get("subjects", [])[:10]
                year = re.search(r"\b(1[5-9]\d\d|20\d\d)\b", e.get("publish_date", "") or "")
                out.append({"title": e.get("title"), "author": ", ".join(a for a in authors if a) or None,
                            "year": year.group(1) if year else None,
                            "publisher": (e.get("publishers") or [None])[0], "isbn": isbn,
                            "subjects": subjects, "pages": e.get("number_of_pages"),
                            "key": work or e.get("key"), "match": "isbn"})
        if not out and (title or author):
            params = {"limit": limit, "fields": "key,title,author_name,first_publish_year,publisher,isbn,subject,"
                                                "language,number_of_pages_median"}
            if title:
                params["title"] = title
            if author:
                params["author"] = author
            r = await c.get("https://openlibrary.org/search.json", params=params)
            if r.status_code == 200:
                for d in r.json().get("docs", [])[:limit]:
                    isbns = [i for i in d.get("isbn", []) if len(i) == 13][:1] or d.get("isbn", [])[:1]
                    out.append({"title": d.get("title"), "author": ", ".join(d.get("author_name", [])[:3]) or None,
                                "year": str(d["first_publish_year"]) if d.get("first_publish_year") else None,
                                "publisher": (d.get("publisher") or [None])[0], "isbn": isbns[0] if isbns else None,
                                "subjects": d.get("subject", [])[:10], "language": (d.get("language") or [None])[0],
                                "pages": d.get("number_of_pages_median"), "key": d.get("key"), "match": "search"})
    return out


def _clean_title(t: str) -> str:
    t = re.sub(r"[_]+", " ", t)
    return re.sub(r"\s*[\(\[].*?[\)\]]\s*", " ", t).strip()


async def enrich_document(repo, doc, overwrite: bool = False, candidate: dict | None = None) -> str:
    """Fill a document's missing book fields from Open Library. Returns what changed and what differs."""
    book = dict(doc.meta.get("book") or {})
    if candidate is None:
        cands = await openlibrary_lookup(book.get("isbn"), _clean_title(doc.title),
                                         (doc.author or "").split(",")[0] or None)
        if not cands:
            return f"doc {doc.id}: no Open Library match"
        candidate = cands[0]
    changes, conflicts = {}, []
    current = {"author": doc.author, "year": doc.year, "title": doc.title,
               **{k: book.get(k) for k in ("publisher", "isbn", "subjects", "language")}}
    for field_ in ("author", "year", "publisher", "isbn", "subjects", "language", "title"):
        new = candidate.get(field_)
        old = current.get(field_)
        if not new:
            continue
        if field_ == "title" and old:
            if old.lower() != str(new).lower():
                conflicts.append(f"title: '{old}' vs '{new}'")
            continue
        if not old or overwrite:
            if old != new:
                changes[field_] = new
        elif str(old).lower() != str(new).lower() and field_ not in ("subjects",):
            conflicts.append(f"{field_}: '{old}' vs '{new}'")
    if candidate.get("key"):
        book["openlibrary"] = f"https://openlibrary.org{candidate['key']}"
    for k in ("publisher", "isbn", "subjects", "language"):
        if k in changes:
            book[k] = changes[k]
    await repo.update_document_fields(doc.id, author=changes.get("author"),
                                      published=changes.get("year"), meta_book=book)
    msg = f"doc {doc.id} {doc.title}: " + (", ".join(f"{k} → {v if not isinstance(v, list) else ', '.join(v[:3])}"
                                                    for k, v in changes.items()) or "nothing missing")
    if conflicts:
        msg += " · differs (kept): " + "; ".join(conflicts)
    return msg
