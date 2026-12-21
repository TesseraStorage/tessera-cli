# Tessera mount

`tessera mount` presents stored files as a local folder or drive. Files are
read on demand. Nothing is fully downloaded until an application opens it.

## Commands

```
tessera mount [remote-prefix] <mountpoint>
tessera mount --status
tessera unmount <mountpoint>
```

Options: `--read-only`, `--cache-size` (default 512MB), `--poll-interval`
(default 5s), `--protocol auto|nfs|fuse|webdav`, `--daemon`, `--allow-other`,
`--webdav-addr`, `--persist-cache`, `--drain-timeout` (default 5m).
`tessera unmount` also accepts `--force` and `--drain-timeout`.

Active mounts are recorded under `~/.tessera/mounts/`.

## How each system mounts

| System | Default | Needs |
|---|---|---|
| Linux | FUSE3 via `/dev/fuse` and `fusermount3` | no root |
| Linux without FUSE | localhost NFSv3 | kernel NFS client |
| macOS | localhost NFSv3 via built-in `mount_nfs` | no kext, no macFUSE |
| Windows | localhost WebDAV mapped with `net use` | WebClient service |

No commercial driver is required. `--protocol` can select an adapter
explicitly for tests or advanced use.

On Windows, start the WebClient service if it is stopped:

```
net start WebClient
```

Windows WebDAV defaults to a 50 MB file-size limit. To raise it, set
`FileSizeLimitInBytes` under
`HKLM\SYSTEM\CurrentControlSet\Services\WebClient\Parameters` to
`4294967295` and restart WebClient. `--webdav-addr 127.0.0.1:8080` serves
WebDAV without mapping a drive.

## Behaviour

- `.tessera-trash`, `.tessera-versions`, `.tessera-thumbs`, and
  `.tessera-folders` stay hidden.
- Empty folders are kept with `.tessera-folders/v1/` placeholders.
- Reads use ranged downloads and a bounded local cache.
- Writes go to a staging file and upload on close. Rapid saves are coalesced.
  A bounded pool uploads different files in parallel; only the local index
  commit is serialized. Two writes to the same path stay ordered.
- `tessera unmount` waits for pending uploads, resetting the drain deadline
  whenever a file finishes. If files remain unsynced it reports the count and
  exits non-zero, and still detaches the kernel mount. If the daemon already
  detached the mount after a clean drain, unmount succeeds. `--force` skips the
  wait. Leftover staging files are recovered on the next `tessera mount`.
- Delete moves the object to `.tessera-trash/<sha8>/<path>`, matching
  `tessera delete`.
- Rename re-pins metadata and does not re-upload the bytes.
- If the stored file changed while a local copy was open, the local bytes
  are saved as `name (conflict <device> <YYYY-MM-DD>).ext`.
- A 402 / low balance switches the mount to read-only for new writes. Reads
  keep working. Writes resume after a top-up.
- `.DS_Store`, `._*`, `Thumbs.db`, and `desktop.ini` are accepted locally
  and never uploaded.
