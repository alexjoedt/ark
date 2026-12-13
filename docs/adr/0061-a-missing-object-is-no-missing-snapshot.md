# 0061: A missing object is no missing snapshot

Status: accepted
Date: 2026-12-13

## Context

`ErrNotFound` ("ark: snapshot not found") was three errors at once. Repository methods returned it
for an id no snapshot has, backends returned it for any object that is not stored, and
`ErrMissingChunk` and `ErrMissingTree` matched it under `errors.Is`. After a Restore,
`errors.Is(err, ark.ErrNotFound)` was true for a mistyped id and for data loss alike, and the CLI
had to check the missing chunk and tree first to exit 5 and not 4. The Backend godoc named the
error only for `GetRange`, while arktest required it of `Get` and `Stat` too. The names cannot
change after the API freeze of v1.1.0. The user decided on 2026-12-13, with no deprecation shim.

## Decision

- `ErrObjectNotFound` is new. `Get`, `Stat` and `GetRange` of every Backend return an error
  wrapping it for an object that is not stored. The Backend godoc states it for all three, and
  arktest requires it of all three.
- `ErrNotFound` is renamed `ErrSnapshotNotFound` and means a snapshot only: no snapshot has the id,
  or none starts with the prefix. A manifest that is gone by the time it is read fails with it too.
- `ErrMissingChunk` and `ErrMissingTree` are plain sentinels. They match neither
  `ErrSnapshotNotFound` nor `ErrObjectNotFound`.

Rejected options:

- Not one sentinel for backends and snapshots with only the link from the missing chunk and tree
  dropped, because a bare `ErrNotFound` beside an object error of its own reads as either.
- Not a shim that keeps `ErrNotFound` as an alias, because nothing is released against it.

## Consequences

- A third-party Backend returns `ark.ErrObjectNotFound`; `arktest.RunBackendTests` fails one that
  returns anything else for a missing object. None is released.
- The CLI's exit mapping gives 4 for an unknown id and 5 for a missing chunk or tree in any order
  of its checks (`TestNotFoundSentinelsAreDisjoint`).
- Restore, Export and Verify of a snapshot that misses a chunk tell the loss from an unknown id
  under `errors.Is` alone (`TestDataLossIsNoUnknownSnapshot`).
- `testdata/api/ark.txt` pins the new sentinels.
