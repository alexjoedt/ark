# 0060: arkdocker has option types of its own

Status: accepted
Date: 2026-12-13

## Context

`Engine.BackupVolume` and `Engine.RestoreVolume` took only `...ark.BackupOption` and
`...ark.RestoreOption`. `Engine.DryRunVolume`, `NewVolumeSource` and `NewVolumeSink` took no
options, and `NewClient(dockerHost)` had none either, so the helper image and the logger were
reachable only through `Engine`. arkdocker cannot define values of ark's option types, so none of
these calls could grow an arkdocker setting after the API freeze of v1.1.0. Two backlog items need
one: excludes for a volume source and a per-container stop timeout. The user decided on
2026-12-13, with no deprecation shims.

## Decision

- `NewClient(dockerHost string, opts ...ClientOption)` with `WithClientHelperImage` and
  `WithClientLogger`. The names carry `Client` because `WithHelperImage` and `WithLogger` are
  Engine's `Option`. An empty image keeps `DefaultHelperImage`, a nil logger keeps the client
  silent.
- `Engine.BackupVolume(ctx, volume, opts ...BackupOption)`,
  `Engine.RestoreVolume(ctx, id, volume, opts ...RestoreOption)` and
  `Engine.DryRunVolume(ctx, id, target, opts ...DryRunOption)`. ark's options travel inside
  `WithBackupOptions(...ark.BackupOption)` and `WithRestoreOptions(...ark.RestoreOption)`.
- `NewVolumeSource(client, volume, opts ...SourceOption)` and
  `NewVolumeSink(client, volume, opts ...SinkOption)`.
- `DryRunOption`, `SourceOption` and `SinkOption` ship without a constructor. They exist so that
  an option can come later without a signature change.
- Engine's `Option` family stays. `New` hands its helper image and logger to its client through
  the client options.
- One option type per operation, as in ark.

Rejected options:

- Not a parameter struct per call, because ark uses functional options everywhere and a struct
  field added later reads differently from an option added later.
- Not one shared option type for every call, because an option that means nothing to a call
  would compile there.

## Consequences

- A caller of `BackupVolume` or `RestoreVolume` wraps ark's options once:
  `arkdocker.WithBackupOptions(ark.WithHost(host))`. `cmd/ark/docker.go` and
  `examples/dockervolume` do.
- A `Client` made without an Engine gets a helper image and a logger
  (`TestClientOptionsWithoutEngine`).
- `testdata/api/arkdocker.txt` pins the new signatures.
