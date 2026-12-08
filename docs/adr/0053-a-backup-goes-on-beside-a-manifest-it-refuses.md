# 0053: A backup goes on beside a manifest it refuses

Status: accepted
Date: 2026-12-07

## Context

The format page said a manifest that a reader refuses stops every operation that reads it. Beside
a manifest with a key the build has no field for, `snapshots`, `find`, `info`, `check`, `prune` and
policy forget stopped, and `backup` stored a snapshot without `parent_id` and exited 0. Import,
`forget <other id>`, repair index, `key passwd`, and restore, `ls`, export and `verify` of another
snapshot by its full id ran too; a prefix stops, because resolving it lists the manifests. Nothing
was lost, but every file is read again at each such backup, and the freeze would
make whatever the first release does permanent.

## Decision

A backup goes on without a parent, warns once naming the refused manifest, counts the warning in
the snapshot's `warnings`, and exits 7 like a backup that left entries out. The format page lists
per operation what stops and what runs.

- Not a stop of backup and import with `ErrUnsupportedFormat`, because a later build that stores a
  manifest an earlier one refuses would take backup from every earlier build; `required_to_write`
  expresses that on purpose and costs nothing when it is not wanted (0048).
- Not a search for the newest parent among the manifests a build can read, because the format
  never lists past a refused manifest and every reader would have to carry that rule for good.

## Consequences

A repository with one later manifest stays writable for earlier builds, at the price of full reads
until the manifest is forgotten or the build is replaced. Exit 7 makes a script notice. Pinned by
`TestOperationsBesideARefusedManifest`, one case per kind of refused manifest, each covering every
operation.

The backup treats every failed lookup of the parent this way, not only a refused manifest: when
listing the manifests fails at the backend, it also reads every file again, stores the snapshot
without a parent, warns and exits 7. The warning carries the error, which tells the two apart.
An explicit `--parent` of a snapshot of another source type or name lends nothing and is such a
lookup too: it warns naming the other source, counts in `warnings` and exits 7, so a script that
asked for that parent notices.

A parent tree node whose blob doesn't open (`ErrCorruptTree` from its pack) is the exception: the
backup fails with exit 5 before it stores anything, because a tree node is named by its content and
the new snapshot would share the damaged node. The walk doesn't recompute the content hash of a node
that opens; `ark check --read-packs` does. A node that opens but decodes badly can't be shared and
warns with exit 7 like one of a later format. The refusal covers a damaged node anywhere in the
parent's tree, also one the new tree can't reuse, and only the parent's tree: a backup reads no
other snapshot's nodes, so it can still share a damaged node that only another snapshot reaches.
`ark check --read-packs` finds that one.
