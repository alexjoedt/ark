# 0053: A backup goes on beside a manifest it refuses

Status: accepted
Date: 2026-12-07

## Context

The format page said a manifest that a reader refuses stops every operation that reads it. Beside
a manifest with a key the build has no field for, `snapshots`, `find`, `info`, `check`, `prune` and
policy forget stopped, and `backup` stored a snapshot without `parent_id` and exited 0. Import,
`forget <other id>`, repair index, `key passwd`, restore, `ls`, export and `verify` of other IDs
ran too. Nothing was lost, but every file is read again at each such backup, and the freeze would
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
`TestOperationsBesideARefusedManifest`, one case per operation.
