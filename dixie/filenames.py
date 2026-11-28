"""File names for files saved into the workspace (downloads, uploads, imported copies)."""
from __future__ import annotations

import re
from pathlib import Path


def safe_name(name: str) -> str:
    """Keep only the file name, without path parts or control characters."""
    name = Path(name.replace("\\", "/")).name
    name = re.sub(r"[\x00-\x1f/]", "", name).strip(" .")
    return name[:180] or "upload"


def unique_path(folder: Path, name: str) -> Path:
    """folder/name, or folder/"name (1).ext", "name (2).ext" … when that file exists."""
    target = folder / name
    stem, suffix, n = target.stem, target.suffix, 1
    while target.exists():
        target = folder / f"{stem} ({n}){suffix}"
        n += 1
    return target
