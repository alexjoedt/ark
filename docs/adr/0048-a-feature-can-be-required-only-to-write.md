# 0048: A feature can be required only to write, and a manifest names its writer

Status: accepted
Date: 2026-12-06

## Context

Version 1 had one way to grow: a name in `required` of the features object, which makes every
earlier build refuse the whole repository (ADR 0034). Every JSON reader refuses a key it has no
field for, so one manifest with a new key stops `snapshots`, `info`, `find`, `check`, `prune`
and a `forget` by policy for the whole repository. Three things were open before the freeze:

- A later feature that changes how a repository is written, a new kind of index object for
  one, would take restore away from every older build, although an older build could still read
  every snapshot. The only tool was `required`.
- Whether the format should have a place for keys that an older build passes over.
- Nothing recorded which build stored a snapshot. A report about a snapshot that a certain
  release wrote wrongly could not be matched to the snapshots it affects.

A strict reader refuses a key it doesn't know, so none of the three can be added after the
freeze without `required`. What a build of version 1 does not read now, it never reads.

## Decision

The features object gets a second, optional list, `required_to_write`, and the manifest gets an
optional key, `writer`. The format gets no place for keys a reader ignores.

- A build that does not know a name in `required_to_write` stores, replaces and removes no
  object but its own lock. It refuses every operation that does more with
  `ErrUnsupportedFormat`: backup, import, forget, prune, an index rebuild, a password change and
  unlock, which removes the locks of others. It runs restore, export, verify, check, the
  listings, mount, info and the dry runs of forget and prune.
- The rule is about what an operation stores, not about its lock class: info with the exact
  count and a prune dry run take the exclusive lock and write nothing.
- The lost-pack marker is the one object a reading operation stores. In such a repository it
  stays unstored, and the operation goes on as it does when the store fails.
- `Open` refuses over `required` only. The lock reads the features object anyway (ADR 0034), so
  the operation learns there whether it may write, and a handle that stays open learns of a
  feature stored after its `Open`. Unlock takes no lock and reads the object itself.
- A third, optional list, `required_to_remove` (amended 2026-12-07, before the tag): a build
  that does not know a name in it runs no forget, by ID or by policy, no prune, no index
  rebuild and no unlock, `--force` included. It still backs up, imports, changes the password
  and reads, and it stores the lost-pack marker, which adds and which only a prune removes. A
  feature that only a remove of an earlier build would get wrong, soft delete, pinned snapshots,
  an append-only flag or a blob referenced outside a chunk list, then costs earlier builds no
  backup. The list exists in the first release or never: a reader refuses a key it has no field
  for, so a list added later would refuse the whole repository at `Open`.
- Version 1 knows no feature name, so any name in any list counts as unknown.
- `writer` is `ark`, a space and the version of the ark module from the build information of
  the binary: `ark v1.1.0`, or `ark (devel)` for a build without a version. The library sets it
  on every manifest it stores, with no option to set it. An import stores the importing build:
  it chunked and stored the data. A reader gives the string no meaning, and a manifest without
  it is legal.
- What an older build may ignore goes where the format already ignores: a label under `ark/`,
  the extra field of a tree entry, a namespace of its own.
- The extra field (amended 2026-12-07, before the tag) replaces the extended attribute this ADR
  first named here, and the prefix `ark/` of xattr names that it reserved for one day. A build
  of version 1 writes no such field, keeps one that a later build stored byte for byte, gives
  it no meaning and passes it to no sink, export, listing or mount (ADR 0037). No xattr name is
  reserved: an xattr named `ark/x` is stored, restored and exported like any other.
- From this follows what a release line can promise: a release from v0.5.0 on writes nothing
  that an earlier one refuses, unless the user turns it on.

- Not `required` alone, because every later feature of a whole repository would then cost
  older builds the restore, the one operation a backup tool must keep.
- Not an object of ignorable keys in the manifest or the lock, because "ignorable" is a claim
  only the later build can make: an older build that forgets, prunes or copies the object acts
  without the key (ADR 0034). Labels are already carried by every build, and the extra field
  of a tree entry is read and kept by every build from v0.5.0 on.
- Not an extended attribute as the ignorable place for an entry, as this ADR first said,
  because a build of version 1 sets every stored attribute on the file it restores and writes
  it into every export: what a later build keeps for itself would land on the user's files.
- Not a reserved prefix of xattr names, the first amendment, because a file that really carries
  such a name would lose it with a warning on every backup, and the core would filter xattrs
  wherever an entry leaves the tree. A field of the node that no reader hands out needs neither.
- Not a label `ark/version` for the writer, because a label is part of what the user filters and
  sees, and a key costs nothing while the format is still open.
- Not an option to set the writer, because a value the caller chooses says nothing about the
  code that wrote the bytes.
- Not a check at every `Put` and `Delete`, because the operation would fail after it has stored
  packs. The lock refuses it before it writes anything.

## Consequences

A later release has three classes for a change to a whole repository and has to pick:
`required` when an older build would misread what it restores, `required_to_write` when it would
only write wrongly, `required_to_remove` when it would only remove wrongly. A change to how a
single object reads is still a new format byte or a new version of that object.

A build of another implementation has to classify each of its operations the same way. The
table in `docs/format.md` under "Which lock an operation takes" lists ark's.

The retracted v1.0.0 and v1.0.1 know neither key and refuse both. They refuse a
repository as soon as a later build has stored a snapshot in it, and every archive a later build
exported. The promise starts with v0.5.0, when format 1 was frozen.

An older build cannot remove a stale lock in a repository that requires a feature to write or to
remove. The build that turned the feature on can. A lock that the older build does not read, which
a later build left behind when it crashed, never counts as stale and stops every operation of the
older build, the backups that `required_to_remove` leaves it included, until a build that knows
the feature runs a forced unlock. The error and the warning about such a lock say so.

`writer` is not authenticated beyond the manifest's own tag, and whoever holds the key can
write any string. It is a hint for support, not a fact a reader may act on.

The extra field of a tree entry does not survive a build of version 1 that writes the entry
anew: an export and import, or a later backup of the same source that reads the file again or
meets an entry that is no file, stores the entry without it. A regular file that a backup takes
unread from its parent keeps the field, like its chunk list (decided 2026-12-07).
It is a place for what a later build can lose and rebuild, not for what a restore needs.
`TestFixtureV1KeepsTheExtraFieldToItself` reads three such entries out of the stored fixture and
finds their pairs in no reader, `TestAnXattrUnderArkIsAnXattrLikeAnyOther` pins that no xattr
name is reserved.

`TestAFeatureRequiredToWrite` and `TestAFeatureRequiredToRemove` run every exported method of
`Repository` against a repository with a name in `required_to_write` or `required_to_remove`,
compare the stored objects before and after each refused or reading one, and fail for a method
the table does not classify. `TestEveryJSONObjectRefusesAKeyWithoutAField` pins that no
JSON object of the format passes over a key, `TestManifestNamesItsWriter` the writer of a backup
and of an import and a manifest without the key.
