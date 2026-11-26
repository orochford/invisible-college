"""Readers for the rest of a document drop: scanned PDFs, images, video, audio and Office files.

Each reader returns a sources.Source whose pages are what search, the reader and citations use:
  scanned PDF  -> one page per PDF page, OCR'd where the text layer is empty
  image        -> one page: the text in the image plus a description
  video/audio  -> one page per time window ("00:01:00-00:02:00"): transcript plus keyframe descriptions
  docx/pptx/xlsx -> parts, slides or sheets

Local by default where it is cheap (OCR with RapidOCR on the CPU, ffmpeg from imageio-ffmpeg);
hosted for what needs a big model (Whisper for speech, a vision model for images and keyframes).
"""
from __future__ import annotations

import asyncio
import base64
import hashlib
import io
import os
import re
import subprocess
import wave
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from pathlib import Path

from .sources import Page, Source, read_pdf

VIDEO = {".mp4", ".mov", ".m4v", ".avi", ".mkv", ".webm", ".wmv", ".mpg", ".mpeg", ".3gp", ".ts"}
AUDIO = {".mp3", ".wav", ".m4a", ".flac", ".ogg", ".oga", ".opus", ".aac", ".wma"}
IMAGE = {".jpg", ".jpeg", ".png", ".tif", ".tiff", ".gif", ".webp", ".bmp"}
OFFICE = {".docx", ".xlsx", ".pptx"}
LEGACY_OFFICE = {".doc", ".xls", ".ppt"}
MEDIA = VIDEO | AUDIO | IMAGE | OFFICE

ASR_MODEL = os.environ.get("DIXIE_ASR_MODEL", "openai/whisper-large-v3")
VISION_MODEL = "vision"          # model alias; seeded as Qwen3-VL on the HF router
OCR_MIN_CHARS = 40               # a PDF page with less text than this is treated as a scan
WHISPER_JUNK = {"thank you.", "thanks for watching!", "thank you for watching.", "you", ".", "bye.", "[music]"}

Progress = Callable[[str], Awaitable[None]] | None


@dataclass
class MediaOptions:
    ocr: str = "local"            # local | hosted | off
    vision: bool = True           # describe images and video keyframes with the vision model
    transcribe: bool = True       # speech to text for video and audio
    max_frames: int = 24          # keyframes per video
    frames_dir: Path | None = None  # where keyframes are kept (workspace/media/<hash>)
    repo: object | None = None    # for resolving the 'vision' alias


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            h.update(block)
    return h.hexdigest()


def ffmpeg() -> str:
    import imageio_ffmpeg
    return imageio_ffmpeg.get_ffmpeg_exe()


def fmt_time(seconds: float) -> str:
    s = int(seconds)
    return f"{s // 3600:02d}:{s % 3600 // 60:02d}:{s % 60:02d}"


async def _say(progress: Progress, msg: str) -> None:
    if progress:
        await progress(msg)


# ------------------------------------------------------------------ OCR
_ocr_engine = None


def ocr_image_bytes(data: bytes) -> str:
    """Local OCR (RapidOCR, CPU). Lines in reading order."""
    global _ocr_engine
    if _ocr_engine is None:
        from rapidocr_onnxruntime import RapidOCR
        _ocr_engine = RapidOCR()
    result, _ = _ocr_engine(data)
    if not result:
        return ""
    rows = sorted(result, key=lambda r: (round(r[0][0][1] / 12), r[0][0][0]))   # top-to-bottom, then left-to-right
    return "\n".join(r[1] for r in rows)


async def vision(opts: MediaOptions, prompt: str, images: list[bytes], max_tokens: int = 900) -> str:
    from . import llm
    model = await llm.resolve(opts.repo, VISION_MODEL) if opts.repo else llm.ModelRef("huggingface/Qwen/Qwen3-VL-30B-A3B-Instruct")
    content: list[dict] = [{"type": "text", "text": prompt}]
    for img in images:
        mime = "image/png" if img[:4] == b"\x89PNG" else "image/jpeg"
        content.append({"type": "image_url", "image_url": {"url": f"data:{mime};base64,{base64.b64encode(img).decode()}"}})
    text = await llm.complete(model, [{"role": "user", "content": content}], temperature=0.1, max_tokens=max_tokens,
                              usage_meta=("vision", None, None))
    return re.sub(r"^<think>[\s\S]*?</think>\s*", "", text.strip())


