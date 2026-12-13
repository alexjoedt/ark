# 0059: A sink reports metadata it could not set

Status: accepted
Date: 2026-12-11

## Context

The `arkfs` sink dropped every failure to set an owner, a mode, times or an extended attribute.
`RestoreResult` had no place for it, and `ark restore` exited 0 for a tree that came back without
its modes or attributes. The user decided on 2026-12-08: the content is restored, one warning per
entry, counted, exit 7; as root a failed chown counts like the others, without root an owner the
user may not give is not set and one line says so, exit 0.

`ark.Sink` has `Open`, `Receive` and `Close`. The only soft error was `ErrEntrySkipped`, for an
entry the sink did not create. Directory mode and mtime are set in `Close`, after the children,
so several of them can fail at once and after the last `Receive`.

## Decision

- `ark.ErrEntryMetadata` in errors.go is a second soft sentinel, the mirror of
  `ErrEntrySkipped`. `Receive` wraps it after it created the entry and consumed `r`. The restore
  counts the entry in `FilesRestored` and `BytesRestored`, goes on, and lists the error in
  `RestoreResult.Warnings`, prefixed with the entry's path.
- `Close` returns an `errors.Join` of one error per entry. The core sorts the leaves
  (`sortMetadata` in restore.go): a leaf that wraps the sentinel becomes a warning, any other leaf
  fails the restore as before, also when both are mixed. An error that wraps the sentinel next to
  its cause, as `fmt.Errorf` with two `%w` does, is one leaf.
- A sink owes at most one error per entry. `arkfs` holds the owner and xattr failures of a
  directory back and reports them with its mode and mtime in `Close`. Each `arkfs` error names
  the target path and each thing not set with its cause.
- Without root, that is with an effective uid other than 0, `arkfs` does not try `security.*` and
  `trusted.*` attributes, and makes a chown call only when the stored uid is the effective uid and
  the stored gid is the effective gid or one of the supplementary groups (amended 2026-12-13: it
  made none, so a file of a secondary group lost its group and setgid, which v0.5.0 restored). A
  failed chown in that case warns like any other metadata; every other owner is left alone and
  warns not. The CLI prints the owner line
  from `os.Geteuid()`, stderr only, with no JSON key and no library surface. A target without
  xattr support (`ENOTSUP`) warns per entry that has some.
- `ark restore --json` carries `warnings` next to `skipped`, both always present. The warnings
  show under `--quiet` too, as the backup's do.
- An entry in `RestoreResult.Skipped` exits 7 as well, in `ark restore` and in
  `ark docker restore`: exit 0 means everything is as stored, owners without root aside.
- `ark docker restore` prints the `warnings` key, always empty: its sink hands a tar stream to the
  daemon and learns no per-entry outcome.

Rejected options:

- Not an optional interface the restore asks after `Close`, because every wrapping sink would have
  to forward it, which `ErrEntryUnreadable` avoided the same way (ADR 0058).
- Not a count without the paths, because a warning that names no entry gives the user nothing to
  fix.
- Not `CAP_CHOWN` instead of the effective uid, because it takes a `Capget` call for a setup nobody
  restores with yet.
- No stored field: a restore stores nothing.

## Consequences

- A script that restores and treats every non-zero exit as a failure has to accept 7, also for a
  device node an unprivileged restore skips, which exited 0 before.
- A filesystem that cannot set the time of a symlink now warns for every symlink.
- A target root the restore does not own keeps its metadata by design and never warns.
- The arktest suite fails a sink that reports metadata of an entry the user owns, and skips its
  xattr test when the medium refuses the attribute.
- Tests pin it: `TestRestoreCountsAnEntryWithoutItsMetadata` in metadata_test.go,
  `TestSinkReportsMetadataItCannotSet`, `TestSinkReportsNothingWhenAllIsSet` and
  `TestSinkReportsAFailedChownAsRoot` (root, busybox) in arkfs/metadata_internal_test.go,
  `TestRestoreWarnsOfMetadataItCannotSet` and `TestRestoreExitsSevenForSkippedEntries` in
  cmd/ark/warnings_test.go, and the restore exit 7 cases of cmd/ark/test/exitcodes.sh.
