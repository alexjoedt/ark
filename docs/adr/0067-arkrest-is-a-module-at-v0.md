# 0067: arkrest is a module of its own at v0

Status: accepted
Date: 2026-12-15

## Context

A host that backs up to remote storage needs that storage's credentials, and whoever holds them
reaches the whole store. A service between the hosts and the storage needs a client backend and a
server that speak one protocol. The exported API of ark is frozen since v1.1.0: what goes into the
root module can never change again, and no program has used the new API yet. The user decided on
2026-12-15.

## Decision

- `github.com/alexjoedt/ark/arkrest` is a module in this repository with both ends of the
  protocol. It starts at v0 with a version of its own and goes to v1 once a program outside this
  repository has used it.
- It requires ark and the standard library, nothing else.
- The server is `arkrest.Handler`, an `http.Handler` over any `ark.Backend`, for one repository.
  The `http.Server`, TLS, timeouts and authentication belong to the caller. The handler never
  needs the repository password.
- The v0 covers the Go API only. The wire protocol is a promise from the first release, see
  [0068](0068-the-rest-protocol-trusts-only-marked-answers.md).

Rejected options:

- Not a package of the root module, because it would freeze with its first release. It has no
  dependency that asks for a module; the version line is the only reason.
- Not a repository of its own, because client and handler are one contract with
  `ark.Backend` and its suite, and `cmd/ark` needs the client.
- Not a `Server` type, because it can be added later and never removed.
- Not tokens, users or several repositories inside the handler, because the caller's own
  middleware does that, and a client certificate is one of the ways.

## Consequences

- Whoever mounts the handler without a check in front of it gives every client the right to
  delete the repository. The package documentation says so.
- A release tags `arkrest` apart from the version the other modules share.
- `TestModuleRequiresOnlyArk` fails when the module gains a dependency.
