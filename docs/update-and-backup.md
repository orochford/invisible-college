# Auto-update and backups

Both are built: `internal/update` with `dixie update` and the tray's menu, and `internal/backup` with
`dixie backups` and **System > Backups**. Builds are unsigned while we test. The update feed is signed anyway,
so an update can't be swapped in transit even now.

## Updates

**Feed.** `latest.json` is a signed envelope:

```json
{ "payload": "<JSON text>", "key_id": "release-2026-12", "signature": "<base64 Ed25519 signature of the payload's bytes>" }
```

The payload holds `product` (`invisible-college`), `version`, `released`, `notes_url`, `page_url`, and per
platform (`windows-amd64`, `darwin-arm64`, `darwin-amd64`) the installer's `url`, `size` and `sha256`. A feed
is accepted only if a key compiled into `internal/update/keys.go` signed it. The signature covers the exact
payload bytes, so no canonical JSON is needed.

**Where.** The feed URL is configurable:
1. `DIXIE_UPDATE_FEED`;
2. otherwise `"feed"` in `config/update.json` (`"off"` turns the check off);
3. otherwise `https://github.com/orochford/invisible-college/releases/latest/download/latest.json`.

Each published release carries `latest.json`, so that URL always serves the newest release's feed. Feeds and
downloads must be https. Plain http is allowed only on this machine, for tests.

**Check.** The tray runs `dixie update check --json` two minutes after it starts and then every 24 hours. It
also runs it on **Check for updates**. The request carries the stored ETag (`If-None-Match`) and nothing else:
no telemetry. The feed and its ETag are kept in `cache/updates/feed.json`. A newer version shows the menu item
**Update to X**. The tray never updates on its own.

**Apply** (only after that click):
1. `dixie update download --json` fetches the installer into `cache/updates/` (written as `.part`, then
   renamed). It never reads more than the feed's size, and it checks the size and sha256 from the signed feed.
2. The tray stops the server (`dixie stop`), starts `dixie update install FILE --wait-pid <tray>` detached, and
   quits.
3. Then, per platform:
   - **Windows.** The Inno Setup installer runs with `/SILENT /SUPPRESSMSGBOXES /NORESTART /CURRENTUSER
     /UPDATE=1`. Its `PrepareToInstall` runs `dixie stop`, and Restart Manager closes anything still running.
     `/UPDATE=1` makes its `[Run]` start the tray again at the end. A normal silent install doesn't start it.
   - **macOS.** It mounts the dmg read-only and checks the new bundle's seal with `codesign --verify`. For now
     that is an ad-hoc seal; a Developer ID check comes with signing. Then it swaps the bundle:
     - `ditto` copies the new app to `Invisible College.app.new` beside the old one;
     - the old one is renamed `.old`, the new one takes its place, and `.old` is removed;
     - if the second rename fails, the old app is put back.

     Then the quarantine attribute is cleared and the app is relaunched with `open`.
   - **Copies that can't replace themselves**: translocated, run from the dmg, or in a read-only folder. The
     check reports `self_update: false`, and the click opens the release's `page_url` instead.

**Database migrations** run on the next `serve`, as before. Before migrations change a database that already
has some applied, `serve` and `migrate` take a pre-migration backup of that database. A failed backup is
logged and the migration goes ahead, because the app must still start. A Postgres major upgrade (16 to 17)
still needs a dump and restore inside the installer. That isn't built yet: restoring a backup into the new
version does the same job.

### Releases

A release is a tag `vX.Y.Z` on go-port. Releases are signed on Oliver's machine; there is no signing key in
GitHub.

