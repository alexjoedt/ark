# REST protocol

`arkrest.Handler` serves one repository's backend over HTTP, `arkrest.New` returns a backend that
reaches one, and `ark serve` is the handler in front of a local directory. This page is the whole
contract between the two ends, so that a server or a client in another version, or in another
program, can be built from it. The Go side is in [Backends](library/backends.md).

The protocol is `/v1`. It is a promise, like the [repository format](format.md): see
[The promise](#the-promise).

## Conventions

- All routes start at `/v1`, below the base URL the client was given. A handler mounted below a
  prefix, such as `/backups`, gets its requests with the prefix stripped.
- An object is named by its type and its name. The type is a namespace name of the
  [format](format.md), such as `snapshots` or `datapacks`; a name the server does not know is
  `unknown_type`. The name is the object name of the backend, percent-encoded in the path. It is not
  empty, does not start with `.` and holds no `/` or `\`, also not as `%2F` or `%5C`; otherwise the
  answer is `invalid_name`.
- A request may carry `Authorization: Bearer <token>`. The handler checks nothing: authentication is
  the job of whatever stands in front of it, and a 401 or 403 from there is
  [refused](#errors) for the client.
- A client sends `Accept-Encoding: identity`. A server never sends a redirect, and a client
  follows none.
- An answer is never cached (`Cache-Control: no-store`).

## Routes

| Method | Path | Success | Does |
|---|---|---|---|
| `PUT` | `/v1/objects/{type}/{name}` | 204 | Stores the body, in place of an object of that name. |
| `GET` | `/v1/objects/{type}/{name}` | 200 | Returns the whole object. |
| `GET` with `Range` | `/v1/objects/{type}/{name}` | 206 | Returns the bytes of the range. |
| `HEAD` | `/v1/objects/{type}/{name}` | 200 | Returns the size in `Content-Length`. |
| `DELETE` | `/v1/objects/{type}/{name}` | 204 | Deletes the object; one that is not there is 204 as well. |
| `GET` | `/v1/objects/{type}` | 200 | Lists the objects of a namespace, see [Listings](#listings). |
| `POST` | `/v1/sync` | 204 | Returns once the served backend wrote its data to stable storage. |
| `GET` | `/v1/empty` | 200 | Tells whether the served backend holds nothing, see [Empty](#empty). |
| `DELETE` | `/v1/leftovers/temp` | 200 | Removes the temporary files of cut-off writes, answers with a [listing](#listings) without entries. |
| `GET` | `/v1/leftovers/aside` | 200 | Lists the aside files a replacement left, paths in the [listing](#listings) form. |

A route answers a method it does not list with 405 `bad_method` and an `Allow` header, and a path
that is none of these with 404 `unknown_route`. Where the served backend lacks an operation
(`/v1/empty` and the two leftover routes), the answer is 501 `unsupported`.

### Objects

- `PUT` carries the whole object in the body. A request that is cut off stores nothing: the object
  that was there stays, or none exists.
- `GET` always has a `Content-Length`, and the connection is broken off when the body has another
  length, so a body that is cut never looks complete.
- A range is `Range: bytes=<first>-<last>` and nothing else: both ends, in decimal, `<last>` not
  below `<first>`. Anything else is 400 `bad_request`. One that ends past the object is 416
  `short_object`, never a short 206. The 206 answer has `Content-Range: bytes <first>-<last>/*`. A
  range of length 0 has no form; a client answers it from `HEAD`.

### Listings

A listing is `Content-Type: application/x-ndjson`: one JSON object per line, `{"name":"<name>",
"size":<bytes>}`, in no order. The last line is `{"end":true}`. A listing without it was cut and is
an error, however many lines it has. One that fails after its first line ends with
`{"error":"<code>"}` in place of the end line, with a code of the [errors](#errors) table; a failure
before the first line is an ordinary error answer.

An empty line means nothing and is skipped. A server sends one at least every 15 seconds while it
works, so that a proxy does not give up on a long walk. The `/v1/leftovers/aside` entries have a
path in `name`, in the form `<namespace>/[<shard>/].ark-old-<name>`, and `size` 0.

`DELETE /v1/leftovers/temp` answers like a listing without entries. The files are removed only when
its end line is there. Two kinds of files stay:

- Every file in the `locks` namespace. Other processes write their locks while a prune runs, and
  without its temporary file such a write fails.
- Every aside file (`.ark-old-<name>`), in any namespace. It may hold the only copy of an object.

A file the server may not remove, such as another user's, is kept and is no error.

### Sync

`POST /v1/sync` may carry an `Idempotency-Key`, the same for every attempt of one call. A storage may
report a lost write to one `Sync` only, and the next one succeeds. So that a client that lost the
answer never takes a lost write for a success, a server keeps these rules for attempts with the same
key:

- They run one at a time. A repeat waits until the running attempt is done, also when the connection
  of that one is gone.
- After an attempt failed, each repeat is answered 409 `permanent` and syncs nothing.
- An attempt that ended only because its request was cancelled or timed out is not remembered as
  failed. The next repeat syncs again, as it does after a success.

The lost write may also be one of another client, whose own `Sync` then succeeds. So the answer to a
`PUT`, a `DELETE` of an object, and a `Sync` carries `Ark-Rest-Failed-Syncs`, the number of `Sync`
calls of the storage that have failed so far. A server reads it before it makes the change, and lets
no `Sync` succeed before the failure of an earlier one is counted. When the number on a successful
`Sync` differs from the one on a change it should cover, the client treats the `Sync` as failed.

The number may start at 0 again when the server restarts, as it does in the handler. A client whose
last change came before the failure then does not learn of it. After a failed `Sync` in the log of
the server, stop the running operations before you restart the server, and start them over.

A server may forget old keys. The handler remembers the last 1024; a client repeats a call within
minutes.

### Empty

`GET /v1/empty` answers 200 with `{"empty":true}` or `{"empty":false}`.

## Headers

| Header | On | Meaning |
|---|---|---|
| `Ark-Rest` | every answer of the handler | The protocol version, `1`. |
| `Ark-Rest-Error` | every error answer | The [error code](#errors). A server must send it on a `HEAD` answer too, which has no body: a client takes a 404 without `not_found` for a failure, not for a missing object. |
| `Idempotency-Key` | request of `POST /v1/sync` | Names a `Sync`, see [Sync](#sync). |
| `Ark-Rest-Failed-Syncs` | answer to `PUT` and `DELETE` of an object and to `POST /v1/sync` | The number of failed `Sync` calls, see [Sync](#sync). |
| `Range` | request of `GET` | See [Objects](#objects). |
| `Content-Range` | 206 answer | `bytes <first>-<last>/*`. |

A client trusts no 2xx and no 404 without `Ark-Rest: 1`: a proxy's 404 is no missing object, and its
200 is no stored one. Only the code `not_found` ever means a missing object.

## Errors

The body of an error answer is one line of plain text for humans. It never holds the error text of
the served backend, which only the server's log has.

| Status | Code | Meaning |
|---|---|---|
| 400 | `bad_request` | The `Range` header is not in the form above. |
| 400 | `invalid_name` | The object name is not valid. |
| 400 | `unknown_type` | The server does not know the namespace. |
| 403 | `refused` | Reserved for a refusal by the handler itself. The handler sends none today. |
| 404 | `not_found` | The object does not exist. |
| 404 | `unknown_route` | The server has no such route. |
| 405 | `bad_method` | The route does not take the method. |
| 409 | `permanent` | The storage failed and a repeat would fail again: a missing permission, a read-only or broken disk, a failed `Sync`. |
| 416 | `short_object` | The range ends past the object. |
| 500 | `internal` | The request failed, the log of the server says why. |
| 501 | `unsupported` | The served backend does not have the operation. |

How a client reads an answer:

- 401 and 403 are a refusal, with or without the header, since a proxy in front may be the one that
  refuses. They are never a missing object and never repeated.
- A 3xx is an error. A client names the scheme and host of the target and follows nothing.
- 429 and every 5xx but 501 are temporary: a client repeats the request a few times with backoff.
  Every other answer is final.
- An answer of the handler (with `Ark-Rest: 1`) whose status and code the client does not know is an
  error that carries both. It counts by its status, so a code that a later version adds never turns
  into a missing object.

## The promise

`/v1` only gains additions, and a newer server keeps serving it. Within `/v1` a later version of the
protocol may add:

- routes, object types, methods on a route and error codes,
- headers and keys in the JSON objects of an answer,
- statuses that carry a new code.

It never changes what a route above does, never removes a route, status, code, header or key, and
never gives an existing route an answer it did not have. A client of `/v1` therefore ignores a
header or a JSON key it does not know and treats a code it does not know by its status, as under
[Errors](#errors). A server ignores the request headers and the query it does not know. A change
that breaks any of this is `/v2`, served beside `/v1`.

The page is bound to the handler by a test in the `arkrest` module: a route or a code that the page
lists and the handler does not have, or the other way round, fails it.
