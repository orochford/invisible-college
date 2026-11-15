from __future__ import annotations

from pathlib import Path

from dotenv import load_dotenv
from pydantic_settings import BaseSettings, SettingsConfigDict

# ~/.config/dixie/.env, then the checkout's own .env (so launching from any directory works),
# then ./.env in the current directory if that is somewhere else.
_PROJECT_ENV = Path(__file__).resolve().parent.parent / ".env"
ENV_FILES = tuple(dict.fromkeys((Path.home() / ".config" / "dixie" / ".env", _PROJECT_ENV, Path(".env").resolve())))

# LiteLLM and huggingface_hub read provider keys straight from os.environ, so the
# .env files must be exported, not just parsed into Settings. Later files win.
for _f in ENV_FILES:
    if _f.is_file():
        load_dotenv(_f, override=True)

from . import secrets as _secrets  # noqa: E402  (keys added via /key; .env still wins)

_secrets.load_into_env()


class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_file=ENV_FILES, env_file_encoding="utf-8", extra="ignore")

    database_url: str = "postgresql://dixie:dixie@127.0.0.1:5433/dixie"
    dixie_default_model: str = "huggingface/zai-org/GLM-5.3"
    dixie_embedding_model: str = "huggingface/BAAI/bge-m3"
    dixie_embedding_dim: int = 1024
    dixie_rag_top_k: int = 5
    dixie_rag_hybrid: bool = True        # add keyword (full-text) hits to the embedding hits
    dixie_rag_candidates: int = 20       # fused candidates handed to the reranker
    # Local cross-encoder (fastembed/ONNX, CPU) that re-scores candidates against the query; "" = off.
    # Others: Xenova/ms-marco-MiniLM-L-6-v2 (2x faster), BAAI/bge-reranker-v2-m3-int8 (multilingual, ~6 GB RAM).
    dixie_rerank_model: str = "Xenova/ms-marco-MiniLM-L-12-v2"
    # Chat falls back to this alias (local llama.cpp, see docker-compose 'offline') when the hosted model is
    # unreachable or out of credits, answering once from a few passages and saying so. "" = no fallback.
    dixie_fallback_model: str = "offline"
    dixie_fallback_passages: int = 4
    dixie_fallback_max_tokens: int = 500
    dixie_chunk_size: int = 1200
    dixie_chunk_overlap: int = 150
    hf_token: str | None = None
    dixie_workspace: str = "~/dixie-workspace"   # root for agent file, shell and python tools
    dixie_max_tool_steps: int = 30
    dixie_tool_approval: str = "ask"     # ask | auto

    @property
    def workspace_path(self) -> Path:
        p = Path(self.dixie_workspace).expanduser().resolve()
        p.mkdir(parents=True, exist_ok=True)
        return p


settings = Settings()