1. **Tag.** `git tag v0.2.0 && git push origin v0.2.0`. The Package workflow (`package.yml`) builds version
   `0.2.0` (`packaging/version.sh`): dixie's `main.version`, which the tray shows and compares, Info.plist's
   `CFBundleShortVersionString` and `CFBundleVersion`, and the Windows installer's `AppVersion`. Dispatch and
   branch builds stay `0.1.0-dev.N` (`+sha` in dixie's version).
2. **Draft.** After the Windows and macOS jobs pass (installers built and smoke-tested), the `release` job
   (`contents: write`, tags only) makes a **draft** release with:
   - `InvisibleCollection-Setup-windows-amd64.exe`, `InvisibleCollection-macos-arm64.dmg`,
     `InvisibleCollection-macos-amd64.dmg`: stable names without the version, so
     `releases/latest/download/<name>` (the README's links) always gives the newest release;
   - `SHA256SUMS.txt`;
   - notes: the commit subjects since the previous `v*` tag, and the install notes from
     `packaging/READ-ME-FIRST.txt`.

   A re-run refreshes the draft's assets; it refuses to touch a published release. If a macOS arm64 job is
   cancelled with no steps run (the runner never started), `gh run rerun --failed RUN_ID`.
3. **Publish.** Check the draft, then on the machine with the key:

   ```sh
   packaging/publish-release.sh v0.2.0
   ```

   It downloads the draft's installers and checks them against `SHA256SUMS.txt`, signs `latest.json` with
   `dixie update sign --key ~/.config/dixie/release-keys/release-2026-12.key` (assets at
   `releases/download/v0.2.0/<stable name>`; notes and page are the release page), checks the feed locally as
   a 0.0.0 build on each platform, uploads `latest.json`, and publishes the draft as the latest release (not a
   pre-release). Then it fetches `releases/latest/download/latest.json` (`DefaultFeed`) and runs
   `dixie update check --json --platform P` against it for each platform. Exit 0 means published and
   verified; a failure before the upload leaves the draft untouched.

**Builds from before the release key.** Dev builds (`0.1.0-dev.N`) up to the change that added
`release-2026-12` trust only the test key, so they refuse the feed and never offer an update. Their testers
install the first release by hand once; from then on updates come through the tray.

### Release key

The key id is **`release-2026-12`**; its public half is in `internal/update/keys.go`, and it is the only key
there. It signs `latest.json` and the starter pack's `starter.json`
(`orochford/invisible-college-data`, release `starter-2026-11-29`, re-signed with it on 2026-11-30;
`dixie starter verify` checks the published one against the build's keys). The test key `test-2026-11` is no
longer trusted. Tests make their own keys and inject them (`Checker.Keys`, `starter.Keys`).

The private half is `~/.config/dixie/release-keys/release-2026-12.key` (mode 600) on Oliver's machine, and an
offline backup. It is never printed, copied into the repo, or stored as a GitHub secret: only its path is passed
to `dixie update sign` and `dixie starter index`. If it is lost, installed apps can only be moved to a new key by
a release still signed with this one.

To rotate: `dixie update keygen --id release-YYYY-MM --out ~/.config/dixie/release-keys/release-YYYY-MM.key`
prints the new public key as a line for `trustedKeys`. Ship a release (signed with the old key) whose build
trusts both, switch signing to the new key, and remove the old one once every install has a build that knows the
new one.

To re-sign the starter index (same pack, same URL):

```sh
dixie starter index --zip invisible-college-starter-2026-11-29-public.zip \
  --url https://github.com/orochford/invisible-college-data/releases/download/starter-2026-11-29/invisible-college-starter-2026-11-29-public.zip \
  --key ~/.config/dixie/release-keys/release-2026-12.key --out starter.json
gh release upload starter-2026-11-29 starter.json -R orochford/invisible-college-data --clobber
dixie starter verify
```

`packaging/smoke-starter.json` is the same index pointing at `http://127.0.0.1:18799/…` for the smoke test,
signed the same way.

**Later.** Once builds are signed, enforce signature checks: Authenticode on Windows, and Developer ID plus
notarization on macOS (`codesign --verify --deep --strict` and `spctl`).

## Backups

**What.** A backup is a folder `<Backups>/<YYYY-MM-DD_HHMMSS>-<kind>/` with mode 700, and every file in it has
mode 600:
- `<database>.dump`: `pg_dump -Fc --no-owner --no-privileges` for each research area's database, once per
  database.
- `config.tar.gz`: `config/` with the keys, but without `starter/`, caches or `release-keys/`.
- `workspace-N.tar.gz`: each area's workspace, once. A nested one, such as `workspace/cryptozoology` inside
  `workspace`, goes in its parent's archive. By default it holds the metadata only: dossiers, models, jobs,
  notes and logs. It leaves out the library's original files (every file a document names, and the folders
  `collections`, `catalogs`, `downloads`, `media`, `inbox`, `shots`, `exports`, `imports`, `uploads` and
  `tools`), the graph's own JSON backups, and single files over 25 MB. "Include the original files" (or
  `--with-files`) takes the whole workspace instead.
- `manifest.json`: the kind, time, host, app version, the library root at backup time, and each area's
  database, schema version, document count and dump size.

The folder is written as `<name>.part` and renamed when everything is in. Each dump is read back with
`pg_restore --list`, so a half-written backup is never listed. Before starting, the backup checks that the
folder's disk has about half the databases' size free, plus 200 MB.

**pg_dump.** The app uses its bundled `pgsql/bin/pg_dump` and `pg_restore`. Otherwise the order is:
`DIXIE_PG_DUMP` / `DIXIE_PG_RESTORE`, then the bundled ones, then the ones on `PATH`. With
`DIXIE_PG_DOCKER=<container>` it uses the tools inside the Postgres container through `docker exec`, for a
box with no client tools. A `pg_dump` older than the server is refused. The password goes to the tools in
the environment (`PGPASSWORD`), never on the command line.

**When.**
- Daily while the app runs: the server checks hourly and makes one when the newest is 23 hours old.
- Before migrations change a database (`premigrate`, that database only).
- On demand: System > Backups, or `dixie backups create`.

The daily and pre-migration backups are **on in the app and off on a dev box** (the XDG layout). Both are set
in `config/backup.json`, on the System page or with `dixie backups settings --daily on|off --before-migrate
on|off`. This box has neither turned on.

**Where.** `Backups/` in the app's data folder; on a dev box, `~/.local/share/dixie/backups`. The folder can
be changed on the System page or with `dixie backups settings --dir DIR`, to an external disk or a
cloud-synced folder.

**Retention.**
- The newest backup is always kept.
- So is the newest backup of each of the last 7 days that have one.
- So is the newest of each of the 4 weeks before those.
- Pre-migration and manual backups are kept for 30 days.

Anything else is removed after each backup, and so is a `.part` folder older than a day.

**Restore** (System > Backups > Restore…, which asks you to tick a confirmation box; or `dixie backups restore
NAME --yes` with the server stopped):
1. Each dump is loaded into a new database, `<db>_restoring_<time>`, while the old database keeps serving.
2. The old database's connections are ended and it is renamed `<db>_before_restore_<time>`. It is kept, never
   dropped, until you drop it. The new database then takes the old one's name.
3. The restored database is migrated to this build's schema.
4. `paths backfill --from <the backup's library root>` adds `meta.library_path` to documents whose
   `original_path` lay under the old machine's library. This is what makes a move to a new computer work:
   restore, copy `workspace/` (or restore a backup made with the files), done.
5. Optionally, `config/` is restored. This machine's `postgres.json`, `web_token`, `setup.json` and
   `backup.json` are kept.
6. Optionally, the workspace archives are restored.
7. The server serves the areas afresh, with new pools and no stale caches. The wizard's list of areas gains the
   restored ones.

**Check.** System > Backups shows the last backup's time and flags it when it is over a week old. The page
itself never touches the database, so it keeps answering during a restore. The CI smoke test makes a backup
of a fresh install's three areas, lists it on the page, stops, restores it, and checks that the areas are
migrated and the Bestiary's register survived.
