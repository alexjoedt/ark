# 0070: A rest location is rest: and an HTTP URL

Status: accepted
Date: 2026-12-17

## Context

The location string is CLI and profile contract and cannot change once released.
[0066](0066-an-s3-location-is-s3-and-an-http-url.md) gave `s3:` its form, and `rest:` is the
second location that is an HTTP URL. The repository password never goes into a location, and the
bearer token of a server is a secret of the same kind. The user decided on 2026-12-16.

## Decision

- One form: `rest:https://host[:port][/path]`, and `rest:http://` for plain HTTP to any host; the
  scheme is the explicit choice. The path is the base URL the handler is mounted at.
- The path may be empty. One trailing slash is tolerated; an empty segment (`//`), `.` and `..`,
  also escaped as `%2e`, and a raw control character are refused, never cleaned.
- No query parameter: any `?` or `#` is refused. A user or password is refused, and no error
  holds the location.
- The token comes from the environment variable `ARK_REST_TOKEN`, read by `arkrest.Open`; without
  one the client sends none. It is no part of the location, of a profile or of a flag.
- `arkrest.CheckLocation` parses the form; `arkuri` routes on the scheme name only
  ([0065](0065-arkuri-opens-other-schemes-through-a-registry.md)), and `arkrest` does not import
  `arkuri`.

Rejected options:

- Not `rest://host/path`, because the scheme after `rest:` states whether the wire is encrypted.
- Not the token in the location (`rest:https://token@host`), because locations appear in logs,
  profiles and error messages.
- Not `path.Clean` on the path, because a cleaned path can name another place than the one written.

## Consequences

- A token that is not an environment variable of the run is not possible; a program that embeds
  the library sets `Config.Token` through `arkrest.New`.
- Adding a query parameter later is an addition: today every `?` is refused.
