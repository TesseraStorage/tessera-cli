# Tessera folder sync specification

This document is the reference for folder sync in `tessera-cli`. Other clients
should match this behaviour. Shared scenario fixtures live in
`testdata/sync-scenarios/` and are executed by `sync_scenarios_test.go`.

## Commands

- `tessera sync add <folder> --as <remote-prefix>` registers a folder.
- `tessera sync` reconciles every registered folder once.
- `tessera sync watch` keeps reconciling until interrupted.
- `tessera folder` is the drop-in folder wrapper around the same engine.
- `tessera service install|start|restart|stop|status|uninstall` manages the
  background watcher.

## Sync modes

`--mode` on `sync add`, `sync`, and `sync watch`:

| Mode | Direction | Local delete | Remote delete |
|---|---|---|---|
| `two-way` (default) | both ways | remote object moves to trash | local file moves to trash |
| `backup` | local → Tessera | remote object is kept, unless `--delete-remote` | local file is kept |
| `pull` | Tessera → local | remote object is kept | local file moves to trash |

`pull` never uploads a local edit and never deletes a remote object.

## State

Each root stores `~/.tessera/sync/<root-id>/config.json` and `state.json`.

`config.json` fields: `id`, `local_path`, `remote_prefix`, `conflict_policy`,
`mode`, `delete_remote`, `ignore`, `created_at`, `last_sync`.

`state.json` fields:

- `entries`: last agreement per path (`base_sha256`, `object_id`, `size`,
  `mod_time`, deletion flags, retained `versions`)
- `remote`: cached remote view (`object_id`, `sha256`, `size`, `mod_time`,
  `machine`, `updated`, `deleted`)
- `cursor`: incremental event high-water mark
- `conflicts`: original path → conflict copy
- `adopt`: first-run policy (`merge`, `local`, `remote`)

Change detection uses content hashes, not timestamps. Timestamps decide
conflicts and the "edit newer than delete" exception.

## Reconciliation matrix

| base | local | remote | action |
|---|---|---|---|
| = | = | = | nothing |
| = | changed | = | upload |
| = | = | changed | download |
| = | changed | changed, same bytes | adopt |
| = | changed | changed, different bytes | conflict policy |
| = | deleted | = | trash remote (`two-way`) |
| = | = | deleted | trash local |
| = | changed | deleted | upload only if the local edit is strictly newer |
| = | deleted | changed | download the new remote copy |
| never seen | present | absent | upload |
| never seen | absent | present | download |
| never seen | present | present, same bytes | adopt |
| never seen | present | present, different bytes | `--adopt` or newer side |

A file that is still being written (size or mtime changes between the first
stat and the hash) is skipped until the next run.

## Conflict policy

Default: `keep-both`. `--policy newest|local|remote|keep-both` overrides it.

When both sides changed and the bytes differ:

- `keep-both`: keep the local file in place, save the remote copy as
  `name (conflict <device> <YYYY-MM-DD>).ext`, then upload the local file.
  Device names are sanitised for Windows, macOS and Linux. A second conflict
  on the same day becomes `name (conflict <device> <YYYY-MM-DD> 2).ext`.
  The local edit is never overwritten.
- `newest`: keep the copy with the later mtime.
- `local`: keep the local copy.
- `remote`: keep the remote copy. The previous local bytes are moved to trash
  before the download replaces them.

Older conflict copies named `name (conflicted copy, <device> <stamp>).ext`
are still recognised.

## Trash

Local delete of a previously synced file reattaches the remote object to
`.tessera-trash/<sha8>/<path>`, matching `tessera delete`. The object stays
pinned until `tessera trash rm` or `tessera trash empty`.

Remote delete (or remote trash) moves the local file to the OS trash or
Recycle Bin. If that is unavailable, the file is moved to
`.tessera-trash-local/` inside the sync folder. If the local file was edited
after the last sync, those bytes are kept under a conflict name instead of
being discarded.

## Ignore and reserved paths

Built-in ignores: `.DS_Store`, `._*`, `Thumbs.db`, `desktop.ini`, `.git/`,
`.svn/`, `.hg/`, swap files, `.tessera-tmp-*`, `*.tessera-part`,
`node_modules/`, `.tesseraignore`.

A `.tesseraignore` at the folder root uses gitignore-style patterns.

Every `.tessera-*` name is reserved, including `.tessera-trash/`,
`.tessera-versions/`, `.tessera-thumbs/`, `.tessera-folders/`,
`.tessera-trash-local/`, and `.tessera-tmp-*`. Sync never uploads or downloads
those paths as user files.

## Low balance

Before uploads, sync checks whether the account can upload. A `402`,
insufficient-balance, or blocked-account error pauses every remaining upload
in the run and prints one message:

```
Uploads paused: the account balance is too low. Downloads will continue. Top up with 'tessera topup', then sync again.
```

Downloads continue. `sync watch` backs off exponentially after a pause, up to
15 minutes, instead of retrying uploads every interval.

## Versioning layout

The current file lives at its normal path.

Previous copies are stored in two layouts, and `--version-retention` prunes
both as one set:

1. Folder-sync layout: `<dir>/.tessera-versions/<name>/<stamp>-<sha8>`
2. Same-path layout used by `tessera upload`: older objects that still share
   the current path

The default retention is 1 previous copy. The current object is never pruned.
When retention is off, a replaced copy is moved to trash instead of being
destroyed.

## Path hygiene

- Remote paths always use `/`.
- Unicode is normalised to NFC so macOS NFD names match.
- On case-insensitive filesystems, names that differ only by case are the
  same path.
- Windows reserved names (`CON`, `NUL`, `COM1`, …), illegal characters
  (`<>:"|?*`), trailing dots or spaces, and extremely long paths are skipped
  with a plain-language reason rather than written to disk.