OCR_PROMPT = ("Transcribe all text in this scanned page exactly, in reading order, keeping line breaks. "
              "Mark redactions as [REDACTED] and illegible words as [illegible]. Output only the text.")
IMAGE_PROMPT = ("You are cataloguing an image from a document release for an archive.\n"
                "TEXT: transcribe every word visible in the image exactly (stamps, captions, labels, readouts, "
                "handwriting); write 'none' if there is none.\n"
                "DESCRIPTION: describe factually what the image shows: type (photo, scan, chart, map, diagram, screenshot), "
                "subjects, setting, notable details. No speculation about meaning.\n"
                "Answer in exactly that two-part format.")
FRAME_PROMPT = ("Frames from a video, in time order, labelled with timestamps. For each frame write one line "
                "'HH:MM:SS: <what is visible, including any on-screen text, numbers and instrument readouts "
                "transcribed exactly>'. Factual, no speculation.")


# ------------------------------------------------------------------ PDF
async def read_pdf_ocr(path: Path, opts: MediaOptions, progress: Progress = None) -> Source:
    """PDF with OCR for pages that have no usable text layer."""
    import pymupdf
    src = await asyncio.to_thread(read_pdf, path)
    if opts.ocr == "off":
        return src
    doc = pymupdf.open(path)
    ocr_pages: list[int] = []
    described: list[int] = []
    try:
        for i, page in enumerate(src.pages):
            if len(page.text.strip()) >= OCR_MIN_CHARS or i >= len(doc):
                continue
            png = doc[i].get_pixmap(dpi=200).tobytes("png")
            if opts.ocr == "hosted":
                text = await vision(opts, OCR_PROMPT, [await asyncio.to_thread(shrink_for_model, png, 2000)],
                                    max_tokens=3000)
            else:
                text = await asyncio.to_thread(ocr_image_bytes, png)
            if text.strip() and len(text.strip()) >= OCR_MIN_CHARS:
                page.text = text.strip()
                ocr_pages.append(i + 1)
            elif opts.vision:
                # no readable text even after OCR: a photo, sketch or diagram. Describe it instead.
                try:
                    desc = await vision(opts, IMAGE_PROMPT, [await asyncio.to_thread(shrink_for_model, png)])
                except Exception:
                    desc = ""
                if desc.strip():
                    page.text = ((text.strip() + "\n\n") if text.strip() else "") + "[page image]\n" + desc.strip()
                    described.append(i + 1)
            elif text.strip():
                page.text = text.strip()
                ocr_pages.append(i + 1)
            if len(ocr_pages) % 10 == 1:
                await _say(progress, f"{path.name}: OCR page {i + 1}/{len(src.pages)}")
    finally:
        doc.close()
    if ocr_pages:
        src.meta["ocr_pages"] = ocr_pages
        src.meta["ocr"] = opts.ocr
    if described:
        src.meta["described_pages"] = described      # image-only pages, described by the vision model
    return src


# ---------------------------------------------------------------- images
def image_metadata(path: Path) -> dict:
    from PIL import ExifTags, Image
    meta: dict = {}
    with Image.open(path) as im:
        meta.update(width=im.width, height=im.height, format=im.format)
        exif = im.getexif()
        tags = {ExifTags.TAGS.get(k, k): v for k, v in exif.items()}
        ifd = exif.get_ifd(0x8769) if hasattr(exif, "get_ifd") else {}
        tags.update({ExifTags.TAGS.get(k, k): v for k, v in ifd.items()})
        for k in ("DateTimeOriginal", "DateTime", "Make", "Model", "Software", "Artist", "ImageDescription"):
            if tags.get(k):
                meta[k] = str(tags[k]).strip("\x00 ")
        gps = exif.get_ifd(0x8825) if hasattr(exif, "get_ifd") else {}
        if gps and 2 in gps and 4 in gps:
            def deg(v):
                return float(v[0]) + float(v[1]) / 60 + float(v[2]) / 3600
            try:
                lat = deg(gps[2]) * (-1 if gps.get(1) == "S" else 1)
                lon = deg(gps[4]) * (-1 if gps.get(3) == "W" else 1)
                meta["gps"] = f"{lat:.6f},{lon:.6f}"
            except (TypeError, ValueError, ZeroDivisionError):
                pass
    return meta


