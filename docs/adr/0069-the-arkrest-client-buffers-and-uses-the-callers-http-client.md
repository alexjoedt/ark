# 0069: The arkrest client buffers objects and uses the caller's HTTP client

Status: accepted
Date: 2026-12-16

## Context

The client half of `arkrest` implements `ark.Backend` with requests to the handler. `Put` gets a
reader without a length and must not read it after it returned, while `net/http` may still hold a
request body after a cancel. Programs authenticate in different ways: one sends a token, another
uses client certificates. The user decided on 2026-12-16.

## Decision

- `arkrest.New(Config)` takes a base URL, an optional `*http.Client` and an optional bearer token.
  It sends no request, as in `arks3`.
- The backend works on a copy of the caller's client whose redirect policy is replaced: a redirect
  is an answer, not a detour, so the token never reaches another host. Everything else of that
  client stays the caller's, also its connections on `Close`.
- Without a client the backend makes its own transport: one connection per request over HTTP/1.1,
  up to 256 of them kept idle, TCP keep-alive with three misses at 15 s and no response timeout.
- `Put` reads the object into memory and sends it with its length. Every answer is read to its end
  before the method returns: `Get` hands out a reader over memory, and `List` calls its function
  only once the end line has arrived.
- `io.ErrUnexpectedEOF` from `GetRange` comes from the code `short_object` or from a size, never
  from a connection that was cut. The core takes it for a damaged pack.

Rejected options:

- Not the default transport of Go, because it keeps two idle connections per host, and a core that
  runs many operations at once would open a new one for most requests.
- Not HTTP/2 in the own transport, because all operations would share one connection and fail
  with it. A caller's client may use it.
- Not a streamed `Get`, because a body that breaks off could not be requested again without the
  caller seeing it. The core reads whole objects into memory anyway and packs by ranges.

## Consequences

- A `Put` holds a second copy of the object in memory, as in `arks3`
  ([0064](0064-arks3-buffers-an-object-and-uploads-it-with-one-put.md)).
- A `Timeout` on the caller's client also ends a long `Sync`.
- `TestConformance`, `TestConformanceMutualTLS`, `TestClientToken`, `TestClientConnections` and
  `TestClientCutAnswerIsNoShortObject` pin the decision.
