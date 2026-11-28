"""Extraction parity, Python side: run the Python readers (dixie/sources.py, dixie/media.py) on the library's
files and on fixtures, and write what they return as JSON for the Go side (internal/extract parity_test.go)
to rerun and compare.

    systemd-run --user --scope -q -p MemoryMax=1500M .venv/bin/python scripts/extract_parity.py \\
        --dsn postgresql://dixie:dixie@127.0.0.1:5433/dixie --out /tmp/extract_parity_py.json
    DIXIE_EXTRACT_PARITY_PY=/tmp/extract_parity_py.json DIXIE_FFMPEG=$(.venv/bin/python -c \\
        'import imageio_ffmpeg; print(imageio_ffmpeg.get_ffmpeg_exe())') go test ./internal/extract -run Parity -v

    .venv/bin/python scripts/extract_parity.py --fixtures    # rewrite internal/extract/testdata/python_expected.json

Read-only: the database connection is opened with default_transaction_read_only=on, files are only read, and
nothing is fetched (web extraction runs on HTML already here: RSS item bodies stored in the database, and the
public test pages shipped with go-trafilatura). Inputs:

  epub/docx/pptx/xlsx  every such file in the library's documents (meta original_path), in the workspace, and
                       the fixtures
  text                 text/markdown/html documents of the library, workspace HTML files, the fixtures
  html                 _html_to_text on every stored RSS item body (real-world HTML)
  web                  read_web(url, html) on RSS bodies of web documents wrapped as a page, and on
                       go-trafilatura's test pages
  image                image_metadata on every image document's file
  probe                ffmpeg probe on a sample of video documents
  targets/clean/year   fixed strings
"""
from __future__ import annotations

import argparse
import asyncio
import dataclasses
import glob
import json
import os
import random
import sys
import traceback
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
TESTDATA = ROOT / "internal" / "extract" / "testdata"
WORKSPACE = Path(os.environ.get("DIXIE_WORKSPACE", Path.home() / "dixie-workspace"))
SKIP_DIRS = {"tools", "models", "node_modules", ".venv", "site-packages", "backups"}

TARGETS = [
    "", "   ", "#tag only", "#a #b", "/etc/hostname", "'/etc/hostname'", "/etc/host\\ name",
    "file:///etc/hostname", "file:///etc/host%20name", "https://example.com/a b", "http://x.org #t1 /etc/hosts",
    "~/", "~", "~/dixie/README.md", "/tmp/does not exist.pdf", "\"unbalanced", "/etc/hostname /etc/hosts",
    "a\\", "''", "\"a b\" c", "/etc//hosts/", "./x/../y", "#", "/home/someoneelse/file.pdf", "C:\\Users\\me\\a.pdf",
    "/Users/me/a.pdf", "file://localhost/etc/hosts", "\"double \\\" quote\" 'single \\ back'",
]
CLEAN = [
    "", "  a  ", "word-\nwrap", "Word-\nWrap", "a\r\nb", "x \t\ny", "a\n\n\n\nb", "\xa0lead and trail\u3000",
    "co-\nop-\nerate", "\x1cfs\x1d", "end-\n", "tab\t\n\n\nnext",
]
YEARS = ["", "1999", "c. 1974-05-01", "D:20010203", "May 1492", "1500", "2099", "2100", "no year", "١٩٧٤", "  19 84"]


def source_dict(src) -> dict:
    d = dataclasses.asdict(src)
    return d


def run(rec: dict, fn, *args) -> dict:
    try:
        rec["result"] = fn(*args)
    except Exception as exc:  # noqa: BLE001 - an error is an outcome to compare
        rec["error"] = f"{type(exc).__name__}: {exc}"[:300]
    return rec


def workspace_files(exts: set[str]) -> list[Path]:
    out = []
    for dirpath, dirnames, filenames in os.walk(WORKSPACE):
        dirnames[:] = [d for d in dirnames if d not in SKIP_DIRS and not d.startswith(".")]
        for f in filenames:
            if Path(f).suffix.lower() in exts:
                out.append(Path(dirpath) / f)
    return sorted(out)


def name_index() -> dict:
    idx: dict = {}
    for dirpath, dirnames, filenames in os.walk(WORKSPACE):
        dirnames[:] = [d for d in dirnames if d not in SKIP_DIRS and not d.startswith(".")]
        for f in filenames:
            idx.setdefault(f, []).append(Path(dirpath) / f)
    return idx