def shrink_for_model(data: bytes, max_side: int = 1800) -> bytes:
    """JPEG no larger than max_side px, so hosted vision models accept it (they reject multi-MB uploads)."""
    from PIL import Image
    with Image.open(io.BytesIO(data)) as im:
        im = im.convert("RGB")
        im.thumbnail((max_side, max_side))
        buf = io.BytesIO()
        im.save(buf, "JPEG", quality=88)
        return buf.getvalue()


def _image_bytes_for_model(path: Path, max_side: int = 1600) -> bytes:
    from PIL import Image
    with Image.open(path) as im:
        im.seek(0)
        im = im.convert("RGB")
        im.thumbnail((max_side, max_side))
        buf = io.BytesIO()
        im.save(buf, "JPEG", quality=88)
        return buf.getvalue()


async def read_image(path: Path, opts: MediaOptions, progress: Progress = None) -> Source:
    meta = await asyncio.to_thread(image_metadata, path)
    data = await asyncio.to_thread(_image_bytes_for_model, path)
    parts, method = [], []
    if opts.vision:
        try:
            parts.append(await vision(opts, IMAGE_PROMPT, [data]))
            method.append("vision")
        except Exception as exc:
            parts.append(f"(vision model failed: {type(exc).__name__})")
    if not method and opts.ocr != "off":
        text = await asyncio.to_thread(ocr_image_bytes, data)
        parts.append("TEXT (OCR):\n" + (text or "none"))
        method.append("ocr")
    facts = ", ".join(f"{k} {v}" for k, v in meta.items())
    body = f"[image {path.name}: {facts}]\n\n" + "\n\n".join(parts)
    published = meta.get("DateTimeOriginal") or meta.get("DateTime")
    return Source(title=path.stem.replace("_", " "), kind="image", pages=[Page("image", body.strip())],
                  author=meta.get("Artist"), published=published[:10].replace(":", "-") if published else None,
                  path=str(path), meta={"media": meta, "method": method})


# ----------------------------------------------------------- video/audio
def probe(path: Path) -> dict:
    """Duration, streams and container tags from ffmpeg's banner (no ffprobe needed)."""
    r = subprocess.run([ffmpeg(), "-hide_banner", "-i", str(path)], capture_output=True, text=True)
    err = r.stderr
    info: dict = {}
    m = re.search(r"Duration: (\d+):(\d+):(\d+(?:\.\d+)?)", err)
    if m:
        info["duration"] = int(m.group(1)) * 3600 + int(m.group(2)) * 60 + float(m.group(3))
    v = re.search(r"Stream #\S+: Video: (\w+)[^\n]*?(\d{2,5})x(\d{2,5})", err)
    if v:
        info.update(video_codec=v.group(1), width=int(v.group(2)), height=int(v.group(3)))
    fps = re.search(r"([\d.]+) fps", err)
    if fps:
        info["fps"] = float(fps.group(1))
    a = re.search(r"Stream #\S+: Audio: (\w+)", err)
    if a:
        info["audio_codec"] = a.group(1)
    for tag in ("creation_time", "title", "encoder", "comment", "artist", "date", "location", "com.apple.quicktime.location.ISO6709"):
        t = re.search(rf"^\s+{re.escape(tag)}\s*:\s*(.+)$", err, re.M | re.I)
        if t:
            info[tag.split(".")[-1].lower()] = t.group(1).strip()
    return info


def pcm16k(path: Path) -> bytes:
    r = subprocess.run([ffmpeg(), "-loglevel", "error", "-i", str(path), "-vn", "-ac", "1", "-ar", "16000",
                        "-f", "s16le", "-"], capture_output=True)
    return r.stdout


def _wav(pcm: bytes) -> bytes:
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(16000)
        w.writeframes(pcm)
    return buf.getvalue()


