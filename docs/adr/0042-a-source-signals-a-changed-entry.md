# 0042: A source signals a changed entry with ErrEntryChanged

Status: accepted
Date: 2026-11-24

## Context

A file can change between the walk that stats it and the read that stores it. Someone may swap
it for a symlink to a file outside the source, for a fifo, or for another file, or remove it. A
file may also grow or be rewritten while the backup reads it. Until now the `Source` contract had
no way to say so: an open error failed the whole backup, and a file that changed during its read
was stored torn without a word.

The core must tell two cases apart. When the open finds another file than the walk's entry,
nothing of it may be stored. When the file changed during its read, the bytes read are the best
copy the backup has. Both should let the backup go on and be reported.

The sink side already has `ErrEntrySkipped` with `RestoreResult.Skipped`. A `ConcurrentSource`
opens after the walk callback returned, and the core reads at most `Size` bytes through a
`LimitReader`, so a final `Read` that reports the change may never be issued.

## Decision

- `ark.ErrEntryChanged` in errors.go is the one signal. An open func that returns an error
  wrapping it drops the entry. A reader whose `Close` returns one keeps the bytes read. Any other
  open or `Close` error still fails the backup.
- A failed `Read` fails the backup, whatever it wraps. When the `Close` after it returns an error
  wrapping `ErrEntryChanged`, the entry is kept instead, with the chunks stored before the failure.
- A kept entry is stored without its `ModTime`. A zero `ModTime` never counts as unchanged, so no
  later backup takes the torn chunks from this snapshot without reading the file.
- Every `FileTypeHardlink` entry that names a dropped entry is dropped too, with a warning of its
  own. The core does this after the walk, before it builds the tree, so it also covers a
  `ConcurrentSource` whose hardlinks were yielded before the open ran, and a hardlink that the
  source yielded before the dropped hardlink it names.
- `Snapshot.Warnings []error` lists one error per entry in walk order, naming its path and
  wrapping `ErrEntryChanged`. Only the snapshot `Backup` returns carries it. The backup also logs
  each changed entry at warn level when it sees it, so a backup that fails later leaves a trace.
- `SnapshotStats.Warnings` counts them and is stored in the manifest's stats as `warnings`,
  written only when it is not 0, so a snapshot without the key reads 0. A dropped entry counts
  nowhere else: not in `FileCount`, `TotalSize` or `Skipped`.

Rejected options:

- Not `ErrEntrySkipped` from open, because that error means an entry the sink cannot create, and
  `Skipped` stays the count of entries the format does not model, such as sockets.
- Not a final `Read` error for a change during the read, because the core may never issue it.
- Not a `{Path, Reason}` struct, because an error with the path in its text and the sentinel in
  its chain does both, as `RestoreResult.Skipped` does.
- Not progress events, because a caller without a progress func would never see a warning.
- Not a changed `Backup` signature, because the snapshot already is the result of a backup.

## Consequences

- A source that detects a swap or a change keeps the backup running and leaves a trace in the
  snapshot. arkfs can use it to refuse a symlink or fifo swapped in after the walk.
- `Snapshots` and `Snapshot` return the count only; the list of paths lives as long as the
  returned snapshot.
- A manifest with `warnings` fails to decode in a build from before this decision, since manifests
  are decoded strictly. The format is not frozen yet.
- A file stored torn restores without a modification time, and shows none in a listing.
- Tests pin it: `TestBackupEntryChanged`, `TestBackupOtherOpenOrCloseErrorFails`,
  `TestBackupReadErrorWithChangedClose`, `TestBackupReadsATornFileAgain`,
  `TestBackupLogsAChangedEntryAndCountsNoDroppedFile` and `TestSnapshotStatsWarningsJSON` in
  changed_test.go.