def resolve(meta: dict, idx: dict) -> Path | None:
    """The file a document was imported from: original_path, or file_name (with the same size) under it or in
    the workspace."""
    op = meta.get("original_path")
    if op and Path(op).is_file():
        return Path(op)
    name, size = meta.get("file_name"), meta.get("size")
    for cand in idx.get(name or "", []):
        if op and not str(cand).startswith(op.rstrip("/")):
            continue
        try:
            if size is None or cand.stat().st_size == size:
                return cand
        except OSError:
            pass
    for cand in idx.get(name or "", []):
        try:
            if size is None or cand.stat().st_size == size:
                return cand
        except OSError:
            pass
    return None


async def library(dsn: str) -> tuple[list[dict], list[dict]]:
    import asyncpg
    conn = await asyncpg.connect(dsn, server_settings={"default_transaction_read_only": "on"})
    try:
        docs = [dict(r) for r in await conn.fetch(
            "select id, kind, source, meta::text as meta from documents "
            "where kind in ('epub','docx','pptx','xlsx','text','image','video','audio','web') "
            "or meta->>'original_path' ~* '\\.(epub|docx|pptx|xlsx|md|txt|html?)$'")]
        rss = [dict(r) for r in await conn.fetch(
            "select r.id, r.title, coalesce(r.resolved_link, r.link) as link, r.content, r.document_id, d.kind "
            "from rss_items r left join documents d on d.id = r.document_id "
            "where coalesce(r.content, '') <> '' order by r.id")]
    finally:
        await conn.close()
    for d in docs:
        d["meta"] = json.loads(d["meta"] or "{}")
    return docs, rss


def page_for(item: dict) -> str:
    import html as h
    title = h.escape(item["title"] or "")
    return (f"<!DOCTYPE html><html><head><meta charset='utf-8'><title>{title}</title></head><body>"
            f"<header><nav><a href='/'>Home</a> <a href='/news'>News</a></nav></header><main><article>"
            f"<h1>{title}</h1>{item['content']}</article></main><footer><p>Copyright notice of the site</p>"
            f"</footer></body></html>")


