# 0044: A root node stores the root directory

Status: accepted
Date: 2026-12-06

## Context

A tree node lists the children of one directory, and a manifest named the node of the top-level
entries under `root_tree`. The directory a snapshot was taken of is a child of nothing, so its
mode, owner, times and xattrs were stored nowhere. A docker volume whose root is owned by 472:472
with the mode 0750 came back from a restore into a new volume as 0:0 and 0755, and the container's
user could not write to it. `arkfs` and `arkdocker` skipped the root in their walks, and no sink
could have applied it.

Format version 1 is not frozen yet, and after the freeze a new manifest key is a key every
earlier build refuses. Open were where the metadata goes, what a source without a root directory
stores, and how the root reaches a source's caller and a sink.

## Decision

A snapshot stores its root directory in a root node: a tree node with exactly one entry, a
directory named `root`, whose fields are the root directory's and whose tree hash names the node
of the top-level entries. The manifest key `root` names that node.

- A manifest has exactly one of `root` and `root_tree`. Both, or neither, is refused with
  `ErrUnsupportedFormat` wherever a manifest is opened: no build writes such a manifest, and a
  prune that took a manifest without either for an empty snapshot would sweep its objects.
- A node under `root` that has no entry, more than one, an entry that is not a directory or
  another name than `root` is `ErrCorruptTree`.
- A source yields its root as a directory entry with the path `.` through the same `WalkFunc` as
  every entry, at most once. A second root or one that is not a directory fails the backup.
- A source that yields no root is rootless: its manifest keeps `root_tree`, and no reader makes
  up a mode, an owner or a time. `StreamSource` is rootless. `SnapshotFS` keeps showing mode 0755
  and the snapshot time for such a root.
- A reader hands the root to `Sink.Receive` first, under the path `.` (amended 2026-12-13, before
  the tag: it was `./`; `.` is what this decision first said and what io/fs and `Reader.FS` call
  the root), and `Repository.Walk` yields it first, under `./`, the form every directory has
  there. A restore of some paths does not hand it over. A sink applies it only to a
  target the restore owns; a directory that was there before keeps its own metadata.
- `total_dirs` does not count the root.
- An export writes the root as the directory entry at the data prefix, `data/`, and an import
  reads that entry as the root. An archive without it imports as rootless.
- Not plain manifest keys for mode, uid, gid, mtime and xattrs, because that is a second encoding
  of an entry's metadata beside the node, with binary xattr values as text.
- Not labels under `ark/`, because numbers and binary values would have to be parsed out of label
  strings, although labels need no format change.
- Not a field of `SourceMeta`, because a source that reads a tar stream, as the docker volume
  source does, learns its root from the stream, after `Meta` was called.
- Not default values for a rootless source, because a restore could not tell them from a root
  that really was 0755 and owned by root.
- Not the base name of the source as the entry's name, because two backups of one tree under
  different paths would then store different root nodes.

## Consequences

The root's metadata takes the encoding, the limits and the tests of every other entry, and xattrs
stay raw bytes. A snapshot that differs from its parent in the root alone stores one new node. The
root node is a tree node like any other, so prune, check and verify reach it through the manifest
without a rule of their own.

Every reader of a manifest resolves the top-level node through one function, `snapshotRoot`, and
a manifest that names neither key no longer reads as an empty snapshot.

A sink written before this decision receives an entry `.` it did not expect once a source yields
a root. The file and the docker volume source yield their root. The file sink applies it to a
directory its `Open` made and to no other, `/` included; the docker volume sink, which replaces
what the volume holds, applies it to every volume, through a directory entry named after the mount
point that the daemon extracts above it, since the daemon passes over an entry `./`. Both set the
mtime after everything below the root is written. A snapshot written before the sources yielded
their root stays rootless.

`TestSnapshotStoresItsRootDirectory`, `TestReaderShowsTheStoredRoot`,
`TestRootlessSourceStoresNoRoot`, `TestBackupRefusesARootItCannotStore`,
`TestPruneKeepsTheRootNode`, `TestManifestNamesExactlyOneRoot`,
`TestRootNodeHoldsOneDirectoryNamedRoot` and `TestExportAndImportKeepTheRoot` in `root_test.go`
pin it, and `TestTreeNodePageRootNodeIsARootNode` ties the page `docs/format/tree-node.md` to the
code.
