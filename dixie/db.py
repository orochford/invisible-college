from __future__ import annotations

import asyncpg
from pgvector.asyncpg import register_vector

from .config import settings

# The schema lives in migrations/ (0001_baseline.sql holds what this file used to define).


class Database:
    def __init__(self, dsn: str | None = None) -> None:
        self.dsn = dsn or settings.database_url
        self.pool: asyncpg.Pool | None = None

    async def connect(self) -> None:
        # Create the schema on a plain connection first so that every pooled
        # connection can register the vector codec in its init hook.
        conn = await asyncpg.connect(self.dsn)
        try:
            await self._reconcile_embedding_dim(conn)
            await self._ensure_schema(conn)
        finally:
            await conn.close()
        # force_custom_plan: after 5 runs of a prepared query Postgres may switch to a generic plan, which for the
        # vector search is an exact scan (slow, and different neighbours from the HNSW index): always plan with values
        self.pool = await asyncpg.create_pool(self.dsn, min_size=1, max_size=10, init=register_vector,
                                              server_settings={"plan_cache_mode": "force_custom_plan"})

    @staticmethod
    async def _ensure_schema(conn: asyncpg.Connection) -> None:
        """Apply pending migrations (migrations/NNNN_*.sql, see dixie/migrate.py). Up to date = one cheap query."""
        from . import migrate
        await migrate.apply(conn, settings.dixie_embedding_dim)

    @staticmethod
    async def _reconcile_embedding_dim(conn: asyncpg.Connection) -> None:
        """Refuse to start when DIXIE_EMBEDDING_DIM differs from the stored vector columns.

        Changing the embedding dimension changes the schema, so it is a migration (drop or alter the vector
        columns, then re-embed), not something done silently at startup.
        """
        want = settings.dixie_embedding_dim
        for table in ("chunks", "annotations"):
            current = await conn.fetchval(
                f"SELECT atttypmod FROM pg_attribute WHERE attrelid = to_regclass('{table}') AND attname = 'embedding'"
            )
            if current is None or current == want:
                continue
            rows = await conn.fetchval(f"SELECT count(*) FROM {table} WHERE embedding IS NOT NULL")
            raise RuntimeError(
                f"{table}.embedding is vector({current}) but DIXIE_EMBEDDING_DIM={want} ({rows} stored vectors). "
                f"Set DIXIE_EMBEDDING_DIM={current}, or add a migration that changes the column and re-embed."
            )

    async def close(self) -> None:
        if self.pool:
            await self.pool.close()
            self.pool = None

    def acquire(self):
        assert self.pool is not None, "Database.connect() has not been called"
        return self.pool.acquire()
