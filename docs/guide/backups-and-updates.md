# Backups and updates

## Backups

The app backs up your research by itself:
- every day while it runs;
- before an update changes your database.

**System → Backups** lists them, and has **Back up now** and **Restore…**.

A backup holds your databases, settings and keys, notes and dossiers. By default it leaves out the original
files you imported, since you usually have those already. Tick **Include the original files** for a complete
copy.

Backups are kept in the `Backups` folder of your data folder. To keep them somewhere safer, choose another
folder on the Backups page, such as an external disk or a cloud-synced folder.

How long they're kept: the newest one always; one a day for the last week; one a week for the four weeks
before; and manual ones for 30 days.

**Restoring** replaces your current research with the backup's. The app asks you to confirm first, and keeps
using your current data until the restore has fully worked.

## Updates

For now, updating is by hand: download the newest build (see [Getting started](../../README.md#getting-started))
and run it, just as you installed it. It replaces the app and keeps your research; the app updates its
database on the next start.

Automatic updates are built in but not switched on yet. Once releases are published on GitHub, the tray menu
checks once a day and shows **Update to …** when there is a new version. It never updates without your click.

## Your data folder

| | Where |
|---|---|
| Windows | `%LOCALAPPDATA%\Invisible College` |
| Mac | `~/Library/Application Support/Invisible College` |

The tray menu's **Show data folder** opens it.
