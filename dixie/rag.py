"""Document ingestion and retrieval over Postgres/pgvector."""
from __future__ import annotations

from collections.abc import Callable, Awaitable
from pathlib import Path

from . import llm
from .config import settings
from .models import Chunk
from .repo import Repo

TEXT_SUFFIXES = {".pdf", ".epub", ".txt", ".md", ".markdown", ".rst", ".py", ".js", ".ts", ".tsx", ".json", ".yaml", ".yml",
                 ".toml", ".csv", ".html", ".htm", ".sql", ".sh", ".go", ".rs", ".java", ".c", ".h", ".cpp"}


def chunk_text(text: str, size: int | None = None, overlap: int | None = None) -> list[str]:
    """Split text into overlapping chunks, preferring paragraph then line boundaries."""
    size = size or settings.dixie_chunk_size
    overlap = overlap if overlap is not None else settings.dixie_chunk_overlap
    text = text.strip()
    if not text:
        return []
    if len(text) <= size:
        return [text]
    chunks: list[str] = []
    start = 0
    n = len(text)
    while start < n:
        end = min(start + size, n)
        if end < n:
            # back off to a natural boundary inside the last 30% of the window
            window = text[start:end]
            floor = int(size * 0.7)
            for sep in ("\n\n", "\n", ". ", " "):
                cut = window.rfind(sep)
                if cut >= floor:
                    end = start + cut + len(sep)
                    break
        piece = text[start:end].strip()
        if piece:
            chunks.append(piece)
        if end >= n:
            break
        start = max(end - overlap, start + 1)
    return chunks


def iter_files(path: Path) -> list[Path]:
    if path.is_file():
        return [path]
    out = []
    for p in sorted(path.rglob("*")):
        if p.is_file() and p.suffix.lower() in TEXT_SUFFIXES and ".git" not in p.parts and ".venv" not in p.parts:
            out.append(p)
    return out


def fuse(lists: list[list[Chunk]], k: int = 60) -> list[Chunk]:
    """Reciprocal rank fusion: a chunk's score is the sum of 1/(k + rank) over the lists it appears in, so
    one ranked high by either search, or ranked fairly by both, rises. Keeps the first copy of each chunk."""
    score: dict[int, float] = {}
    first: dict[int, Chunk] = {}
    for hits in lists:
        for rank, c in enumerate(hits):
            score[c.id] = score.get(c.id, 0.0) + 1.0 / (k + rank + 1)
            first.setdefault(c.id, c)
    return sorted(first.values(), key=lambda c: -score[c.id])


