"""Integration templates and installation: an external HTTP API = base URL + auth + key name + markdown docs."""
from __future__ import annotations

import tomllib
from pathlib import Path

from .models import Integration

SHIPPED = Path(__file__).resolve().parent.parent / "integrations"
USER = Path.home() / ".config" / "dixie" / "integrations"


def list_templates() -> dict[str, Path]:
    out: dict[str, Path] = {}
    for root in (SHIPPED, USER):          # user templates override shipped ones
        if root.is_dir():
            for f in sorted(root.glob("*.toml")):
                out[f.stem] = f
    return out


def load_template(name: str) -> tuple[Integration, Path | None]:
    path = list_templates().get(name)
    if path is None:
        raise KeyError(f"no integration template '{name}' (looked in {SHIPPED} and {USER})")
    data = tomllib.loads(path.read_text())
    docs = data.pop("docs", None)
    return Integration(**data), (path.parent / docs) if docs else None


def docs_tags(name: str) -> list[str]:
    return ["integration", f"integration-{name.lower()}"]


async def install(repo, rag, integration: Integration, docs: str | Path | None = None) -> Integration:
    """Register an integration; docs may be a markdown file path, a URL or literal markdown."""
    if docs:
        text, source = None, f"integration://{integration.name}"
        d = str(docs)
        if d.startswith(("http://", "https://")):
            import httpx

            async with httpx.AsyncClient(timeout=30, follow_redirects=True) as client:
                text = (await client.get(d)).text
        elif Path(d).expanduser().is_file():
            text = Path(d).expanduser().read_text(encoding="utf-8", errors="replace")
        else:
            text = d
        doc_id, _ = await rag.ingest_text_id(f"API docs: {integration.name}", source, text,
                                             docs_tags(integration.name), "operator")
        integration.docs_document_id = doc_id
    await repo.save_integration(integration)
    return integration
