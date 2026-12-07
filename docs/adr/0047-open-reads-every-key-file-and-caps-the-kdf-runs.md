# 0047: Open reads every key file and caps the KDF runs

Status: accepted
Date: 2026-12-06

## Context

`Open` took the first 20 objects of `keys/` in listing order and looked no further. A key file
this build does not read, with another `kdf`, another `version` or a key it has no field for,
used up one of the 20 like any other. Two things followed:

- 26 such files that sort before the real one gave "wrong password" for the right password.
  Whoever can write to the storage could lock a repository's owner out with them.
- A later release that adds a kind of key file, a new KDF above all, writes exactly such files.
  Nothing stated what a build of version 1 does with one beside a key file it reads, and no
  test pinned it.

What the cap is there for is the KDF: one argon2id run costs 64 MiB and a noticeable part of a
second with ark's parameters, and up to 1 GiB with the largest a reader accepts. Reading a key
file's header costs one `Get` of at most 64 KiB.

## Decision

`Open` reads the header of every key file and caps the KDF runs, not the listing.

- `keys/` holds at most 1000 objects. `Open` refuses a repository with more with
  `ErrUnsupportedFormat` before it reads one, so what it accepts does not depend on the listing
  order. A password change refuses to add a key file to a repository that holds 1000.
- A key file the build does not read is passed over without a KDF run. It is the one object of
  the format a reader passes over when it refuses it, because another key file may open the
  repository, and a later kind of key file must not lock out the build that cannot read it.
- argon2id runs for at most 20 key files, in listing order. The ones after that are not tried.
  A key file with `none` costs no run and does not count. A change to a password refuses to add
  a key file to a repository that holds 20 sealed under a password: its name is random, so it
  could be the 21st, and the new password would open nothing once the old key file is deleted.
- `Open` logs nothing and warns of nothing. When no key file opens, the error keeps its class
  and adds how many key files were passed over, and when the runs were used up that only the
  first 20 were tried and how many were left out. An error about a changed config or a key file
  without a binding gets no such note: no other key file changes it.
- The order of the errors when nothing opens stays as it was.

- Not 20 objects in `keys/` as a rule for every writer, because a build of version 1 cannot hold
  a later writer to it, and the lockout by files that sort first would stay.
- Not no cap at all, because a listing of forged key files would then run the KDF without bound.
- Not a warning on `Open`, because the library logs nothing there, and a key file of a later
  build beside one that opens is no fault.

## Consequences

A password whose key file is the 21st that asks for a run still does not open the repository;
the error says that only 20 were tried. ark writes one key file and replaces it on a password
change, so a repository reaches that only through files someone else stored, or through old key
files that a failed delete left behind. A password change then refuses until they are deleted.

A storage attacker can still make `Open` read 1000 small objects and run argon2id 20 times, and
can still delete every key file. Neither is new.

`docs/format.md` states both numbers under "Key file". `TestOpenPassesOverKeyFilesItDoesNotRead`,
`TestOpenRunsTheKDFForAtMostTwentyKeyFiles` and `TestOpenReadsAtMostAThousandKeyFiles` pin them,
`TestOpenRejectsUnknownKeyFiles` what `Open` returns when no key file can be tried,
`TestChangePasswordStoresNoKeyFileOpenMightNotTry` the refusal of a 21st.

## Addendum before the freeze: the ceiling and what a password change writes

The reader's ceiling stays at time 16, 1 GiB of memory and 255 threads, with at least 8 KiB of
memory per thread. These numbers become permanent with the first release: a key file a later
writer stores under them must open for every earlier reader, and a lower ceiling would refuse
what a user may have set with a later build.

What a planted key file costs at the ceiling: one run takes 1 GiB at once and, measured with one
pass over 1 GiB and 4 threads, 2.3 s on a 12-core machine, so about 37 s at 16 passes and more
on fewer cores. `Open` runs argon2id for at most 20 key files, one after the other: a user who
gives the right password to a repository whose storage someone else writes can wait 12 minutes or
more and never holds more than 1 GiB. That is a delay, not a lockout, and the memory is bounded by
the ceiling; a 32-bit build from source can still run out of memory (`SECURITY.md`).

`key passwd` writes, for each of time, memory and threads, the larger of the key file that opened
the repository and the defaults of the build, also for a repository without a password. A cost the
user raised therefore survives a password change, one that is lower than today's defaults is
raised to them, and a key file tuned for one core (high time and memory, one thread) keeps its time
and memory. `TestChangePasswordKeepsRaisedKDFParameters` pins the cases.
