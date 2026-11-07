"""Download the files a release page links to (PDFs, videos, images, Office files) into a folder.

Government releases are usually an index page with links to files, often on a separate media host.
fetch_listing reads one page, keeps links whose extension Dixie can import, and downloads them with
resume-by-size, a per-file size cap and a polite delay. Optional: follow same-site pagination links.
"""
from __future__ import annotations

import asyncio
import html
import re
from collections.abc import Awaitable, Callable
from pathlib import Path
from urllib.parse import unquote, urljoin, urlparse

from .importer import SUPPORTED
from .upload import safe_name, unique_path

UA = "Mozilla/5.0 (X11; Linux x86_64) dixie-flatline/0.1 (personal research)"
from .media import IMAGE, MEDIA

# Documents and media only: web pages are read, not downloaded; scripts and styles are site chrome.
FILE_TYPES = MEDIA | {".pdf", ".epub", ".txt", ".md", ".csv", ".json", ".xml", ".doc", ".xls", ".ppt", ".zip"}
CHROME = re.compile(r"/(desktopmodules|themes?|assets/img|static/img|icons?|sprites?)/|logo|favicon|banner|seal",
                    re.I)
MIN_IMAGE_BYTES = 30_000      # smaller images on a release page are decoration
_HREF = re.compile(r"""(?:href|src)\s*=\s*["']([^"'#]+)["']""", re.I)

Progress = Callable[[str], Awaitable[None]] | None

MAX_UNZIPPED = 40 * 1024 ** 3      # refuse archives that expand beyond this
JUNK = ("__MACOSX/", ".DS_Store", "Thumbs.db", "desktop.ini")


def safe_unzip(zip_path: Path, dest: Path, types: set[str] | None = None) -> list[Path]:
    """Extract a ZIP's importable files into dest. Refuses paths that escape dest, links, and archives
    that would expand past MAX_UNZIPPED; skips macOS/Windows junk. Returns the extracted files."""
    import shutil
    import stat
    import zipfile
    types = types or (SUPPORTED - {".zip"})
    dest = dest.resolve()
    out = []
    with zipfile.ZipFile(zip_path) as z:
        infos = [i for i in z.infolist() if not i.is_dir() and not any(j in i.filename for j in JUNK)]
        total = sum(i.file_size for i in infos)
        if total > MAX_UNZIPPED:
            raise ValueError(f"{zip_path.name} would expand to {total / 1e9:.1f} GB (limit {MAX_UNZIPPED / 1e9:.0f} GB)")
        for i in infos:
            if stat.S_ISLNK(i.external_attr >> 16):
                continue
            target = (dest / i.filename).resolve()
            if dest not in target.parents:
                raise ValueError(f"{zip_path.name}: entry {i.filename!r} would escape the folder")
            if target.suffix.lower() not in types:
                continue
            target.parent.mkdir(parents=True, exist_ok=True)
            if target.exists() and target.stat().st_size == i.file_size:
                out.append(target)
                continue
            with z.open(i) as src, open(target, "wb") as f:
                shutil.copyfileobj(src, f, 1 << 20)
            out.append(target)
    return out


def file_links(page_html: str, base: str, types: set[str] | None = None) -> list[str]:
    types = types or FILE_TYPES
    out = []
    for raw in _HREF.findall(page_html):
        url = urljoin(base, html.unescape(raw.strip()))
        if not url.startswith(("http://", "https://")):
            continue
        suffix = Path(unquote(urlparse(url).path)).suffix.lower()
        if suffix in types and url not in out and not (suffix in IMAGE and CHROME.search(url)):
            out.append(url)
    return out


def page_links(page_html: str, base: str, pattern: str) -> list[str]:
    host = urlparse(base).netloc
    rx = re.compile(pattern)
    out = []
    for raw in _HREF.findall(page_html):
        url = urljoin(base, html.unescape(raw.strip())).split("#")[0]
        if urlparse(url).netloc == host and rx.search(url) and url not in out and url != base:
            out.append(url)
    return out


_TYPE_EXT = {"text/plain": ".txt", "application/pdf": ".pdf", "application/epub+zip": ".epub",
             "application/zip": ".zip", "image/jpeg": ".jpg", "image/png": ".png", "image/tiff": ".tif",
             "video/mp4": ".mp4", "audio/mpeg": ".mp3", "text/csv": ".csv", "application/json": ".json",
             "application/msword": ".doc",
             "application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx"}