def fixture_records() -> list[dict]:
    from dixie import media, sources
    recs = []
    for p in sorted(TESTDATA.glob("*")):
        s = p.suffix.lower()
        if s == ".epub":
            recs.append(run({"reader": "epub", "path": str(p)}, lambda q: source_dict(sources.read_epub(q)), p))
        elif s == ".docx":
            recs.append(run({"reader": "docx", "path": str(p)}, lambda q: source_dict(media.read_docx(q)), p))
        elif s == ".pptx":
            recs.append(run({"reader": "pptx", "path": str(p)}, lambda q: source_dict(media.read_pptx(q)), p))
        elif s == ".xlsx":
            recs.append(run({"reader": "xlsx", "path": str(p)}, lambda q: source_dict(media.read_xlsx(q)), p))
    for p in sorted((TESTDATA / "html").glob("*")):
        recs.append(run({"reader": "text", "path": str(p)}, lambda q: source_dict(sources.read_text(q)), p))
    for p in [ROOT / "tests" / "fixtures" / "skies.epub"]:
        if p.exists():
            recs.append(run({"reader": "epub", "path": str(p)}, lambda q: source_dict(sources.read_epub(q)), p))
    for s in CLEAN:
        recs.append({"reader": "clean", "input": s, "result": sources._clean(s)})
    for s in YEARS:
        recs.append({"reader": "year", "input": s, "result": sources._year(s)})
    for s in TARGETS:
        t, tags = sources.parse_targets(s)
        recs.append({"reader": "targets", "input": s, "result": {"targets": t, "tags": tags}})
        recs.append({"reader": "missing_hint", "input": s, "result": sources.missing_hint(s)})
    for s in ["a.docx", "B.MP4", "c.pdf", "d.tar.gz", ".hidden", "noext", "x.jpeg"]:
        recs.append({"reader": "is_media", "input": s, "result": media.is_media(Path(s))})
    for rec in recs:
        if "path" in rec:
            rec["path"] = os.path.relpath(rec["path"], ROOT)
            if isinstance(rec.get("result"), dict) and rec["result"].get("path"):
                rec["result"]["path"] = rec["path"]
    return recs


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--dsn")
    ap.add_argument("--out")
    ap.add_argument("--fixtures", action="store_true", help="write testdata/python_expected.json only")
    ap.add_argument("--web-pages", type=int, default=120, help="go-trafilatura comparison pages to sample")
    ap.add_argument("--videos", type=int, default=20)
    a = ap.parse_args()
    from dixie import media, sources

    if a.fixtures:
        os.chdir(ROOT)
        out = TESTDATA / "python_expected.json"
        out.write_text(json.dumps(fixture_records(), ensure_ascii=False, indent=1, default=str) + "\n")
        print("wrote", out)
        return
    if not (a.dsn and a.out):
        sys.exit("--dsn and --out are required (or --fixtures)")

    docs, rss = asyncio.run(library(a.dsn))
    idx = name_index()
    recs: list[dict] = []
    seen: set[str] = set()

    def add_file(reader: str, path: Path, doc_id=None):
        key = f"{reader}:{path}"
        if key in seen:
            return
        seen.add(key)
        fn = {"epub": sources.read_epub, "docx": media.read_docx, "pptx": media.read_pptx,
              "xlsx": media.read_xlsx, "text": sources.read_text}[reader]
        recs.append(run({"reader": reader, "path": str(path), "doc": doc_id}, lambda q: source_dict(fn(q)), path))

    counts = {"library_docs": {}, "unresolved": []}
    for d in docs:
        counts["library_docs"][d["kind"]] = counts["library_docs"].get(d["kind"], 0) + 1
    by_kind = {"epub": "epub", "docx": "docx", "pptx": "pptx", "xlsx": "xlsx"}
    for d in docs:
        p = resolve(d["meta"], idx)
        suffix = p.suffix.lower() if p else ""
        if d["kind"] in ("image",):
            if p is None:
                counts["unresolved"].append(d["id"])
                continue
            recs.append(run({"reader": "image", "path": str(p), "doc": d["id"],
                             "sha256_meta": d["meta"].get("sha256")}, media.image_metadata, p))
            recs.append(run({"reader": "sha256", "path": str(p), "doc": d["id"]}, media.sha256_file, p))
        elif suffix[1:] in by_kind:
            add_file(by_kind[suffix[1:]], p, d["id"])
        elif p is not None and suffix in {".md", ".markdown", ".txt", ".rst", ".html", ".htm"}:
            add_file("text", p, d["id"])
        elif d["kind"] in ("video", "audio") and p is None:
            counts["unresolved"].append(d["id"])
    for p in workspace_files({".epub"}):
        add_file("epub", p)
    for p in workspace_files({".docx"}):
        add_file("docx", p)
    for p in workspace_files({".pptx"}):
        add_file("pptx", p)
    for p in workspace_files({".xlsx"}):
        add_file("xlsx", p)
    for p in workspace_files({".html", ".htm", ".md", ".txt"}):
        if p.stat().st_size < 5_000_000:
            add_file("text", p)

    vids = [d for d in docs if d["kind"] in ("video", "audio")]
    random.Random(7).shuffle(vids)
    nvid = 0
    for d in vids:
        if nvid >= a.videos:
            break
        p = resolve(d["meta"], idx)
        if p is None:
            continue
        nvid += 1
        recs.append(run({"reader": "probe", "path": str(p), "doc": d["id"]}, media.probe, p))

    for item in rss:
        recs.append(run({"reader": "html", "input": item["content"], "rss": item["id"]},
                        lambda s: list(sources._html_to_text(s)), item["content"]))
    for item in rss:
        if item["kind"] == "web" and len(item["content"]) >= 800:
            page = page_for(item)
            recs.append(run({"reader": "web", "url": item["link"], "input": page, "rss": item["id"]},
                            lambda u, h: source_dict(sources.read_web(u, h)), item["link"], page))
    tf = sorted(glob.glob(str(Path.home() / "go/pkg/mod/github.com/markusmobius/go-trafilatura@*/test-files")))
    if tf:
        pages = sorted(glob.glob(tf[-1] + "/comparison/*.html"))
        random.Random(11).shuffle(pages)
        for p in pages[:a.web_pages] + sorted(glob.glob(tf[-1] + "/mock/*.html"))[:40]:
            raw = Path(p).read_bytes()
            try:
                page = raw.decode("utf-8")
            except UnicodeDecodeError:
                continue
            url = "https://example.org/" + Path(p).stem
            recs.append(run({"reader": "web", "url": url, "path": p}, lambda u, h: source_dict(sources.read_web(u, h)),
                            url, page))
    for r in fixture_records():
        r["fixture"] = True
        recs.append(r)
    Path(a.out).write_text(json.dumps({"counts": counts, "records": recs}, ensure_ascii=False, default=str))
    by = {}
    for r in recs:
        by[r["reader"]] = by.get(r["reader"], 0) + 1
    print(json.dumps({"records": by, "counts": {"library_docs": counts["library_docs"],
                                                 "unresolved": len(counts["unresolved"])}}))


if __name__ == "__main__":
    try:
        main()
    except Exception:
        traceback.print_exc()
        sys.exit(1)
