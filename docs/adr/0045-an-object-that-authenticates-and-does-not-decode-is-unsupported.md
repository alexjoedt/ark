# 0045: An object that authenticates and does not decode is unsupported

Status: accepted
Date: 2026-12-06

## Context

A sealed object whose tag verifies was stored by a holder of the key: a torn write, a flipped
bit and a moved object all fail the tag. A config, key file, master key or features object that
verified and whose JSON did not decode was already `ErrUnsupportedFormat` (ADR 0034). Two objects
were judged differently.

A lock like that was passed over with a warning, like a lock whose tag does not verify. So an
operation ran beside a lock it could not read. A build where `int` has 32 bits passed over a held
exclusive lock whose `uid` was 3000000000 and pruned. A lock a Windows build wrote with a `uid`
of -1 no longer decodes since the ids have a range, and a prune beside it would delete what its
holder is writing.

A manifest like that was `ErrCorruptManifest`, the class of damage, although nothing had damaged
it, and a forget by id deleted it unread.

## Decision

A sealed JSON object whose tag verifies and that does not decode is `ErrUnsupportedFormat`, the
lock and the manifest included. Not decoding means: no valid JSON, a value of another type, a
number with a fraction or an exponent or outside its range, or data after the JSON value. One
rule holds for every object: a failed tag is damage, a verified tag over something the build does
not read is unsupported.

- Such a lock stops every operation that takes a lock, at once also under a lock wait, and
  `Locks`. It is never stale, because its `time` is not read. `Unlock` leaves it; only `Unlock`
  with `WithUnlockForce`, `ark unlock --force`, removes it, with every other lock.
- Such a manifest stops every operation that reads it. A `Forget` that names its id without a
  policy still deletes it unread, which is how it leaves the repository. A manifest refused for
  another reason, an unknown key or version, is not deleted that way. The version is judged first
  and the keys next, so a manifest that states another version or has an unknown key is refused
  for that, whatever else in it does not decode: what a later build stores there is unknown.
- Not an error class of its own for it, because a reader would do with it what it does with
  `ErrUnsupportedFormat`: stop.
- Not passing over such a lock any longer, because the lock may be held, and nothing tells a
  held one from a leftover.
- Not keeping `ErrCorruptManifest` for such a manifest, because the config, the key file, the
  master key and the features object already follow the one rule.

## Consequences

A lock nobody can read blocks the repository until a person runs the forced unlock. That is the
price of never pruning beside a lock that may be held; the error names the lock and the way out.

A check stops at a manifest that does not decode instead of listing it as a finding, as for every
unsupported object, and the command line reports it as an error, not with the exit code of a
failed verification.

`TestLockThatDoesNotDecodeStopsTheOperation` in `lockread_test.go` and
`TestManifestThatDoesNotDecodeIsUnsupported` in `unknown_test.go` pin both halves,
`TestLockNumberOutsideItsRangeDoesNotDecode` and `TestManifestNumberOutsideItsRangeDoesNotDecode`
in `numbers_internal_test.go` the numbers. `docs/format.md` states the rule under "What a reader
refuses" and "Reading locks".
