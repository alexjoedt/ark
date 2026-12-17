# 0072: ark serve serves one local directory behind one token

Status: accepted
Date: 2026-12-17

## Context

A `rest:` location needs a server. A program of its own can mount `arkrest.Handler`, but a user of
the CLI has no such program. [0016](0016-drop-the-web-ui.md) removed an earlier `ark serve`, a web
UI with a scheduler and a login; this command shares only the name. Flags, output and exit codes
cannot change once released. The user decided on 2026-12-16.

## Decision

- `ark serve` is a command of `ark`. It serves the local directory of `--repo` through `arklocal`
  and refuses every other location with exit 2. It opens no repository and asks for no password.
- A missing directory is an error and is not created, as in `arklocal.New`: an unmounted volume must
  not fill the root disk. An empty one is served, so `ark init` works over `rest:`.
- One token, from `--token-file` or `ARK_REST_TOKEN`. Without one it refuses to start unless
  `--insecure-no-auth` is given. The check stands in front of the handler and compares SHA-256 sums
  in constant time.
- Plain HTTP on `:8000` by default, as restic's rest-server. `--tls-cert` with `--tls-key` turns on
  TLS 1.2 or later. A token over plain HTTP beyond loopback gives a warning at the start.
- 10 s for the headers of a request, 2 min for an idle connection, no limit for a body.

Rejected options:

- Not a binary of its own, because it would need its own release, install path and documentation for
  one command.
- Not SFTP, S3 or REST behind `ark serve`, because a lost connection and a missing bucket would need
  rules of their own; a program that mounts the handler has them anyway.
- Not TLS by default, because objects are sealed before they leave the client and many servers stand
  behind a proxy that ends TLS. Only the token is readable, hence the warning.
- Not a flag for the token itself, because it would show in the process list.
- Not a time limit for bodies, because a pack on a slow line takes minutes.

## Consequences

- Whoever has the token can delete the repository; there are no users, roles or quotas.
- A request without the right token leaves one line with the address of the client and nothing else
  the client chose. `--verbose` logs every request behind the token check; the line comes from the
  command and not from `arkrest`, so a program that embeds the handler decides on its own log
  (amended 2026-12-17, this ADR first said "there is no access log").
- A new certificate or token needs a restart.
- A directory that is unmounted or replaced while it is served fails every write, because `arklocal`
  compares the path with the directory it opened before each Put, Delete and Sync. It does so too
  before it calls an object or a namespace missing.
- A log reader that goes away does not stop the server, unlike every other command.
- Tests: `serve_test.go`.
