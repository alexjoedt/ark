# 0043: A docker host is never ssh

Status: accepted
Date: 2026-12-04

## Context

The docs and the `docker-host` godoc showed `docker-host: ssh://admin@db1`, and the CLI help named
ssh as a remote form. The Docker client ark uses has no ssh connection helper and dials the
address as TCP, so such a profile failed with `lookup admin@127.0.0.1: no such host`, far from the
cause. The docker CLI reaches an ssh host by running `ssh ... docker system dial-stdio` on the
remote and using the process's pipes as the connection. Doing the same in ark means a new
dependency with a large module graph, or a dialer of our own over the system `ssh` binary with a
docker CLI required on the remote and a test that needs an ssh server.

The Docker SDK stays confined to `arkdocker`; `arkprofile` cannot import it and sees only the
address string.

## Decision

- Every entry point refuses an `ssh://` docker host with an error that names `unix://`, `npipe://`
  and `tcp://`: the profile key, `--docker-host`, `DOCKER_HOST` and `arkdocker.WithDockerHost`.
- Two places check it. `Profile.Validate` checks the string, so a bad profile exits 2.
  `arkdocker.NewClient` checks the argument and, when the argument is empty, `DOCKER_HOST`, which
  the Docker client would otherwise apply without telling. A bad flag or variable exits 1, as
  `--docker-host foo` does. `cmd/ark` calls `arkdocker.CheckDockerHost` before it opens the repository, so the address error is
  not hidden behind a repository or password error.
- Only `ssh://` is refused. Every other scheme still goes to the Docker client, with no allow
  list.
- A set `DOCKER_HOST=ssh://...` fails; it never falls back to the local socket.
- Not an ssh connection through the docker CLI's helper package, because of its dependency graph.
- Not a dialer of our own, because of the code to own and the ssh and docker CLI needed on both
  machines.
- No ssh tunnel is documented as a workaround: a tunnelled unix socket records the local hostname
  as the series host.

## Consequences

A profile that validated with an `ssh://` docker host before now fails to load. Adding an ssh
connection later is additive: it only lifts the refusal.

`TestNewClientRefusesSSH`, `TestDockerHostRefusesSSH` and the `ssh docker-host` case of
`TestValidate` pin the refusal.
