# Library

ark is a Go library first. The `ark` command is one program built on it, and your program can use
the same packages: open a repository, back up a directory, a Docker volume, or a stream, restore
it, and apply a retention policy.

This page gets you to a first backup and gives you the map. The pages after it go into one topic
each:

- [Backends](library/backends.md): where a repository lives, and how to write your own backend.
- [Sources and sinks](library/sources-and-sinks.md): what a backup reads and a restore writes, and
  how to write your own.
- [Forget policies](library/forget.md): retention from Go.
- [Profiles](library/profiles.md): the CLI's profile format as a package.
- [Progress and logging](library/observing.md): progress events, lock events, logs, and backend
  statistics.

The full API is on [pkg.go.dev](https://pkg.go.dev/github.com/alexjoedt/ark).

## Install

```bash
go get github.com/alexjoedt/ark
go get github.com/alexjoedt/ark/arkdocker   # only for Docker volumes
go get github.com/alexjoedt/ark/arks3       # only for S3
go get github.com/alexjoedt/ark/arkrest     # only for a repository over HTTP
```

ark ships as five modules, so the Docker SDK and the S3 client stay out of programs that don't need
them:

| Module | Holds |
|---|---|
| `github.com/alexjoedt/ark` | the core package `ark`, the backends, `arkfs`, `arkprofile`, `arkfind`, `arkglob`, and `arktest` |
| `github.com/alexjoedt/ark/arkdocker` | Docker volumes |
| `github.com/alexjoedt/ark/arks3` | the S3 backend |
| `github.com/alexjoedt/ark/arkrest` | the HTTP client backend and the handler that serves one, at v0 |
| `github.com/alexjoedt/ark/cmd/ark` | the `ark` binary, see [CLI](cli/index.md) |

## Back up and restore a directory

```go
if err := os.MkdirAll("/srv/ark", 0o700); err != nil {
	return err
}
b, err := arklocal.New("/srv/ark")
if err != nil {
	return err
}
pw := ark.NewPassword(os.Getenv("ARK_PASSWORD"))
if err := ark.Init(ctx, b, pw); err != nil && !errors.Is(err, ark.ErrAlreadyInitialized) {
	return err
}
repo, err := ark.Open(ctx, b, pw)
if err != nil {
	return err
}
defer repo.Close()

snap, err := arkfs.Backup(ctx, repo, "/home/me/docs", ark.WithTags("daily"))
if err != nil {
	return err
}
_, err = arkfs.Restore(ctx, repo, snap.ID, "/tmp/docs")
```

Three steps:

1. **Pick a backend.** A backend is where the repository lives. `arklocal` is a local directory.
2. **Create and open the repository.** `ark.Init` creates it once, `ark.Open` opens it.
3. **Back up and restore.** `arkfs.Backup` reads a directory or one file, `arkfs.Restore` writes
   it back.

`Init` and `Open` are separate on purpose:

- `Init` on an existing repository fails with `ark.ErrAlreadyInitialized`. A program that runs
  every day can call `Init` each time, as above, and let the first run create the repository.
- `Open` never creates a repository, and `arklocal.New` never creates a directory. A mistyped path
  fails instead of quietly starting a second repository: `arklocal.New` returns an error that wraps
  `fs.ErrNotExist` for a missing directory, and `Open` returns `ark.ErrNotInitialized` for a
  directory without a repository.

Creating the directory and calling `Init` on every run, as above, gives that protection up. With
the volume for `/srv/ark` not mounted, the program starts a new repository on the disk underneath.
For a repository on a mounted volume, call `os.MkdirAll` and `Init` once at setup, and leave both
out of the program that runs every day.

`Init` writes into a directory that holds other files, and only fails for one that holds a
repository. At setup, call `Empty` on the backend first and stop when it returns false, as
`ark init` does. `arksftp.Backend.Empty` reports true for a missing or empty directory.
`arks3.Backend.Empty` reports true for a prefix that holds no object, and returns an error for a
missing bucket; `arks3.Backend.CreateBucket` creates it. `arkrest.Backend.Empty` asks the server.
`arklocal.Backend.Empty` reports true for an empty directory, and returns an error when the path
no longer names the directory `New` opened, for example after the volume was unmounted. A backend
wrapped by `ark.Instrument` forwards the call, or returns an error wrapping
`errors.ErrUnsupported` when the wrapped backend has no `Empty`. That error means the backend
cannot tell: go on as for a backend without the method.

`arkfs.Backup` and `arkfs.Restore` are shortcuts. Underneath, a backup is
`repo.Backup(ctx, source)` and a restore is `repo.Restore(ctx, snapshotID, sink)`, with a
directory as the source and the sink. See [Sources and sinks](library/sources-and-sinks.md).

## What a repository does

Everything else is a method on `*ark.Repository`:

| Task | Methods |
|---|---|
| back up and restore | `Backup`, `Restore` |
| list snapshots and their files | `Snapshots`, `Snapshot`, `Walk` |
| read a snapshot as a file system | `OpenReader`, then `Reader.FS` |
| remove snapshots and free space | `Forget`, `Prune` |
| check for damage | `Verify`, `Check` |
| rebuild the index | `RebuildIndex` |
| move snapshots between repositories | `Export`, `Import` |
| report the size | `Info` |
| change the password | `ChangePassword` |
| list and remove locks | `Locks`, `Unlock` |

## Snapshot IDs

A snapshot ID has its own type, `ark.SnapshotID`. `Snapshot.ID` is one. A string converts as it
is: `ark.SnapshotID("3f9a")`.

Wherever a method takes an ID, a unique prefix works too, in upper or lower case. That covers
`Restore`, `Snapshot`, `Verify`, `Walk`, `Export`, `Reader.FS`, `WithParent`, and the
`SnapshotFilter.IDs` passed to `Snapshots` or `Forget`.

| Prefix matches | Error wraps |
|---|---|
| no snapshot | `ark.ErrSnapshotNotFound` |
| several snapshots | `ark.ErrAmbiguousID` |

A snapshot that exists and misses data fails with `ark.ErrMissingChunk` or `ark.ErrMissingTree`
instead. Neither matches `ark.ErrSnapshotNotFound`, so `errors.Is` tells data loss from a mistyped
ID.

`SnapshotFilter.Match` is the exception. It resolves nothing: called on its own, it compares `IDs`
with the full, lowercase `Snapshot.ID` exactly.

## Passwords and encryption

Every repository is encrypted and authenticated. The password unlocks a random master key that is
stored in the repository, and that key seals everything else. The backend sees neither file
contents nor file names.

```go
pw := ark.NewPassword("correct horse battery staple")
```

What to know when you handle passwords:

- **A lost password is lost data.** There is no recovery and no backdoor.
- **A wrong password** fails with `ark.ErrWrongPassword` before any data is read.
- **`repo.ChangePassword`** seals the same master key under a new password. It doesn't revoke a
  key that already leaked.
- **Key derivation needs memory.** `Init`, `Open`, and `ChangePassword` derive the key with
  argon2id and need 64 MiB for it. Size containers accordingly.

`ark.NoPassword()` creates or opens a repository without a password. The format is the same, but
the master key is stored unprotected, so anyone with access to the backend can read the
repository. `Init` records the choice, and `Open` holds you to it:

| Repository | Opened with | Error |
|---|---|---|
| protected | `ark.NoPassword()` | `ark.ErrPasswordRequired` |
| unprotected | a password | `ark.ErrNotPasswordProtected` |

[Security](SECURITY.md) has the threat model, the accepted risks, and how to report a
vulnerability.

## Names that are not UTF-8

A path or a name can hold any bytes, JSON only valid UTF-8. `ark.StoredString` turns a string into
the form a manifest stores and `ark --json` prints, and `ark.ParseStoredString` turns it back. It
refuses a `hex:` string that `StoredString` would not have written, such as upper case hex.

## Results and warnings

The result types, `ark.Snapshot`, `ark.RestoreResult` and the others, are no wire format. They
carry no JSON tags, and an `[]error` field such as `Snapshot.Warnings` marshals as a list of `{}`.
For JSON, use what `ark --json` prints: [JSON output](cli/json.md) lists every key, and a manifest
has its own form in the repository's [format](format.md).

A backup returns its warnings on the `Snapshot` it hands back, one error per entry the backup
dropped or stored as read because it changed, or dropped because the source couldn't read it.
Keep `Snapshot.Warnings` from that call. The repository stores only the count in
`Snapshot.Stats.Warnings`, so `Snapshots` and `Snapshot` return the list as nil and the paths are
gone. The stored count includes one more when the backup could not look up its parent snapshot or load
it, which has no entry of its own. A first backup with no earlier snapshot has no parent and adds
none. A count of 1 therefore doesn't always mean one dropped file.

## Host, series, and labels

Source type, source name, and host make up a snapshot's [series](series.md). A backup takes the
newest snapshot of its series as the parent, and `Forget` applies a policy once per series.

The core library records no host unless you pass `ark.WithHost`. If several machines share one
repository, set a host. Without one, their snapshots of the same source fall into one series.

Labels are key-value pairs stored with a snapshot. Set them with `ark.WithLabels` and match them
with `SnapshotFilter.Labels`:

```go
snap, err := arkfs.Backup(ctx, repo, "/home/me/docs",
	ark.WithHost("laptop"),
	ark.WithLabels(map[string]string{"app": "docs"}),
)
if err != nil {
	return err
}
snaps, err := repo.Snapshots(ctx, ark.SnapshotFilter{
	Host:   "laptop",
	Labels: map[string]string{"app": "docs"},
})
```

Keys that start with `ark/` belong to ark's own sources. A backup that sets one fails with
`ark.ErrInvalidLabel`. [Labels](labels.md) has the key rules and the reserved keys.

### Hostnames and locks

The library does read the machine's hostname for one thing: locks. It stamps the locks it writes
with the hostname, so `Locks` and lock errors can name the holder. A lock counts as stale only
once it is 30 minutes old, also one of the same hostname.

Every call that takes a lock waits 200 ms after writing it, then lists the locks again to see one
that another client wrote at the same moment. That pause is the floor of every locking call, also
on a local disk. Code that makes many small reads, such as a file server, opens one `Reader` with
`OpenReader` and pays the pause once: its `Snapshots`, `Walk`, and `FS` run under the lock it
holds until `Close`.

`arkprofile` and the CLI differ from the core here. Both always record a host. Without
`backup.host`, a profile's `BackupOptions` and `Filter` use the machine's hostname. In a container
whose hostname changes on every deploy, set `backup.host`. Otherwise each deploy starts a new
series, and `Forget` no longer sees the older snapshots.

## Find files

`arkfind.Find` searches the snapshots that a filter selects, newest first, for entries whose path
matches a pattern:

```go
err := arkfind.Find(ctx, repo, ark.SnapshotFilter{Host: "laptop"}, []string{"*.pdf"},
	func(m arkfind.Match) error {
		fmt.Println(m.Snapshot.ID, m.File.Path)
		return nil
	})
```

- Patterns follow the exclude rules. Without a `/`, a pattern matches a base name at any depth. A
  leading `/` anchors it at the snapshot root. A matched directory yields everything below it.
- No file content is read.
- `arkfind.WithLimit(n)` ends the search after `n` matches: the callback ran `n` times, `Find`
  returns nil and no later snapshot is read. `n <= 0` means no limit. `Find` returns nil also
  when exactly `n` matches exist, so a caller that must know whether the search was cut asks for
  `n+1` and takes the extra match as the sign of a cut. To stop on a condition of its own, the
  callback returns an error, which `Find` returns unchanged.
- The search takes the shared lock once and loads the tree index once, whatever the number of
  snapshots. It holds the lock until it ends, so a `Forget`, `Prune`, `RebuildIndex`, or
  `ChangePassword` from another process waits for the whole search, or fails with
  `ErrRepoLocked` when the search outlasts its lock timeout.
- The callback runs while the repository's shared lock is held. It must not call `Forget`
  (unless as a dry run), `Prune`, `RebuildIndex`, `ChangePassword`, or any other operation that
  takes the exclusive lock.

`arkfind.FindReader` takes the same arguments with an open `Reader` in place of the repository.
It searches under the Reader's lock and with its tree cache, so a search costs no lock of its own.
The Reader loads the tree index at its first read, so a snapshot stored after that ends the
search with `ErrMissingTree`. A long-lived Reader, such as a file server's, misses new snapshots
that way; open a new one, or call `Find`, to search them.

## Repository size

`repo.Info` reports how many snapshots a repository holds and how large it is:

```go
info, err := repo.Info(ctx, ark.WithInfoExact())
if err != nil {
	return err
}
fmt.Printf("%d snapshots, %d of %d bytes unused\n",
	info.Snapshots, info.BytesFreed+info.BytesUnused, info.Stored.Total())
```

Without options, `Info` is cheap:

- It counts the snapshots and sums their `Stats.TotalSize`. That sum isn't deduplicated: a file in
  ten snapshots counts ten times.
- It adds up the object sizes that the backend lists, per kind, in `Stored`: data packs, tree
  packs, indexes, snapshots, keys, and other. `Stored.Total()` is the size of the repository.
- It reads the snapshot manifests but no pack and no index, and it takes no lock. A manifest that
  is deleted while it runs is left out.

`ark.WithInfoExact()` adds the unused space. It runs a prune dry run, so it reads every tree and
index, holds the exclusive lock like `Prune`, and reports progress as a prune does.

| Field | Meaning |
|---|---|
| `BytesFreed` | unused bytes that a prune deletes |
| `BytesUnused` | unused bytes that a prune leaves in place |

Together they are all the unused space.

## Memory use

Restore and export stream the snapshot. Memory stays at the chunk cache plus one chunk per worker,
no matter how large the snapshot is.

| Operation | Memory |
|---|---|
| `Restore` | the chunk cache, 256 MiB by default; `ark.WithRestoreCache` changes it |
| `Export` | the chunk cache at its default size |
| `Verify` | about 150 bytes per distinct chunk of the snapshot, plus one pack range of up to about 20 MiB |

`Verify` reads pack by pack instead of file by file, so its memory grows with the snapshot.

## Packages

| Package | What it is |
|---|---|
| **Core** | |
| [`ark`](https://pkg.go.dev/github.com/alexjoedt/ark) | repositories, snapshots, backup, restore, forget, prune, verify, check, export, import, locks |
| **Backends** | |
| [`arklocal`](https://pkg.go.dev/github.com/alexjoedt/ark/arklocal) | a local directory |
| [`arksftp`](https://pkg.go.dev/github.com/alexjoedt/ark/arksftp) | a directory over SFTP |
| [`arks3`](https://pkg.go.dev/github.com/alexjoedt/ark/arks3) | a bucket over the S3 protocol, in its own module |
| [`arkrest`](https://pkg.go.dev/github.com/alexjoedt/ark/arkrest) | a repository over HTTP, and the handler that serves one, in its own module |
| [`arkmem`](https://pkg.go.dev/github.com/alexjoedt/ark/arkmem) | memory, for tests |
| [`arkuri`](https://pkg.go.dev/github.com/alexjoedt/ark/arkuri) | opens one of the above from a string; `s3:` and `rest:` once registered |
| **Sources and sinks** | |
| [`arkfs`](https://pkg.go.dev/github.com/alexjoedt/ark/arkfs) | a local directory, with hardlinks, xattrs, and excludes |
| [`arkdocker`](https://pkg.go.dev/github.com/alexjoedt/ark/arkdocker) | a Docker volume, and an `Engine` that stops and restarts the containers that use it |
| **Tools on top** | |
| [`arkprofile`](https://pkg.go.dev/github.com/alexjoedt/ark/arkprofile) | profiles: a stored repository, source, and forget policy, in code or YAML |
| [`arkfind`](https://pkg.go.dev/github.com/alexjoedt/ark/arkfind) | searches snapshots for paths that match a pattern |
| [`arkglob`](https://pkg.go.dev/github.com/alexjoedt/ark/arkglob) | matches snapshot paths against exclude patterns with restic's rules |
| **Testing** | |
| [`arktest`](https://pkg.go.dev/github.com/alexjoedt/ark/arktest) | conformance suites for your own backends, sources, and sinks |

## Examples

Each example is a `main` package in the
[examples directory](https://github.com/alexjoedt/ark/tree/main/examples). Run one with
`go run ./<name>` from there.

| Example | Shows |
|---|---|
| [`filebackup`](https://github.com/alexjoedt/ark/tree/main/examples/filebackup) | a directory into a local repository and back |
| [`dockervolume`](https://github.com/alexjoedt/ark/tree/main/examples/dockervolume) | a Docker volume into a snapshot and into a second volume |
| [`streambackup`](https://github.com/alexjoedt/ark/tree/main/examples/streambackup) | a command's stdout into a snapshot and back to stdout |
| [`customsource`](https://github.com/alexjoedt/ark/tree/main/examples/customsource) | an `ark.Source` over in-memory files |
| [`customsink`](https://github.com/alexjoedt/ark/tree/main/examples/customsink) | an `ark.Sink` that restores a snapshot into a zip archive |
| [`restoreone`](https://github.com/alexjoedt/ark/tree/main/examples/restoreone) | a wrapper `ark.Sink` that restores one file to a path of your choice |
| [`custombackend`](https://github.com/alexjoedt/ark/tree/main/examples/custombackend) | an `ark.Backend` over a key-value store, with its conformance test |
| [`restproxy`](https://github.com/alexjoedt/ark/tree/main/examples/restproxy) | an `arkrest.Handler` per repository behind a token of its own, over SFTP with a new connection after a loss, and the client |
| [`observe`](https://github.com/alexjoedt/ark/tree/main/examples/observe) | progress, lock events, and backend statistics logged through slog |
| [`profile`](https://github.com/alexjoedt/ark/tree/main/examples/profile) | a backup and a forget from a profile built in code, and a scheduler's configuration that embeds a profile |
