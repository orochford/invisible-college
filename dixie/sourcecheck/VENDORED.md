# Vendored: sourcecheck

Source: `sourcecheck_library.zip` (sha256 `8989216089a9648d2e0ef1f61e58e288e3b10a224d9f2dd22d8653a0bead79eb`),
package `app/sourcecheck`, pipeline 0.2.0, result schema 1. Spec and check reference are in
`docs/sourcecheck/`.

Changes from upstream, kept minimal so updates can be re-applied:

1. Imports renamed `app.sourcecheck` to `dixie.sourcecheck` (mechanical, every file).
2. `cli.py` `_host()`: the `app` host name now loads `dixie.sourcecheck_host.DixieHost` instead of
   `app/sourcecheck_host.py`.

Not vendored: the monolith and saas hosts, the MCP tools, the chat hook, the shadow runners
(`scripts/`), the alembic migrations, and `tests/sourcecheck/test_adapter_market.py` (it tests an
Aunoo shadow runner). Dixie's equivalents live in `dixie/sourcecheck_host.py`, which also creates
the tables, append-only trigger and default policies that the migration created upstream.

To update: replace the `.py` files here with the new `app/sourcecheck/*.py`, re-run the rename
(`sed -i 's/\bapp\.sourcecheck\b/dixie.sourcecheck/g'`), re-apply change 2, and run
`pytest tests/sourcecheck tests/test_sourcecheck_dixie.py`.