def _rms(pcm: bytes) -> float:
    import numpy as np
    a = np.frombuffer(pcm, dtype=np.int16).astype(np.float32)
    return float(np.sqrt(np.mean(a * a))) if a.size else 0.0


LOCAL_ASR = "faster-whisper/"      # DIXIE_ASR_MODEL=faster-whisper/<size>: transcribe on this machine
_whisper: dict = {}


def transcribe_local(pcm: bytes, size: str) -> list[tuple[float, str]]:
    """Whisper on this machine (faster-whisper, int8 on CPU), with its voice detection so silence isn't
    transcribed into "Thank you." Returns [(start_seconds, text)] per spoken segment."""
    import numpy as np
    from faster_whisper import WhisperModel
    if size not in _whisper:
        _whisper[size] = WhisperModel(size, device="cpu", compute_type="int8",
                                      download_root=str(Path.home() / ".cache" / "dixie" / "whisper"))
    audio = np.frombuffer(pcm, dtype=np.int16).astype(np.float32) / 32768.0
    segments, _info = _whisper[size].transcribe(audio, vad_filter=True, beam_size=5)
    out = []
    for seg in segments:
        text = seg.text.strip()
        if text and text.lower() not in WHISPER_JUNK:
            out.append((float(seg.start), text))
    return out


def asr_label() -> str:
    return ASR_MODEL.replace(LOCAL_ASR, "local Whisper ") if ASR_MODEL.startswith(LOCAL_ASR) else f"{ASR_MODEL} (HF)"


async def transcribe_pcm(pcm: bytes, window: int = 30, progress: Progress = None, name: str = "") -> list[tuple[float, str]]:
    """Whisper on the HF router, 30 s at a time, skipping silence; or on this machine when DIXIE_ASR_MODEL is
    faster-whisper/<size>. Returns [(start_seconds, text)]."""
    if ASR_MODEL.startswith(LOCAL_ASR):
        if _rms(pcm) < 60:
            return []
        await _say(progress, f"{name}: transcribing on this machine ({asr_label()})")
        return await asyncio.to_thread(transcribe_local, pcm, ASR_MODEL[len(LOCAL_ASR):] or "small")
    import httpx
    token = os.environ.get("HF_TOKEN") or os.environ.get("HUGGINGFACE_API_KEY")
    if not token:
        raise RuntimeError("HF_TOKEN is needed for transcription")
    step = window * 16000 * 2
    out: list[tuple[float, str]] = []
    n = (len(pcm) + step - 1) // step
    sem = asyncio.Semaphore(3)

    async def one(client, i: int):
        chunk = pcm[i * step:(i + 1) * step]
        if _rms(chunk) < 60:            # near-silence: Whisper would invent "Thank you."
            return None
        async with sem:
            for attempt in range(3):
                r = await client.post(f"https://router.huggingface.co/hf-inference/models/{ASR_MODEL}",
                                      headers={"Authorization": f"Bearer {token}", "Content-Type": "audio/wav"},
                                      content=_wav(chunk))
                if r.status_code == 200:
                    text = (r.json().get("text") or "").strip()
                    return (i * window, text) if text and text.lower() not in WHISPER_JUNK else None
                if r.status_code in (429, 500, 502, 503, 504):
                    await asyncio.sleep(3 * (attempt + 1))
                    continue
                raise RuntimeError(f"Whisper HTTP {r.status_code}: {r.text[:200]}")
        return None

    async with httpx.AsyncClient(timeout=180) as client:
        for start in range(0, n, 12):
            batch = await asyncio.gather(*(one(client, i) for i in range(start, min(n, start + 12))))
            out += [b for b in batch if b]
            if n > 12:
                await _say(progress, f"{name}: transcribed {min(n, start + 12) * window // 60} of {n * window // 60} min")
    return out


