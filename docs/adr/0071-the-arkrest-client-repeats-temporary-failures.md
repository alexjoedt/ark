# 0071: The arkrest client repeats temporary failures with fixed numbers

Status: accepted
Date: 2026-12-17

## Context

One dropped connection must not fail a backup of hours. `ark serve` and programs that embed the
handler are restarted from outside when they lose their storage, and `arksftp` can take 15 s and
more to notice a lost connection. The client already holds each object and each answer whole in
memory ([0069](0069-the-arkrest-client-buffers-and-uses-the-callers-http-client.md)). The user
decided on 2026-12-16.

A repeat is not harmless everywhere. Linux reports the loss of written data to one `syncfs` only, so
the next one succeeds. A server whose host lost power forgets objects it has acknowledged. A host
that slept may send a change under a lock that others have taken over.

## Decision

- The client sends a request again after a connection error, an answer that was cut off, a 429 and
  every 5xx but 501, with or without the mark of the handler. A refusal, a redirect, a missing
  object, an invalid name and every other answer are final.
- Ten attempts in all. The pauses double from 500 ms up to 15 s, and each loses up to a tenth at
  random: about 75 s of waiting, to which the attempts add their own time.
- Five attempts, about 8 s of waiting, until the client has had one answer with the `Ark-Rest`
  header, so that a wrong address fails soon. An `internal` error counts as an answer. Until then no
  attempt starts more than 10 s after the first, because an address that drops packets takes the
  whole dial timeout.
- The handler answers a failed `Sync`, and a failure that stays until somebody repairs the storage
  (no permission, a read-only or a broken disk), with 409 `permanent`, which the client does not
  repeat. All attempts of one `Sync` carry the same `Idempotency-Key`, and the handler answers a
  repeat of a failed one with the failure.
- The handler counts the failed `Sync` calls of the served backend and sends the count with each
  `PUT`, `DELETE` and `Sync`. All clients share one backend, so the one `syncfs` that reports a lost
  write may belong to another client. Another count than at a change fails this and every later
  `Sync` of the same `arkrest.Backend`.
- The client remembers the size of each object the server acknowledged since the last `Sync`, and
  each one it deleted, locks and deleted packs aside. When it had to connect anew or a request
  failed meanwhile, it compares them with a HEAD each after the `Sync`. A difference fails this and
  every later `Sync` of the same `arkrest.Backend`, since it cannot tell which operation lost
  something.
- Both end once the client deletes the last lock it stored, whether that `DELETE` succeeds or not.
  Every operation that made a change is over then, and one that was cancelled leaves changes no
  `Sync` follows. A prune from another host may delete such an object later, which is no loss.
- A `Put` or `Delete` is not sent again once the host slept for 5 minutes or more since the first
  attempt, by the wall clock against the monotonic one. `net/http` must not repeat them on its own
  for the same reason.
- A listing without its end line and a range with too few bytes count as cut. `List` calls its
  function only for an answer that is whole, and the error of that function ends the call.
- A done context ends the pause at once. The error then wraps the one of the context and the last
  failure.
- The numbers are constants. There is no option and no `Retry-After`.

Rejected options:

- Not five attempts for every call, because 8 s do not outlast the restart of a server that has
  lost its storage.
- Not handing a cut body of `Get` to the reader, because the core reads indexes, manifests and
  keys whole and would fail the operation.
- Not a boot ID of the server in place of the HEAD requests, because a served store that keeps its
  objects elsewhere would fail a backup whose server moved to another host.
- Not a new `arkrest.Backend` after each failure, because a long-running program would have to know
  that a cancelled backup can fail every later one.
- Not a rule of its own for the refresh of a lock, because the core already bounds it with a
  context.

## Consequences

- A failure of the served backend that stays and that the handler does not know as such, a full disk
  or a refusal by an S3 store for two, takes more than a minute to reach the caller, and `Prune`
  meets it once per object.
- A handler that is restarted between a failed `Sync` and the repeat for its lost answer no longer
  knows of the failure. A proxy that reconnects to a restarted server without a failed request hides
  the restart from the client.
- The count of the failed `Sync` calls starts at 0 again with the handler. A client that changed
  nothing between a failure and a restart takes its next `Sync` for a success, although the failed
  one may have lost its data: the HEAD requests compare sizes only. Once a `Sync` has failed, a
  restart can also fail the `Sync` of a client that lost nothing. An ID of the process beside the
  count would close the gap, but every restart would then fail the running operations.
- A program that always holds a lock, through an open `Reader` or backups that overlap without a
  gap, never reaches the point where the changes are forgotten. It has to open a new
  `arkrest.Backend` after such a failure.
- A certificate the client does not trust is a connection error as well and fails after the five
  attempts.
- `TestBackupThroughAFaultyProxy`, `TestClientOutlastsARestart`,
  `TestClientRepeatsOnlyTemporaryFailures`, `TestClientRepeatsACutAnswer`,
  `TestClientGivesUpOnAnAddressThatDropsPackets`, `TestClientRepeatsNoChangeAfterASuspend`,
  `TestClientRepeatsNoPermanentFailure`, `TestFailedSyncStaysFailed`,
  `TestFailedSyncFailsTheOtherClients`, `TestEndOfAnOperationForgetsItsChanges`,
  `TestSyncFindsWhatACrashTookBack` and `TestDoneContextEndsTheWaiting` pin the decision.