async def _direct_file(r, url: str, into: Path, ctype: str, max_mb: int, dry_run: bool, say) -> dict:
    """The URL is a file itself (a Gutenberg .txt.utf-8, a PDF link), not a page listing files: save it,
    naming it with an extension the importer knows."""
    from urllib.parse import unquote, urlparse
    name = unquote(Path(urlparse(str(r.url)).path).name) or "download"
    ext = _TYPE_EXT.get(ctype)
    if ext and not name.lower().endswith(ext):
        name = re.sub(r"\.(utf-?8|ascii|latin-?1)$", "", name, flags=re.I)
        if not name.lower().endswith(ext):
            name += ext
    base = {"links": [url], "pages": [url], "downloaded": [], "skipped": [], "failed": []}
    if dry_run:
        return base
    size = len(r.content)
    if size > max_mb * 1e6:
        base["skipped"].append((url, f"{size / 1e6:.0f} MB over the {max_mb} MB cap"))
        return base
    target = into / name
    if target.exists() and target.stat().st_size == size:
        base["skipped"].append((url, "already downloaded"))
        return base
    target.write_bytes(r.content)
    await say(f"saved {name} ({size / 1e6:.1f} MB): the address is a file, not a page of links")
    base["downloaded"].append(str(target))
    return base


async def fetch_listing(url: str, into: Path, types: set[str] | None = None, max_mb: int = 2048,
                        follow: str | None = None, max_pages: int = 20, delay: float = 0.5,
                        progress: Progress = None, dry_run: bool = False, match: str | None = None,
                        keep_zips: bool = False) -> dict:
    """Download linked files from url (and pages matching `follow`, a regex) into `into`.
    match: only links whose URL matches this regex. ZIPs are unpacked into a folder named after them
    (and deleted unless keep_zips)."""
    import httpx

    async def say(m: str) -> None:
        if progress:
            await progress(m)
    into.mkdir(parents=True, exist_ok=True)
    seen_pages, queue, links = set(), [url], []
    async with httpx.AsyncClient(timeout=60, follow_redirects=True, headers={"User-Agent": UA}) as c:
        while queue and len(seen_pages) < max_pages:
            page = queue.pop(0)
            if page in seen_pages:
                continue
            seen_pages.add(page)
            r = await c.get(page)
            r.raise_for_status()
            ctype = r.headers.get("content-type", "").split(";")[0].strip().lower()
            if page == url and ctype and "html" not in ctype:
                return await _direct_file(r, url, into, ctype, max_mb, dry_run, say)
            for link in file_links(r.text, str(r.url), types):
                if link not in links:
                    links.append(link)
            if follow:
                queue += [p for p in page_links(r.text, str(r.url), follow) if p not in seen_pages]
        if match:
            rx = re.compile(match, re.I)
            links = [u for u in links if rx.search(u)]
        await say(f"{len(links)} file link(s) on {len(seen_pages)} page(s)")
        if dry_run:
            return {"links": links, "pages": sorted(seen_pages), "downloaded": [], "skipped": [], "failed": []}
        done, skipped, failed = [], [], []
        for i, link in enumerate(links, 1):
            name = safe_name(unquote(Path(urlparse(link).path).name))
            target = into / name
            try:
                head = await c.head(link)
                size = int(head.headers.get("content-length") or 0)
                if size and size > max_mb * 1024 * 1024:
                    skipped.append((link, f"{size / 1e6:.0f} MB over the {max_mb} MB cap"))
                    continue
                if Path(name).suffix.lower() in IMAGE and size and size < MIN_IMAGE_BYTES:
                    skipped.append((link, "small image, likely page decoration"))
                    continue
                if target.exists() and size and target.stat().st_size == size:
                    skipped.append((link, "already downloaded"))
                    continue
                if target.exists():
                    target = unique_path(into, name)
                part = target.with_name(target.name + ".part")
                got = 0
                async with c.stream("GET", link) as resp:
                    resp.raise_for_status()
                    with open(part, "wb") as f:
                        async for chunk in resp.aiter_bytes(1 << 20):
                            got += len(chunk)
                            if got > max_mb * 1024 * 1024:
                                raise ValueError(f"over the {max_mb} MB cap")
                            f.write(chunk)
                part.replace(target)
                await say(f"[{i}/{len(links)}] {name} {got / 1e6:.1f} MB")
                if target.suffix.lower() == ".zip":
                    files = await asyncio.to_thread(safe_unzip, target, into / target.stem)
                    if not keep_zips:
                        target.unlink()
                    await say(f"  unpacked {len(files)} file(s) into {into / target.stem}")
                    done += [str(f) for f in files]
                else:
                    done.append(str(target))
            except Exception as exc:
                failed.append((link, f"{type(exc).__name__}: {exc}"[:200]))
                for leftover in into.glob(name + ".part"):
                    leftover.unlink(missing_ok=True)
            await asyncio.sleep(delay)
    return {"links": links, "pages": sorted(seen_pages), "downloaded": done, "skipped": skipped, "failed": failed}
