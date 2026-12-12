# 0058: A source reports an unreadable entry in band

Status: accepted
Date: 2026-12-10

## Context

One file the user may not read failed the whole backup: exit 1, no snapshot. ADR 0042 gave a
source a way to say that an entry changed (`ErrEntryChanged`), and the core drops or keeps such an
entry with a warning. An open error that is no change still aborted.

A backup tool that stops at the first mode-000 file is of little use on a home directory or a
system tree. The user decided on 2026-12-08: such an entry is skipped with a warning, counted in
the snapshot's `warnings`, and the CLI exits 7, without a flag.

Three things were open. Which signal a source gives, since "changed" would be a lie for a file
that never changed. How a source reports an entry that is no regular file, a directory it may not
list or a name it may not stat, when only regular files have an open func. And which errors may
skip, since a snapshot with holes after a failing disk must not look like a backup.

## Decision

- `ark.ErrEntryUnreadable` in errors.go is a second sentinel. A source wraps it together with the
  cause, so `errors.Is(warning, fs.ErrPermission)` still holds. From the open func of a regular
  file the core treats it as it treats `ErrEntryChanged` from open: the entry is dropped with one
  warning and counted in `SnapshotStats.Warnings`.
- Every hardlink to a dropped entry is dropped with a warning that wraps the sentinel of the entry
  it led to, no longer always `ErrEntryChanged`.
- An entry that is no regular file is reported in band. The source calls the walk callback with
  the path, the fields it knows and a non-nil open that returns the error. The core calls a
  non-nil open of such an entry once, only to take that error. Any other error from it, or a
  reader, fails the backup.
- A source names each path at most once, as an entry or as unreadable. Nothing is taken back, and
  the rule that a repeated path fails the backup stays. arkfs therefore opens a directory before
  it yields it, and yields nothing below one it cannot open.
- The source decides which errors skip. arkfs skips on `EACCES` and `EPERM` from lstat, readlink,
  the open of a directory and the open of a file. A name that is gone at its lstat or readlink
  (`ENOENT`, `ENOTDIR`) is reported the same way with `ErrEntryChanged`. Every other error, `EIO`
  or `EMFILE` for example, and a failed `Read` still fail the backup.
- A directory that lists but cannot be searched stays in the snapshot with its metadata, and each
  of its names gets a warning.
- The root is never skipped: a root that cannot be listed fails the backup.

Rejected options:

- Not `fs.ErrPermission` tested in the core, because that puts an errno policy into the core,
  which serves sources that have no errno.
- Not `ErrEntryChanged` for an unreadable entry, because the message would lie and a caller could
  not tell the two apart.
- Not a third optional interface for unreadable entries, because every wrapping source would have
  to forward it.
- Not a callback option on the source, because the core would never see the entry and the stored
  count would miss it.
- Not a flag to turn the skip off, because the exit code already tells the two outcomes apart.

## Consequences

- A backup of a tree with unreadable entries stores the rest and says what it left out. A script
  that treats every non-zero exit as a failure has to accept 7.
- The snapshot stores the count only. The paths live in the returned `Snapshot.Warnings` and in
  the output of the run.
- A walk callback can no longer rely on a nil open for everything but a regular file. It checks
  the type first. The arktest suite still refuses a non-nil open for an entry of its own trees.
- arkfs pays one open and close per directory in `Walk`. `Rewalk` does not: it passes over what
  it cannot stat or list, so scan totals can run high by the files that fail at open.
- Known limit: a directory that loses its read permission between the probe and the listing fails
  the backup with exit 1.
- An excluded path is never probed and never warns. A file the parent snapshot holds unchanged is
  never opened, so it stays without a warning when it became unreadable since.
- Extended attributes the backup cannot read are still dropped without a warning.
- Tests pin it: `TestBackupEntryUnreadable` and `TestBackupRefusesAMisreportedEntry` in
  unreadable_test.go, `TestBackupSkipsUnreadableEntries`,
  `TestBackupWarnsOfANameGoneBeforeItsLstat` and `TestBackupFailsOnAnUnreadableRoot` in
  arkfs/unreadable_test.go, `TestBackupSkipsUnreadableEntries` in cmd/ark/warnings_test.go and the
  exit 7 case of cmd/ark/test/exitcodes.sh.