def extract_frames(path: Path, duration: float, max_frames: int, out_dir: Path) -> list[tuple[float, Path]]:
    out_dir.mkdir(parents=True, exist_ok=True)
    every = max(duration / max(max_frames, 1), 2.0)
    times = [min(duration - 0.1, every * (i + 0.5)) for i in range(max(1, int(duration // every)))][:max_frames]
    frames = []
    for t in times:
        f = out_dir / f"frame_{int(t):06d}.jpg"
        if not f.exists():
            subprocess.run([ffmpeg(), "-loglevel", "error", "-y", "-ss", f"{t:.2f}", "-i", str(path), "-frames:v", "1",
                            "-vf", "scale='min(960,iw)':-2", "-q:v", "4", str(f)], capture_output=True)
        if f.exists() and f.stat().st_size:
            frames.append((t, f))
    return frames


async def describe_frames(frames: list[tuple[float, Path]], opts: MediaOptions, progress: Progress = None,
                          name: str = "") -> list[tuple[float, str]]:
    """Vision descriptions, four frames per call, parsed back to timestamps."""
    out: list[tuple[float, str]] = []
    for i in range(0, len(frames), 4):
        group = frames[i:i + 4]
        labels = ", ".join(fmt_time(t) for t, _ in group)
        try:
            text = await vision(opts, FRAME_PROMPT + f"\nTimestamps: {labels}", [f.read_bytes() for _, f in group],
                                max_tokens=250 * len(group))
        except Exception as exc:
            out.append((group[0][0], f"(vision failed: {type(exc).__name__})"))
            continue
        lines = [ln.strip() for ln in text.splitlines() if ln.strip()]
        for t, _ in group:
            stamp = fmt_time(t)
            hit = next((ln for ln in lines if stamp in ln), None)
            out.append((t, re.sub(rf"^\W*{re.escape(stamp)}\W*", "", hit) if hit else ""))
        if not any(desc for _, desc in out[-len(group):]) and lines:   # model ignored the format: keep its text
            out[-len(group)] = (group[0][0], " ".join(lines))
        await _say(progress, f"{name}: described frames {i + len(group)}/{len(frames)}")
    return [(t, d) for t, d in out if d]


async def read_av(path: Path, opts: MediaOptions, progress: Progress = None) -> Source:
    info = await asyncio.to_thread(probe, path)
    duration = float(info.get("duration") or 0)
    is_video = "video_codec" in info and path.suffix.lower() not in AUDIO
    speech: list[tuple[float, str]] = []
    visuals: list[tuple[float, str]] = []
    notes = []
    if opts.transcribe and info.get("audio_codec"):
        await _say(progress, f"{path.name}: transcribing {fmt_time(duration)}")
        try:
            speech = await transcribe_pcm(await asyncio.to_thread(pcm16k, path), progress=progress, name=path.name)
        except Exception as exc:
            notes.append(f"transcription failed: {type(exc).__name__}: {exc}")
    elif not info.get("audio_codec"):
        notes.append("no audio track")
    frames: list[tuple[float, Path]] = []
    if is_video and duration:
        out_dir = opts.frames_dir or (path.parent / f".{path.stem}_frames")
        frames = await asyncio.to_thread(extract_frames, path, duration, opts.max_frames, out_dir)
        if opts.vision and frames:
            await _say(progress, f"{path.name}: describing {len(frames)} keyframes")
            visuals = await describe_frames(frames, opts, progress, path.name)
    window = 60 if duration <= 1800 else 300
    pages = []
    for start in range(0, max(int(duration), 1), window):
        end = start + window
        said = [t for s, t in speech if start <= s < end]
        seen = [f"{fmt_time(s)} {d}" for s, d in visuals if start <= s < end]
        if not said and not seen:
            continue
        body = ""
        if said:
            body += "TRANSCRIPT:\n" + " ".join(said)
        if seen:
            body += ("\n\n" if body else "") + "VISUAL:\n" + "\n".join(seen)
        pages.append(Page(f"{fmt_time(start)}-{fmt_time(min(end, duration))}", body))
    facts = ", ".join(f"{k} {v}" for k, v in info.items() if k != "duration")
    header = f"[{'video' if is_video else 'audio'} {path.name}: {fmt_time(duration)}, {facts}]" + \
             (f"\n({'; '.join(notes)})" if notes else "")
    if pages:
        pages[0].text = header + "\n\n" + pages[0].text
    else:
        pages = [Page("00:00:00", header + "\n\n(no speech or described frames)")]
    published = (info.get("creation_time") or info.get("date") or "")[:10] or None
    return Source(title=info.get("title") or path.stem.replace("_", " "), kind="video" if is_video else "audio",
                  pages=pages, author=info.get("artist"), published=published, path=str(path),
                  meta={"media": info, "frames": [str(f) for _, f in frames], "speech_segments": len(speech),
                        "notes": notes})


# ---------------------------------------------------------------- office
def read_docx(path: Path) -> Source:
    import docx
    d = docx.Document(str(path))
    blocks: list[str] = []
    for p in d.paragraphs:
        t = p.text.strip()
        if t:
            blocks.append(("## " + t) if p.style is not None and p.style.name.lower().startswith("heading") else t)
    for table in d.tables:
        rows = [" | ".join(c.text.strip() for c in row.cells) for row in table.rows]
        blocks.append("\n".join(rows))
    pages, cur = [], ""
    for b in blocks:
        if len(cur) + len(b) > 4000 and cur:
            pages.append(cur)
            cur = ""
        cur += b + "\n\n"
    if cur.strip():
        pages.append(cur)
    cp = d.core_properties
    return Source(title=(cp.title or path.stem).strip(), kind="docx",
                  pages=[Page(f"part {i + 1}", t.strip()) for i, t in enumerate(pages)] or [Page("1", "")],
                  author=cp.author or None, published=cp.created.date().isoformat() if cp.created else None,
                  path=str(path), meta={"office": {"last_modified_by": cp.last_modified_by,
                                                   "modified": str(cp.modified or "")}})


def read_pptx(path: Path) -> Source:
    import pptx
    prs = pptx.Presentation(str(path))
    pages = []
    for i, slide in enumerate(prs.slides, 1):
        texts = [sh.text_frame.text.strip() for sh in slide.shapes if sh.has_text_frame and sh.text_frame.text.strip()]
        if slide.has_notes_slide and slide.notes_slide.notes_text_frame.text.strip():
            texts.append("NOTES: " + slide.notes_slide.notes_text_frame.text.strip())
        pages.append(Page(f"slide {i}", "\n".join(texts)))
    cp = prs.core_properties
    return Source(title=(cp.title or path.stem).strip(), kind="pptx", pages=pages or [Page("1", "")],
                  author=cp.author or None, published=cp.created.date().isoformat() if cp.created else None,
                  path=str(path))


def read_xlsx(path: Path, max_rows: int = 2000) -> Source:
    import openpyxl
    wb = openpyxl.load_workbook(str(path), read_only=True, data_only=True)
    pages = []
    for ws in wb.worksheets:
        rows = []
        for r in ws.iter_rows(values_only=True):
            if any(v is not None for v in r):
                rows.append("\t".join("" if v is None else str(v) for v in r))
            if len(rows) >= max_rows:
                rows.append(f"[… truncated at {max_rows} rows]")
                break
        pages.append(Page(f"sheet {ws.title}", "\n".join(rows)))
    props = wb.properties
    return Source(title=(props.title or path.stem).strip(), kind="xlsx", pages=pages or [Page("1", "")],
                  author=props.creator or None, path=str(path))


# ------------------------------------------------------------------ entry
def is_media(path: Path) -> bool:
    return path.suffix.lower() in MEDIA


async def read_any(path: Path, opts: MediaOptions, progress: Progress = None) -> Source:
    """Read any supported file; PDFs get OCR for scanned pages."""
    from .sources import read_path
    suffix = path.suffix.lower()
    if suffix in LEGACY_OFFICE:
        raise ValueError(f"{suffix} (old Office format) is not supported: save it as {suffix}x first")
    if suffix == ".pdf":
        return await read_pdf_ocr(path, opts, progress)
    if suffix in IMAGE:
        return await read_image(path, opts, progress)
    if suffix in VIDEO | AUDIO:
        return await read_av(path, opts, progress)
    if suffix == ".docx":
        return await asyncio.to_thread(read_docx, path)
    if suffix == ".pptx":
        return await asyncio.to_thread(read_pptx, path)
    if suffix == ".xlsx":
        return await asyncio.to_thread(read_xlsx, path)
    return await asyncio.to_thread(read_path, path)
