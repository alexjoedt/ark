# 0050: Check reads the packs whole only when asked

Status: accepted
Date: 2026-12-06

## Context

`Check` reads what the snapshots reference: every chunk by range, every tree pack that holds a
referenced node. It opens the table of a pack only when a referenced blob in it did not open. So
a data pack with its last byte cut, a byte appended, a flipped byte in its table, or a flipped
byte in a blob no snapshot references passed check, verify, restore, backup and prune.
`RebuildIndex` noticed, because it reads every pack whole and compares the name, and so did
`sha256sum` on the storage host (0010). A user without a shell on the storage had no command
for it. A scrub command stood in the backlog since the pack format was chosen.

## Decision

`Check` takes options. `WithCheckReadPacks`, `ark check --read-packs` on the command line, makes
it read every stored pack of both namespaces whole after the snapshots and compare the SHA-256
of the bytes with the name. It is off by default. A pack that fails the comparison is an error
of the result that names the pack, so the command exits 5.

- It compares the hash and nothing else: no table is opened and none is compared with the index.
- A pack no index lists is read too. Damage there says the same about the storage.
- A pack that fails is read a second time before it is reported, as a rebuild does.
- A pack that can't be read is not a failed check: one read error on a remote repository doesn't
  cost the findings of the hours before it. It is no damage finding either (amended 2026-12-13,
  before the tag: it was an error, exit 5): the result lists it in `CheckResult.Unread`, and the
  command exits 1 when no error was found, 5 when one was. A transient I/O error does not read
  as damage, and a failure may move from 1 to a more specific code later, never from 5 to 1.
- A pack that was listed and is gone when it is read is no finding. The pass runs for hours
  under a shared lock, and a pack removed meanwhile is not damaged. `checkSuspects` passes over
  such a pack the same way.
- An object whose name is no pack name is an error that says so. It is not read, and it is not
  reported as a pack that changed.
- A pack the check already reported as not named by its hash, because a referenced blob in it
  didn't open, is not read or reported a second time.

Rejected:

- Not a command of its own, `ark scrub`, because it would list, lock and report as check does,
  and a user would have to know two commands that both say whether the repository is sound.
- Not a tail read of every pack in the default check, because it adds one request per pack to
  every check and still misses a flipped byte in a blob. It stays possible after the freeze: it
  changes no stored byte.
- Not comparing each table with the index while the pack is in memory, because the user chose
  the hash alone. The hash covers the table, and what the index says is settled by reading the
  referenced blobs. It stays possible later as well.
- Not on by default, because it downloads the whole repository.

## Consequences

The read is on top of the snapshot pass, so a check with the option reads the bytes of every
referenced blob twice. Verifying the blobs from the whole pack would save that and is left out.

`Check` gained a variadic parameter. A call without options compiles and costs what it did.

Progress events of the pack pass are fetch events with the pack as `CurrentPath`, as
`datapacks/<name>` or `treepacks/<name>`, the count of snapshots checked, and the bytes read so
far. They carry no total, also not that of the snapshots, so the command line shows no
percentage for this pass. The command line also drops the chunk counters of the last snapshot
once an event names a pack.

The read shares `readPack` in `index.go` with `RebuildIndex`.
`TestCheckReadsPacksAgainstTheirNames` covers the four kinds of damage in the library and shows
that a check without the option passes each. `TestCheckWithoutOptionsCostsWhatItDid` pins the
requests of a plain check.
`TestCheckReadPacksReportsAPackThatDoesNotHashToItsName` pins exit code 5 and the JSON output.
`docs/format.md` states it under "Check".
