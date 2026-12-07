# 0051: Every later format version reads version 1

Status: accepted
Date: 2026-12-07

## Context

`docs/format.md` said that a build opens only its own format version and that ark migrates no
repository. A format version 2 would then leave every repository of version 1 to the builds that
wrote it. Backups are kept for years: a user who needs a snapshot from an old repository may no
longer have a build of that time, or one that runs on the current system. A rule that asks
every user to move a repository before a release drops the old reader fails exactly those who
touch an archive rarely.

The node and the config already carry a version. A later build can tell the versions apart
before it reads anything else, so reading several of them needs no change to version 1.

## Decision

Reading and writing get separate promises:

- Every later release reads every repository format from version 1 on, whatever format it
  writes: it lists, restores, exports, checks, verifies and mounts the snapshots of a version 1
  repository. It refuses a later format version than its own with `ErrUnsupportedFormat`.
- A release writes only its own format version. It may keep writing an earlier version for a
  transition, but owes no backup, forget or prune into it.
- Moving a repository to a later version is an export and an import into a new repository, or a
  command a later release adds for it. No in-place upgrade is promised.
- The repositories of builds up to `v0.4.1` stay outside: they are refused as before (ADR 0035,
  ADR 0049).

Rejected:

- Not one format per build, the rule before, because it ties the reach of an old backup to the
  life of an old binary.
- Not writing every older format forever, because every later feature would need one
  implementation per format, for repositories that an export and import can move.
- Not an in-place migration as the promise, because sealed objects are named under the
  repository's keys and a changed layout rewrites them all; a later release may still offer one.

## Consequences

The decoder of version 1 stays for good, also beside a decoder of version 2 (ADR 0037 already
expected that). `TestFixtureV1RestoresWhatItsSourceYielded`, `TestFixtureV1StoredObjects` and
the rest of `fixture_v1_test.go` stay green in every later release: they read a repository of
version 1 stored in the repository. The format and the code of version 1 don't change.

`Open` reads the config's `version` first, before it opens a key file, and judges it before any
other key of the config, as a manifest's version is judged first. A later format version may
therefore change its key files, its master key and the rest of its config, and a build of
version 1 still says that it reads version 1 and the repository is of the later one. The number
is unauthenticated; it picks the error and nothing else. A version below 1 or no number is judged
after the key file bound the config, so a flipped byte stays a changed config. `TestConfigVersionIsJudgedBeforeAnythingElse`
pins it beside a key file that version 1 reads.

Amended 2026-12-07, before the tag: a later major owes more than the decoder. Version 1 grows in
place by the moves of "How version 1 grows" in `docs/format.md`, and a 1.x release may turn on
what an earlier build refuses. A later major therefore carries the version 1 lock protocol as a
writer, since a build of version 1 may hold or take locks in a repository it also works in, and
every feature in `required` that a 1.x release ever shipped, so that it opens a repository a 1.x
build turned one on in.
