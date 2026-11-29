# Auto-update and backups (design only)

Neither is built yet. This is the plan, sized for unsigned test builds now and signed releases later.

## Updates

**Source of truth.** Updates come from a JSON feed, `latest.json`, published with each GitHub release of
`orochford/dixie` (or a static URL Oliver controls). It lists the version, the release notes link, and the
installer URL, size and sha256 for each platform. The feed is signed with an Ed25519 key whose public half is
compiled into the tray. Code signing doesn't replace this: it protects the feed even while builds are unsigned.

**Check.** The tray checks once a day, and on "Check for updates", with `If-None-Match`. Nothing is sent
except the request; there is no telemetry. A newer version shows a menu item, "Update to X.Y". The tray never
updates silently.

**Apply.**
1. The tray downloads the installer into `cache/updates/` and checks the size, sha256 and feed signature.
2. It runs `dixie stop`.
3. It hands over to the platform's installer:
   - **Windows.** Run the new Inno Setup installer with `/SILENT /CURRENTUSER`. Its `PrepareToInstall`
     already stops the server, and Restart Manager closes the tray. The installer restarts the tray at the
     end (`[Run]` without `skipifsilent` for updates).
   - **macOS.** Mount the dmg, check the new bundle's code signature once builds are signed, and replace the
     .app atomically: copy it next to the old one as `Invisible College.app.new`, then rename both. Relaunch
     with `open`. For translocated or read-only installs (the app run straight from the dmg), only open the
     download page.

**Database migrations** run on the next `serve`, as they do now. Before an update applies migrations, `serve`
takes a pre-migration backup (below), so a failed release can be rolled back. A new Postgres major version
(16 to 17) needs `pg_upgrade`, which we don't ship. Plan instead to dump with the old binaries and restore
with the new, once, inside the installer.

**Later.** Once builds are signed, enforce signature checks: Authenticode on Windows, and Developer ID plus
notarization on macOS. Sparkle (macOS) or WinSparkle are options, but both add native code to the tray, and
the steps above are a few hundred lines of Go.

## Backups

**What.**
- The Postgres cluster, as one `pg_dump -Fc` per research-area database. The bundled `pgsql/bin` includes
  `pg_dump` and `pg_restore`.
- `config/` without the caches. It holds `.env` with the keys, so the backup file is created with mode 600.
- `workspace/`, which is the library's original files. These can be large, so the dump and the files are
  separate items.

**When.**
- Daily while the app runs. This is already a scheduled job kind (`backup.graph`), which can be extended or
  joined by `backup.full`.
- Before every migration.
- On demand from the tray ("Back up now") and the System page.

**Where.** `Backups/` under the data folder by default, with a choice of folder in the System page (an
external disk, or a cloud-synced folder). Keep 7 daily, 4 weekly and every pre-migration backup for 30 days.
Write to `*.part`, then rename, so a half-written backup is never mistaken for a good one.

**Restore.** `dixie backup --restore` already exists and is ported. The packaged app adds a "Restore from
backup…" page:
1. It stops the jobs.
2. It restores into a new database and swaps the names.
3. It re-runs the migrations.
4. It runs `paths backfill`, so the library-relative file paths resolve on the new machine.

That last step is what makes moving to a new computer work: restore the dump, copy `workspace/`, done.

**Check.** After each backup, `pg_restore --list` reads the dump back. The System page shows the last good
backup's time, and the tray turns amber after 7 days without one.
