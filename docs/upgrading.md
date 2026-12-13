# Upgrading from v0.5.0

`v1.1.0` is the first stable release: from it on, the Go API and the CLI keep the promise in
[Versioning](versioning.md#from-v1-1-0). This page lists every change since `v0.5.0` that can break
a program or a script, and what to write instead.

The repository format didn't change. `v0.5.0` and `v1.1.0` open each other's repositories, so there
is nothing to migrate. A repository of `v0.4.1` or earlier still doesn't open, see
[Which build reads which repository](versioning.md#which-build-reads-which-repository).

The Go minimum rose from 1.27.4 to 1.27.5, the release that fixes GO-2026-7038 in `encoding/json`.
A Go older than 1.27.5 fetches the newer toolchain or refuses to build, depending on
`GOTOOLCHAIN`.

## Library

### Removed and renamed

| Package | Before | Write instead |
|---|---|---|
| `ark` | `ErrNotFound` | `ark.ErrSnapshotNotFound` for an unknown snapshot; a backend returns `ark.ErrObjectNotFound` |
| `ark` | `WithForce` | `ark.WithUnlockForce` |
| `ark` | `SnapshotFS.DebugNode` | nothing; `ark debug node` prints the dump |
| `ark` | the package `github.com/alexjoedt/ark/chunker` and its `Config` | `ark.ChunkerConfig` with `Min`, `Avg` and `Max`, passed to `ark.WithChunkerConfig` |
| `arkdocker` | `Client.GetVolume`, `Client.GetContainer` | `arkdocker.Client.Volume`, `arkdocker.Client.Container` |
| `arkdocker` | `Engine.GetVolume`, `Engine.ListVolumes` | `arkdocker.Engine.Client`, then `Volume` or `ListVolumes` |
| `arkdocker` | `Config` | the options of `arkdocker.New` |
| `arklocal` | `Backend.BasePath` | the path you passed to `arklocal.New` |
| `arkprofile` | `IsSSHDockerHost` | a test for the `ssh://` prefix of the address |
| `arktest` | `Entry` | nothing |

### Signatures

| Before | Write instead |
|---|---|
| `arksftp.New(cfg)` | `arksftp.New(ctx, cfg)`; the context bounds the dial and the SSH handshake |
| `engine.BackupVolume(ctx, volume, opts...)` with `ark` options | `engine.BackupVolume(ctx, volume, arkdocker.WithBackupOptions(opts...))` |
| `engine.RestoreVolume(ctx, id, volume, opts...)` with `ark` options | `engine.RestoreVolume(ctx, id, volume, arkdocker.WithRestoreOptions(opts...))` |
| an `int` from the counts of `ark.PruneResult`, `ark.VerifyResult`, `ark.CheckResult`, `ark.RebuildIndexResult` and `ark.RepositoryInfo`, and from the first result of `ark.Repository.Unlock` | an `int64` |

These functions gained a trailing variadic option parameter: `ark.Repository.Verify`,
`ark.Repository.Export`, `ark.Repository.Import`, `ark.Repository.RebuildIndex`,
`ark.Repository.Walk`, `ark.Repository.OpenReader`, `ark.Repository.ChangePassword`,
`ark.NewStreamSource`, `ark.NewStreamSink`, `arkfind.Find`, `arkfs.NewSink`, `arklocal.New`,
`arkuri.Open`, `arkdocker.NewClient`, `arkdocker.NewVolumeSource`, `arkdocker.NewVolumeSink`,
`arkdocker.Engine.DryRunVolume`, `arktest.RunBackendTests`, `arktest.RunSourceSinkTests` and
`arktest.RunStreamTests`. A call compiles unchanged. A function value of the old type doesn't; wrap
the call in a function literal instead. The same goes for an interface of your own that lists one of
these methods with its old parameters: `*ark.Repository` and `*arkdocker.Engine` no longer satisfy
it. Add the option parameter to the interface's method.

### Behavior

- `errors.Is` no longer matches `ark.ErrMissingChunk` or `ark.ErrMissingTree` against a
  not-found error. Test for the two sentinels themselves.
- A file or directory the source may not read no longer fails the backup. It is left out, listed in
  `ark.Snapshot.Warnings` and counted in `ark.SnapshotStats.Warnings`; check them after
  `ark.Repository.Backup`. A backup that leaves out entries and keeps no file fails and stores
  nothing.
- `ark.Repository.Restore` returns `ark.ErrPathNotFound` before it opens the sink when a path of
  `ark.WithRestorePaths` matches no entry.
- Metadata a sink could not set, such as a mode, times, an extended attribute or an owner, no longer
  passes unseen: the restore lists it in `ark.RestoreResult.Warnings`.
- Without root, the `arkfs` sink makes no `chown` for a foreign owner and leaves out the extended
  attributes only root writes (`security.*`, `trusted.*`). An entry keeps setuid and setgid only
  when it ends up with its stored owner and group.
- With `ark.WithCheckReadPacks`, a pack that fails to read for an I/O error is no damage: it is
  listed in `ark.CheckResult.Unread` and the check goes on.
- `arkdocker.WithStopTimeout(0)` kills the containers at once. Leave the option out to keep the 30
  second default.

### Writing a backend, source or sink

- A backend returns an error that wraps `ark.ErrObjectNotFound` for an absent object from `Get`,
  `Stat` and `GetRange`.
- A sink receives the root directory with the path `.`, no longer `./`.
- A source reports an entry it can't read in band: the walk callback gets the path and an open that
  returns an error wrapping `ark.ErrEntryUnreadable`. An open of a directory or a link that returns
  a reader now fails the backup.
- A sink may return an error that wraps `ark.ErrEntryMetadata` from `Receive`, or join such errors
  from `Close`, for metadata it could not set. The restore counts the entry as restored and lists
  the error as a warning.

## CLI

### Removed flags and commands

The names below exit 2 as unknown. In `v0.5.0` they were hidden and named their replacement.

| Before | Write instead |
|---|---|
| `ark --docker-socket` | `ark docker --docker-host` |
| `ark --stop-timeout` | `ark docker backup --stop-timeout`, `ark docker restore --stop-timeout` |
| `ark snapshots --volume`, `ark forget --volume` | `--source` |
| `ark forget --until` | `--keep-within` |
| `--force` of `forget`, `prune`, `restore` and `docker restore` | `--yes` |
| `ark restore --to` | `ark docker restore <id> [volume]` |
| `ark volumes` | `ark docker volumes` |

### Stop timeout

`ark docker backup --stop-timeout 0` and `ark docker restore --stop-timeout 0` kill the containers
at once. `v0.5.0` read 0 as unset and gave them 30 seconds. Leave the flag out to keep the 30
second default.

### JSON output

| Command | Before | Now |
|---|---|---|
| `ark info --json` | `stored.datapacks`, `stored.treepacks` | `stored.data_packs`, `stored.tree_packs` |
| `ark ls --json`, `ark restore --dry-run --json` | `mode` is a decimal number | `mode` is an octal string of at least four digits, such as `"0755"` |
| `ark version --json` | `version` without a leading `v` in a release build | `version` starts with `v`; the new key `format` is the repository format version |
| `ark check --json` | a pack `--read-packs` couldn't read is in `errors` | the pack is in the new key `unread` |

### Exit codes

| Case | Before | Now |
|---|---|---|
| `backup` meets a file or directory it may not read | 1, no snapshot | 7, the snapshot is stored without the entry |
| `restore` or `docker restore` skips an entry or can't set all of its metadata | 0 | 7 |
| `check --read-packs` can't read a pack for an I/O error | 5 | 1, or 5 when it also finds damage |
| a path of `ls` or `restore --path` matches nothing | 0 | 4 |
| a text command can't write to stdout, such as to a full device | 0 | 1 |
| a positional argument to a command that takes none | ignored | 2 |
| `--type` other than `file`, `docker-volume` or `stream`, `snapshots --last` below 0 | listed nothing or everything | 2 |
| `--concurrency` below 1, a negative `--lock-wait` or `--stop-timeout`, an empty `--tag`, and the same values as profile keys | taken | 2 |
| a repository location ark can't use, such as an unknown scheme or query parameter | 1 | 2 |
| `ark help` with an unknown topic | 3 | 2 |

Treat every non-zero code you don't handle as a failure; see [Exit codes](cli/index.md#exit-codes).

### Env file

The [env file](cli/index.md#env-file) has a syntax of its own. `$` is literal, so
`ARK_PASSWORD=p$HOME` is the password `p$HOME`, where `v0.5.0` expanded `$HOME`. Quotes are
dropped and escape nothing. A `#` is part of the value, so `KEY=value # note` sets `value # note`,
where `v0.5.0` cut an unquoted value at a space followed by `#`. Remove trailing comments. A malformed line or a repeated key exits 2. Write each value as it
is, without escapes.

### Text output

Text output was never inside a promise and stays outside it. These changes can still break a
script that reads it: `ark ls -l` starts each line with the entry type (`d`, `l`, `p`, `c`, `b`,
`-`, `?`), `ark snapshots` has a `WARN` column, and `ark version` prints the version with a leading
`v`. Read `--json` instead.
