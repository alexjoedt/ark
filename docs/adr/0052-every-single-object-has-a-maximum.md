# 0052: Every single object has a maximum

Status: accepted
Date: 2026-12-07

## Context

A reader buffered a lock, a manifest or an index object whole before it checked the tag, with no
maximum. A 2 GiB file planted in `locks/` took a backup of one small file to 11 GiB of memory, one
under a snapshot name took `ark snapshots` to 6.7 GiB, and a manifest with 200 000 tags was stored
and listed. Only the config, a key file and `features` had a cap, 65536 bytes (0047). Version 1
named no writer maximum, so after the freeze no reader could add one without refusing objects an
earlier build was allowed to store.

## Decision

A lock holds at most 65536 bytes, a manifest 1048576, an index object 67108864, stored and
decompressed alike. The lost-pack marker has no maximum: it is never read, only asked for.

- A writer keeps the content 41 bytes under the maximum, the seal overhead, so the object fits
  even stored raw, and refuses a larger one before it stores anything.
- A backup checks the manifest it would store, with the parent, the time, the root and the stats at
  their widest, before it takes a lock or reads a file.
- A reader reads at most the maximum and one byte, refuses a larger object with
  `ErrUnsupportedFormat` before it checks the tag, as for an oversized `features` object, and stops
  decompressing past the maximum.
- A manifest past its maximum, stored or decompressed, is the one refused manifest that has a way
  out: `forget <id>` deletes it unread, and a listing and a forget by policy pass over it with a
  warning that names that forget. Prune and `info` still stop on it, because prune can't
  tell which objects it references; a backup goes on without a parent and warns, as beside any
  refused manifest. A listing that names it by id fails with its error. No writer stores one. One
  stored past the maximum is judged before the tag, so anyone with storage access can put it there;
  one that decompresses past it is judged after the tag, so only a holder of the key can.

Rejected:

- Not no maximum with `SECURITY.md` naming the four kinds unbounded, because any holder of storage
  access could exhaust a client's memory, and the freeze would make that permanent.
- Not a split of an index object inside a pack's records, because the largest object a build
  writes, 49 999 blobs of earlier packs and a full 16 MiB pack of 41-byte blobs, is about 21 MiB,
  a third of the maximum.
- Not caps of their own for tags, excludes and the comment, because the manifest's maximum bounds
  them all and the check before the backup refuses them before any file is read.
- Not a maximum for the marker, because no reader needs its bytes.

## Consequences

Every reader of a single object holds a bounded amount of it, whatever storage holds. A backup with
more metadata than a manifest takes fails at once instead of after its files. A later format that
needs a larger lock, manifest or index object can't store it in a repository an earlier build
reads. Packs stay unbounded: a blob is read by its range, a pack whole only by check and rebuild.
Pinned by `TestOversizedSingleObjectsAreRefusedReadingAtMostTheMaximum`,
`TestLostPackMarkerIsNeverRead`, `TestWriterKeepsLocksAndManifestsUnderTheirMaximum`,
`TestIndexWriterStaysUnderTheMaximum`, `TestBackupManifestCheckIsAnUpperBound`,
`TestBackupOfAnOversizedManifestFailsBeforeItReadsAFile`,
`TestManifestPastItsMaximumIsPassedOverByListingAndPolicyForget` and the rows of
`TestFormatPageStatesEveryRefusal`.
