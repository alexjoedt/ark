# 0071: The arkrest client repeats temporary failures with fixed numbers

Status: accepted
Date: 2026-12-17

## Context

One dropped connection must not fail a backup of hours. `ark serve` and programs that embed the
handler are restarted from outside when they lose their storage, and `arksftp` can take 15 s and
more to notice a lost connection. `Put`, `Delete` and `Sync` may be repeated by the contract of
`ark.Backend`, and the client already holds each object and each answer whole in memory
([0069](0069-the-arkrest-client-buffers-and-uses-the-callers-http-client.md)). The user decided on
2026-12-16.

## Decision

- The client sends a request again after a connection error, an answer that was cut off, a 429 and
  every 5xx but 501, with or without the mark of the handler. A refusal, a redirect, a missing
  object, an invalid name and every other answer are final.
- Ten attempts in all. The pauses double from 500 ms up to 15 s, and each loses up to a tenth at
  random: about 75 s of waiting.
- Five attempts, about 8 s of waiting, until the client has had one answer with the `Ark-Rest`
  header, so that a wrong address fails soon. An `internal` error counts as an answer.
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
- Not a rule of its own for the refresh of a lock, because the core already bounds it with a
  context.

## Consequences

- A failure of the served backend that stays, such as a full disk, takes more than a minute to
  reach the caller.
- A certificate the client does not trust is a connection error as well and fails after the five
  attempts.
- `TestBackupThroughAFaultyProxy`, `TestClientOutlastsARestart`,
  `TestClientRepeatsOnlyTemporaryFailures`, `TestClientRepeatsACutAnswer` and
  `TestDoneContextEndsTheWaiting` pin the decision.
