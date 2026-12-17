# 0068: The REST protocol trusts only marked answers

Status: accepted
Date: 2026-12-16

## Context

Client and server of `arkrest` run on different machines and are upgraded apart, so the protocol
cannot change once released. The dangerous failures of a backend over HTTP look like an answer: a
proxy's 404 read as a missing object, its 200 read as a stored one, half a listing taken for the
whole. Each can end in deleted packs or a second `ark init`. The user decided on 2026-12-16.

## Decision

- Objects are at `/v1/objects/{type}/{name}` with PUT, GET, HEAD and DELETE, `{type}` being the
  namespace name of `docs/format.md`. A listing is GET `/v1/objects/{type}`, the durability
  barrier POST `/v1/sync`. `/v1` only gains additions, and a newer server keeps serving it.
- Every answer carries `Ark-Rest: 1`, every error also `Ark-Rest-Error: <code>`. A client trusts
  no 2xx and no 404 without them. Only the code `not_found` means a missing object. The codes are
  `invalid_name`, `unknown_type` and `bad_request` (400), `refused` (403, reserved), `not_found`
  and `unknown_route` (404), `bad_method` (405), `permanent` (409), `short_object` (416),
  `internal` (500) and `unsupported` (501). `permanent` is a failure of the served backend that a
  repeat would meet again, so it is no 5xx. A code the client does not know counts by its status.
- The body of an error is one line of plain text for humans. It never holds the error text of the
  served backend, which goes to the log of the server.
- A range is `Range: bytes=<first>-<last>` and nothing else. One that ends past the object is 416,
  never a short 206. The handler compares it with the size before it says so, because a store whose
  answer was cut fails with the same error, and a client reads 416 as a damaged pack.
- A listing is one JSON object per line with `name` and `size`, and `{"end":true}` as its last
  line. Without that line it was cut. One that fails after its start ends with `{"error":"<code>"}`
  instead. Empty lines between them mean nothing: the handler sends one
  every 15 seconds, so that a proxy does not give up on a long walk of the served backend.
- DELETE `/v1/leftovers/temp` answers 200 with a listing that has no entry. The files are removed
  only when its last line is there.
- GET `/v1/leftovers/aside` is a listing of paths. A client takes one only in the form
  `<namespace>/[<shard>/].ark-old-<name>`, of letters, digits, `.`, `_` and `-`, because it ends up
  in a shell command that `Check` proposes.
- A POST `/v1/sync` may carry an `Idempotency-Key`, the same for every attempt. Once such a `Sync`
  has failed, each repeat gets 409 as well.
- A GET of an object always has a `Content-Length`. The handler asks the served backend for the
  size first and breaks the connection off when the content has another length. An object of less
  than 2 MiB is read whole before the answer starts and gets the length that was read, because a
  lock is replaced in place with another size.
- The handler answers in no case with a redirect, and a client follows none: it fails with the
  scheme and host of the target, or with neither when the target is no valid URL.
- A 401 or 403 is `arkrest.ErrRefused` for a client, with or without the header, because a proxy in
  front of the handler may be the one that refuses.

Rejected options:

- Not the code in a JSON body, because the answer to a HEAD has no body.
- Not the header on a 404 only, because a proxy's 200 would then read as a stored object.
- Not one JSON array with a length for a listing, because the server had to collect it first.
- Not restic's REST protocol, because it has no place for `Sync`, the namespaces of ark or the
  leftovers of a cut off write.
- Not `http.ServeMux` inside the handler, because it answers an unknown route, a wrong method and
  a path with `..` itself, without the header and the last one with a redirect.
- Not a chunked body for an object, because its end gets lost behind a proxy that speaks HTTP/1.0
  to the server, and a cut object would look complete. It costs one `Stat` per `Get`.

## Consequences

- A proxy has to pass the two headers on, as it does by default. It needs a read timeout above 15
  seconds, and one that outlasts a `Sync`, whose answer is silent until it is done.
- A GET of a whole object costs the served backend two calls. Packs are read by ranges, which
  cost one.
- `TestHandlerRoutes`, `TestHandlerRefusesBeforeTheBackend`,
  `TestHandlerKeepsTheBackendsErrorToItself`, `TestHandlerListingThatFailsMidwayHasNoEndLine`,
  `TestHandlerRangeOfACutAnswerIsNoShortObject`, `TestHandlerServesASmallObjectReplacedMeanwhile`,
  `TestHandlerIsNotSilentDuringAWalk` and `TestHandlerBreaksOffAnIncompleteObject` pin the server side.
- `TestClientTakesNoForeignAnswer`, `TestClientFollowsNoRedirect`,
  `TestClientCutAnswerIsNoShortObject`, `TestCutRemovalIsAnError`,
  `TestListAsidePassesNoOtherPath`, `TestRepositoryAtAWrongBaseURL` and
  `TestPruneWithACutListingDeletesNothing` pin the client side.
