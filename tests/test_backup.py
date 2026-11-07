"""Graph backups: rotation and restore."""
from dixie import backup as bk
from tests.test_analysis import _setup


async def test_backup_rotate_and_restore(dsn, monkeypatch, tmp_path):
    from dixie.graph import GraphStore
    db, repo, rag, ctx = await _setup(dsn, monkeypatch, tmp_path)
    try:
        g = GraphStore(db)
        doc, _ = await rag.ingest_text_id("memo", "memo://a", "Neil Armstrong flew Apollo 11.")
        neil, _ = await g.upsert("Neil Armstrong", "person", ["Armstrong"])
        apollo, _ = await g.upsert("Apollo 11", "program")
        r, _ = await g.link(neil.id, "member_of", apollo.id)
        await g.add_evidence(relation_id=r, document_id=doc, page_idx=0, quote="Neil Armstrong flew Apollo 11")
        async with db.acquire() as c:
            await c.execute("UPDATE entities SET attrs='{\"dropped_aliases\": [\"he\"]}' WHERE id=$1", neil.id)

        first = await bk.scheduled_backup(repo, tmp_path, keep=2)
        assert first["rows"] >= 3
        # rotation: keep the newest 2 scheduled backups, never touch other files
        other = tmp_path / "graph" / "backup-before-fix-x.json.gz"
        other.write_bytes(b"")
        for i, name in enumerate(["graph-20000101-000000.json.gz", "graph-20000102-000000.json.gz"]):
            (bk.backup_dir(tmp_path) / name).write_bytes(b"")
        r2 = await bk.scheduled_backup(repo, tmp_path, keep=2)
        assert len(bk.list_backups(tmp_path)) == 2 and len(r2["removed"]) == 2 and other.exists()

        # break the graph, then restore
        await g.upsert("Junk", "concept")
        async with db.acquire() as c:
            await c.execute("DELETE FROM entities WHERE id=$1", apollo.id)
        from pathlib import Path
        res = await bk.restore_graph(repo, tmp_path, Path(first["path"]))
        assert sum(res["restored"].values()) == first["rows"] and res["restored"]["relations"] == 1
        async with db.acquire() as c:
            names = {r["name"] for r in await c.fetch("SELECT name FROM entities")}
            attrs = await c.fetchval("SELECT attrs->'dropped_aliases'->>0 FROM entities WHERE id=$1", neil.id)
            ev = await c.fetchval("SELECT quote FROM evidence WHERE relation_id IS NOT NULL")
        assert names == {"Neil Armstrong", "Apollo 11"} and attrs == "he" and ev.startswith("Neil")
        # ids continue after the restored ones
        new, _ = await g.upsert("Buzz Aldrin", "person")
        assert new.id > max(neil.id, apollo.id)
        assert Path(res["safety_backup"]).exists()
    finally:
        await db.close()
