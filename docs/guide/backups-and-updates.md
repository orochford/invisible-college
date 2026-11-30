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

The app checks for a new release once a day. When there is one, the tray (menu-bar) menu shows
**Update to …**. One click downloads it, checks it, and installs it; the app then restarts. It never updates
without your click. **Check for updates** checks straight away.

Or download the newest release (see [Getting started](../../README.md#1-download)) and run it, just as you
installed it. Either way it replaces the app and keeps your research; the app updates its database on the next
start, after a backup.

A test build from before the first release (0.1.0-dev) doesn't see the releases. Install the newest release by
hand once; updates come through the menu after that.

## Your data folder

| | Where |
|---|---|
| Windows | `%LOCALAPPDATA%\Invisible College` |
| Mac | `~/Library/Application Support/Invisible College` |

The tray menu's **Show data folder** opens it.