class RAG:
    def __init__(self, repo: Repo, workspace: Path | None = None) -> None:
        self.repo = repo
        self.workspace = workspace          # keyframes and import logs go under it
        self.media_defaults: dict = {}      # MediaOptions overrides (ocr, vision, transcribe)
        self.scope: list[int] = []          # collection ids that searches default to ([] = everything)
        self.documents: list[int] = []      # document ids searches default to (the reader's Ask panel); [] = any
        self.last_rerank_error: str | None = None   # set when a search couldn't rerank

    async def ingest_text(self, title: str, source: str, text: str, tags: list[str] | None = None,
                          created_by: str | None = None) -> int:
        """Replace any prior document with this source (keeping its tags), embed, store. Returns chunk count."""
        _, n = await self.ingest_text_id(title, source, text, tags, created_by)
        return n

    async def ingest_text_id(self, title: str, source: str, text: str, tags: list[str] | None = None,
                             created_by: str | None = None, kind: str = "note") -> tuple[int | None, int]:
        from .sources import Page, Source
        src = Source(title=title, kind=kind, pages=[Page("1", text.strip())])
        return await self.ingest_source(src, source, tags, created_by)

    async def ingest_source(self, src, source_key: str | None = None, tags: list[str] | None = None,
                            created_by: str | None = None, collection_id: int | None = None) -> tuple[int | None, int]:
        """Store a sources.Source: document + pages + page-anchored chunks. Re-ingest replaces, keeping tags."""
        key = source_key or src.url or src.path or f"{src.kind}://{src.title}"
        pieces: list[str] = []
        page_idxs: list[int] = []
        for i, page in enumerate(src.pages):
            for chunk in chunk_text(page.text):
                pieces.append(chunk)
                page_idxs.append(i)
        if not pieces:
            return None, 0
        embeddings = await llm.embed(settings.dixie_embedding_model, pieces)
        prior = await self.repo.get_document_by_source(key)
        merged = (prior.tags if prior else []) + (tags or [])
        if collection_id is None and prior is not None:
            collection_id = prior.collection_id
        await self.repo.delete_document_by_source(key)
        doc_id = await self.repo.create_document(src.title, key, merged, created_by, kind=src.kind, author=src.author,
                                                 published=src.published, url=src.url, meta=src.meta,
                                                 collection_id=collection_id)
        await self.repo.add_pages(doc_id, [(pg.label, pg.text) for pg in src.pages])
        await self.repo.add_chunks(doc_id, pieces, embeddings, page_idxs)
        return doc_id, len(pieces)

    async def ingest_target(self, target: str, tags: list[str] | None = None,
                            created_by: str | None = None, collection_id: int | None = None) -> tuple[int | None, int, str]:
        """Ingest one file path or URL. Returns (doc_id, chunks, title).

        Local files go through the media readers (OCR for scans, vision for images, transcription for
        video and audio, Office formats) and are skipped when the same content is already imported.
        """
        from .sources import load
        p = Path(target).expanduser()
        url = target if target.startswith(("http://", "https://")) else None
        if url:
            p = await self._download_if_file(url)
            if p is None:                   # an ordinary web page
                src = await load(url)
                doc_id, n = await self.ingest_source(src, None, tags, created_by, collection_id)
                return doc_id, n, src.title
        elif not p.is_file():
            src = await load(target)
            doc_id, n = await self.ingest_source(src, None, tags, created_by, collection_id)
            return doc_id, n, src.title
        import asyncio
        from datetime import datetime

        from .media import MediaOptions, read_any, sha256_file
        sha = await asyncio.to_thread(sha256_file, p)
        dup = await self.repo.find_document_by_hash(sha)
        if dup:
            if tags:
                await self.repo.update_document(dup[0], add_tags=tags)
            if collection_id and dup[2] is None:      # a duplicate with no collection joins this one
                await self.repo.set_document_collection([dup[0]], collection_id)
            return dup[0], 0, dup[1]
        ws = self.workspace or settings.workspace_path
        opts = MediaOptions(**{"repo": self.repo, "frames_dir": ws / "media" / sha[:16], **self.media_defaults})
        src = await read_any(p, opts)
        src.meta.update(sha256=sha, original_path=str(p), file_name=p.name, size=p.stat().st_size,
                        imported_at=datetime.now().isoformat(timespec="seconds"))
        if url:
            src.url = url
            src.meta["downloaded_from"] = url
        doc_id, n = await self.ingest_source(src, f"file:{sha}", tags, created_by, collection_id)
        return doc_id, n, src.title

    async def _download_if_file(self, url: str, max_mb: int = 500) -> Path | None:
        """If a URL serves a file (PDF, video, image, Office...) rather than a web page, download it to
        <workspace>/downloads/web/ and return the path; None for HTML pages."""
        import httpx
        from urllib.parse import unquote, urlparse

        from .importer import SUPPORTED
        from .filenames import safe_name, unique_path
        suffix = Path(unquote(urlparse(url).path)).suffix.lower()
        headers = {"User-Agent": "dixie-flatline/0.1 (personal research tool)"}
        async with httpx.AsyncClient(timeout=60, follow_redirects=True, headers=headers) as c:
            try:
                head = await c.head(url)
                ctype = head.headers.get("content-type", "").lower() if head.status_code < 400 else ""
            except httpx.HTTPError:
                ctype = ""
            is_page = "html" in ctype or (not ctype and suffix in ("", ".html", ".htm", ".php", ".asp", ".aspx"))
            if is_page or (not ctype and suffix not in SUPPORTED) or ctype.startswith("text/plain"):
                return None
            folder = (self.workspace or settings.workspace_path) / "downloads" / "web"
            folder.mkdir(parents=True, exist_ok=True)
            name = safe_name(unquote(Path(urlparse(url).path).name) or "download")
            if not Path(name).suffix:
                ext = {"application/pdf": ".pdf", "video/mp4": ".mp4", "image/jpeg": ".jpg", "image/png": ".png",
                       "audio/mpeg": ".mp3"}.get(ctype.split(";")[0], "")
                name += ext
            target = unique_path(folder, name)
            got = 0
            async with c.stream("GET", url) as r:
                r.raise_for_status()
                if "html" in r.headers.get("content-type", "").lower():
                    return None
                with open(target, "wb") as f:
                    async for chunk in r.aiter_bytes(1 << 20):
                        got += len(chunk)
                        if got > max_mb * 1024 * 1024:
                            f.close()
                            target.unlink(missing_ok=True)
                            raise ValueError(f"{url}: larger than {max_mb} MB")
                        f.write(chunk)
        return target

    async def import_text(self, raw: str, created_by: str | None = "you",
                          progress: Callable[[str], Awaitable[None]] | None = None) -> tuple[int, list[str]]:
        """Import whatever was typed, pasted or dragged in: paths, folders, URLs, #tags.

        Returns (documents imported, error messages). Never raises for a bad target.
        """
        from .sources import missing_hint, parse_targets
        targets, tags = parse_targets(raw)
        ok, errors = 0, []
        for t in targets:
            try:
                if t.startswith(("http://", "https://")) or Path(t).is_file():
                    doc_id, _, title = await self.ingest_target(t, tags, created_by)
                    ok += 1
                    if progress:
                        await progress(f"imported '{title}' as doc {doc_id}")
                elif Path(t).is_dir():
                    from .importer import ImportOptions, import_drop
                    from .media import MediaOptions
                    results = await import_drop(
                        self.repo, self, t, self.workspace or settings.workspace_path,
                        ImportOptions(tags=tags, created_by=created_by or "you",
                                      media=MediaOptions(**{"repo": self.repo, **self.media_defaults})),
                        progress=progress)
                    ok += sum(r.status == "imported" for r in results)
                    errors += [f"{Path(r.path).name}: {r.message}" for r in results if r.status == "failed"]
                else:
                    errors.append(missing_hint(t))
            except Exception as exc:
                errors.append(f"{Path(t).name or t}: {type(exc).__name__}: {exc}")
        if not targets:
            errors.append("nothing to import: give a path, folder or URL")
        return ok, errors

    async def embed_one(self, text: str) -> list[float]:
        [vec] = await llm.embed(settings.dixie_embedding_model, [text])
        return vec

    async def rewrite(self, document_id: int, text: str) -> int:
        """Replace a document's content in place (same id, title and tags) as a single page, re-embedding it."""
        chunks = chunk_text(text)
        if not chunks:
            raise ValueError("new text is empty")
        embeddings = await llm.embed(settings.dixie_embedding_model, chunks)
        await self.repo.replace_chunks(document_id, chunks, embeddings)
        await self.repo.replace_pages(document_id, [("1", text.strip())])
        return len(chunks)

    async def ingest_path(self, path: str | Path,
                          progress: Callable[[str], Awaitable[None]] | None = None,
                          tags: list[str] | None = None) -> tuple[int, int]:
        """Ingest a file or directory. Returns (files, chunks)."""
        root = Path(path).expanduser().resolve()
        if not root.exists():
            raise FileNotFoundError(str(root))
        from .sources import load
        files = iter_files(root)
        total_chunks = 0
        for f in files:
            try:
                src = await load(str(f))
            except Exception as exc:  # unreadable or corrupt file: report and move on
                if progress:
                    await progress(f"{f.name}: skipped ({type(exc).__name__})")
                continue
            if src.kind == "text" and not root.is_file():
                src.title = str(f.relative_to(root)) if src.title == f.name else src.title
            _, n = await self.ingest_source(src, str(f), tags)
            total_chunks += n
            if progress:
                await progress(f"{src.title}: {n} chunks")
        return len(files), total_chunks

    _cfg: tuple[float, dict] | None = None

    async def config(self) -> dict:
        """Retrieval settings: the settings table (System → RAG in the web UI) over the .env defaults.
        Keys: rag_top_k, rag_candidates, rag_hybrid ("on"/"off"), rerank_model ("" or "off" = no reranker).
        Re-read every 10 s so a change applies to the next search without a restart."""
        import time
        if self._cfg and time.monotonic() - self._cfg[0] < 10:
            return self._cfg[1]
        cfg = {"top_k": settings.dixie_rag_top_k, "candidates": settings.dixie_rag_candidates,
               "hybrid": settings.dixie_rag_hybrid, "rerank_model": settings.dixie_rerank_model}
        try:
            async with self.repo.db.acquire() as c:
                rows = {r["key"]: r["value"] for r in await c.fetch(
                    "SELECT key, value FROM settings WHERE key = ANY($1)",
                    ["rag_top_k", "rag_candidates", "rag_hybrid", "rerank_model"])}
        except Exception:   # a profile without settings yet: the defaults
            rows = {}
        for key, name in (("rag_top_k", "top_k"), ("rag_candidates", "candidates")):
            if (v := rows.get(key)) and v.isdigit() and int(v) > 0:
                cfg[name] = int(v)
        if rows.get("rag_hybrid") in ("on", "off"):
            cfg["hybrid"] = rows["rag_hybrid"] == "on"
        if "rerank_model" in rows:
            cfg["rerank_model"] = "" if rows["rerank_model"] in ("", "off") else rows["rerank_model"]
        self._cfg = (time.monotonic(), cfg)
        return cfg

    async def search(self, query: str, top_k: int | None = None, tags: list[str] | None = None,
                     collections: list[int] | None = None, documents: list[int] | None = None) -> list[Chunk]:
        """Hybrid search: embedding hits and keyword (full-text) hits fused by reciprocal rank, then re-scored
        by the local reranker. collections=None uses the current scope (/use); [] searches everything.
        documents=None uses self.documents (normally none); [] lifts it.
        Chunk.score stays the cosine similarity; Chunk.relevance is the reranker's judgement when it ran."""
        cfg = await self.config()
        top_k = top_k or cfg["top_k"]
        [vec] = await llm.embed(settings.dixie_embedding_model, [query])
        scope = self.scope if collections is None else collections
        scope = scope or None
        docs = (self.documents if documents is None else documents) or None
        pool = max(top_k, cfg["candidates"])
        dense = await self.repo.search_chunks(vec, pool, tags, scope, docs)
        lists = [dense]
        if cfg["hybrid"] and query.strip():
            await self.ensure_lexemes()
            lists.append(await self.repo.keyword_chunks(query, vec, pool, tags, scope, documents=docs))
        fused = fuse(lists)[:pool]
        self.last_rerank_error = None
        if cfg["rerank_model"] and len(fused) > 1:
            from . import rerank
            rel = await rerank.score(cfg["rerank_model"], query, [c.content for c in fused])
            if rel is None:
                self.last_rerank_error = rerank.last_error
            else:
                for c, r in zip(fused, rel):
                    c.relevance = r
                fused.sort(key=lambda c: -(c.relevance or 0))
        return fused[:top_k]

    _lexeme_check: dict[int, float] = {}      # per database (pool): when the weights were last checked

    async def ensure_lexemes(self) -> None:
        """Keyword weights must exist before the first keyword search (built inline, a few seconds); after
        that they're refreshed in the background when the chunk count has drifted, checked every 10 min.
        (The first check always runs: time.monotonic() starts near 0 on a freshly booted machine.)"""
        import asyncio
        import time
        now, key = time.monotonic(), id(self.repo.db)
        last = RAG._lexeme_check.get(key)
        if last is not None and now - last < 600:
            return
        RAG._lexeme_check[key] = now
        async with self.repo.db.acquire() as c:
            built = await c.fetchval("SELECT 1 FROM chunk_lexeme_meta WHERE id=1")
        if not built:
            await self.repo.rebuild_lexemes()
        elif await self.repo.lexemes_stale():
            RAG._refresh = asyncio.ensure_future(self.repo.rebuild_lexemes())

    @staticmethod
    def split_tag_query(query: str) -> tuple[str, list[str]]:
        """'#osint #acme login portal' -> ('login portal', ['osint', 'acme'])."""
        words = query.split()
        tags = [w[1:] for w in words if w.startswith("#") and len(w) > 1]
        rest = " ".join(w for w in words if not (w.startswith("#") and len(w) > 1))
        return rest, tags

    @staticmethod
    def format_context(chunks: list[Chunk]) -> str:
        if not chunks:
            return ""
        parts = [f"[{i + 1}] (doc {c.document_id}: {c.document_title}, {c.where}, score {c.score:.2f}"
                 f"{f', relevance {c.relevance:.2f}' if c.relevance is not None else ''}"
                 f"{', tags ' + ' '.join(c.tags) if c.tags else ''})\n{c.content}"
                 for i, c in enumerate(chunks)]
        return "Context documents retrieved from the knowledge base:\n\n" + "\n\n---\n\n".join(parts)
