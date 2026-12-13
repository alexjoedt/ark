# 0062: Close stops the calls in progress

Status: accepted
Date: 2026-12-13

## Context

`Repository.Close` closed the codec and the backend while calls could still run. A backup racing
`Close` wrote its packs and failed at the sync with `syncfs: bad file descriptor`, and a read
used the closed decoder and failed with `ErrUnsupportedFormat`. An embedding server closes its
Repository while jobs may run. `Close` takes no context, so it cannot be bounded by its caller.
The user decided on 2026-12-13.

## Decision

- `Close` marks the Repository closed, cancels the context of every call in progress, closes the
  open Readers as `Reader.Close` does, waits until the calls have returned, then closes codec and
  backend. A stopped call returns an error wrapping `context.Canceled` or `fs.ErrClosed`.
- Every call after `Close`, on the Repository, its Readers and their file systems, returns an
  error wrapping `fs.ErrClosed`. A second `Close` returns nil. No new sentinel.
- A `Reader.Walk` counts as a call of the Repository, so `Close` waits for its `fn` to return.
- `Close` from a callback of a running call (a Source, a Sink, a progress observer, a Walk's `fn`)
  waits on itself. The godoc forbids it.

Rejected options:

- Not waiting without cancelling, because `Close` has no context and would block for the length
  of a backup.
- Not cancelling and returning at once, because the stopped call would still use the closed
  backend, which is the original failure.
- Not failing `Close` while a Reader is open, because a server shutting down has no one to close
  the Reader for it.

## Consequences

- A backup stopped by `Close` stores no snapshot and leaves a repository that passes `Check`; its
  work since the last index flush is lost (`TestCloseDuringBackupStopsIt`).
- `TestCloseDuringRestoreStopsIt` and `TestCloseWithAnOpenReaderStopsIt` pin the wait;
  `TestCallsAfterCloseFailClosed` covers every exported method after `Close`.
- `Close` may now block for as long as a call needs to notice its cancellation, which includes
  the cleanup a cancelled backup runs.
- Calls after `Close` and `Close` during a call behave differently than in v1.1.0, which the
  release notes say.
