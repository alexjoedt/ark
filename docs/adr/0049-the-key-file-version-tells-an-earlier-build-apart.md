# 0049: The key file version tells the repository of an earlier build apart

Status: accepted
Date: 2026-12-06

## Context

`docs/versioning.md` promises that a build refuses a repository of another format with a clear
error. It did not: a repository that `v0.4.1` created gave `ErrWrongPassword` with the right
password, and so did a current repository under `v0.4.1`. The user was sent after a password
that was right.

Version 1 was changed in place before the freeze (0035), and neither number moved:

- The key file of `v0.4.1` has the keys of a current one, `version` 1 included. What differs is
  the sealing of `key`: since 0032 the format byte is part of the associated data. So the tag
  does not verify, and that is what a wrong password looks like by design.
- `Open` needs the master key before it trusts anything in the config, so the key file fails
  first. A new repository format version alone would change nothing.
- Nothing in the plaintext header differs, so there is no shape to detect.

## Decision

The `version` of a key file becomes 2, for both values of `kdf`. The repository format version
stays 1.

- A key file of version 1 is one that `v0.4.1` or an earlier build wrote. A reader refuses it
  with `ErrUnsupportedFormat` before any KDF run, and the message says so:
  `key file <name> has version 1, which v0.4.1 or an earlier build wrote`.
- It takes the path of every key file a build does not read (0047): it is passed over, and when
  no key file was tried, the error of `Open` is that refusal. It stays that refusal when another
  key file is refused beside it, whichever the listing gives first. A password is not judged.
- The promise of a clear error holds from the first release after `v0.4.1` on. `v0.4.1` and the
  builds before it refuse a repository with a key file of version 2 by that number, with their
  own `ErrUnsupportedFormat`. Between two builds up to `v0.4.1` the report of a wrong password
  stays: nothing changes what an old binary prints for an old repository.
- The message and the pages name `v0.4.1`, the last release that wrote version 1, and not
  `v1.1.0`. Which tag carries this change is open (0004): a v0 minor cut from this tree writes
  version 2 and is a build before `v1.1.0` itself.

Rejected:

- Not a new repository format version, because the config is read after the key, the number
  would say nothing while the key file fails first, and 1 is the version the first stable
  release freezes (0035).
- Not detecting the old sealing, because opening under the old associated data is a second way
  to read a key file, kept for good to print one message.
- Not a hint on every `ErrWrongPassword`, because a wrong password is the common cause and the
  hint would be wrong for nearly everyone who reads it.

## Consequences

Version 1 of the key file is retired and never written again. A later kind of key file takes 3
or more.

A repository created by a build between 0032 and this change has key files of version 1 that
would open, and is refused with the same message. Breaking the format is free until the freeze
(0035); it's created again like any other.

The first stored repository of format version 1 under `testdata/repo-v1` got its key file header
changed from 1 to 2. The header is plaintext and not authenticated, so the sealed key was the one
that was stored. The fixture was stored again later by a build that writes version 2, and its key
files are written natively as version 2, never edited.

`testdata/repo-v0.4.1` holds the config and the key file `ark init` of `v0.4.1` wrote.
`TestOpenNamesARepositoryOfAnEarlierBuild` opens it with its password, alone and beside key files
that are not JSON, and `TestRepositoryOfAnEarlierBuildIsNamedAsSuch` pins what the CLI prints.
`TestOpenRejectsUnknownKeyFiles` and `TestFormatPageStatesEveryRefusal` cover versions 1 and 3,
`TestInitWritesOneKeyFile` the number a writer stores. `docs/format.md` states the number under
"Key file" and in "What a reader refuses".

Amended 2026-12-13, before the tag: the open question of which tag carries this change is
settled. `v0.5.0` was the first release to write key file version 2, so "a build before `v1.1.0`"
is `v0.5.0`, and the builds that write version 1 are `v0.4.1` and earlier plus the retracted
`v1.0.0` and `v1.0.1`. The message and the pages keep naming `v0.4.1`.
