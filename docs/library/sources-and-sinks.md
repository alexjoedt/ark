# Sources and sinks

A backup reads an `ark.Source`, and a restore writes into an `ark.Sink`. ark comes with three
pairs: a directory, a Docker volume, and a stream of bytes. This page shows each of them, and then
how to write your own source and sink for data that lives somewhere else.

```go
snap, err := repo.Backup(ctx, source)
_, err = repo.Restore(ctx, snap.ID, sink)
```

## A directory

`arkfs.Backup` and `arkfs.Restore` cover the plain case. To set options, create the source
yourself with `arkfs.NewSource`:

```go
src, err := arkfs.NewSource("/home/me",
	arkfs.WithName("home"),
	arkfs.WithExclude("*.tmp", ".cache"),
)
if err != nil {
	return err
}
snap, err := repo.Backup(ctx, src)
```

| Option | Effect |
|---|---|
| `arkfs.WithName` | a source name other than the path |
| `arkfs.WithExclude` | leave out paths that match a pattern |
| `arkfs.WithExcludeFile` | read exclude patterns from a file |
| `arkfs.WithExcludeDir` | leave out a directory, such as a local repository inside the source |
| `arkfs.WithExcludeCloudFiles` | skip files that exist only in the cloud |

`WithExcludeDir` takes directories, not patterns, and matches them by device and inode: the
directory is skipped when the walk reaches it through another path, and a directory of the same
name elsewhere is kept. A directory that does not exist or lies outside the root has no effect,
and the snapshot does not record the option. It cannot see a repository that the backup reaches
through SFTP to localhost or through a second mount of the same file system; those are different
inodes to the walk.

The patterns follow restic's rules, with a few differences. They are the rules of the CLI's
`--exclude`, see [Excludes](../cli/commands.md#excludes). The package `arkglob` implements the
matching.

## A Docker volume

`arkdocker` lives in its own module. Its `Engine` stops the containers that use a volume, copies
the volume, and starts them again:

```go
eng, err := arkdocker.New(repo)
if err != nil {
	return err
}
defer eng.Close()
snap, err := eng.BackupVolume(ctx, "postgres_data",
	arkdocker.WithBackupOptions(ark.WithHost("db1")))
if err != nil {
	return err
}
_, err = eng.RestoreVolume(ctx, snap.ID, "postgres_copy")
```

- The daemon comes from `DOCKER_HOST`, or from `arkdocker.WithDockerHost`.
- ark's own options go in through `arkdocker.WithBackupOptions` and `arkdocker.WithRestoreOptions`.
- The helper containers run `busybox:stable`. `arkdocker.WithHelperImage` picks another image, for
  a mirror. It needs a POSIX `sh` with `rm`.
- `RestoreVolume` creates a missing volume.
- `RestoreVolume` replaces the contents of an existing volume. The running containers that use it
  are stopped for the restore and started again afterward. Restore into a new volume name unless
  replacing the data is the point.
- An unknown snapshot, a path of `ark.WithRestorePaths` that is not in the snapshot or a snapshot
  of another source type fails `RestoreVolume` before it creates the volume or stops a container.
- Both wait up to a minute for the containers to run again. A container that fails to start, exits
  again or isn't running by then is an error naming it. That includes a container started with
  `docker run --rm`, which Docker removes when it stops. When the backup or restore itself
  succeeded, the snapshot or the `RestoreResult` comes back beside that error, so check the result
  before the error. When both failed, the result is nil and the error holds both.

To compose with the repository yourself, build a `Client` and pass it to `arkdocker.NewVolumeSource`
or `arkdocker.NewVolumeSink`. Nothing stops the containers that use the volume then:

```go
cli, err := arkdocker.NewClient("", arkdocker.WithClientHelperImage("mirror.example.com/busybox:stable"))
if err != nil {
	return err
}
defer cli.Close()
snap, err := repo.Backup(ctx, arkdocker.NewVolumeSource(cli, "postgres_data"))
```

`arkdocker.WithClientLogger` gives the client a logger. Without one, it logs nothing.

## A byte stream

A database dump, or any other single stream, needs no file on disk. `ark.NewStreamSource` backs
up one reader as one file, and `ark.NewStreamSink` restores it to a writer:

```go
snap, err := repo.Backup(ctx, ark.NewStreamSource("dump", stdout))
if err != nil {
	return err
}
_, err = repo.Restore(ctx, snap.ID, ark.NewStreamSink(os.Stdout))
```

## Backup options

`repo.Backup` and the shortcuts take the same options:

| Option | Effect |
|---|---|
| `ark.WithTags` | tags |
| `ark.WithComment` | free text |
| `ark.WithHost` | the host; empty by default |
| `ark.WithLabels` | labels |
| `ark.WithParent` | an explicit parent snapshot |
| `ark.WithTime` | the time of the snapshot instead of now |
| `ark.WithBackupScan` | count files and bytes in a second walk while the backup runs, so progress events carry totals |
| `ark.WithBackupProgress` | a progress function for this call |
| `ark.WithBackupDryRun` | run the backup and store nothing but the lock; the returned snapshot has an empty ID and its stats say what the backup would add |

## Write your own source

A source has two methods. `Meta` names the snapshot, and `Walk` yields the entries:

```go
type Source interface {
	Meta() SourceMeta
	Walk(ctx context.Context, fn WalkFunc) error
}
```

This source backs up a set of files held in memory, the shape a database export or an API
response would have:

```go
type memSource struct {
	name  string
	files map[string]string
}

func (s memSource) Meta() ark.SourceMeta {
	return ark.SourceMeta{Name: s.name, Type: "memory"}
}

func (s memSource) Walk(ctx context.Context, fn ark.WalkFunc) error {
	now := time.Now()
	// Directories are yielded explicitly, the core only nests what it sees.
	if err := fn(ark.FileInfo{Path: "data", Mode: 0o755, ModTime: now, Type: ark.FileTypeDirectory}, nil); err != nil {
		return err
	}
	for name, content := range s.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		info := ark.FileInfo{
			Path:    "data/" + name,
			Size:    int64(len(content)),
			Mode:    0o644,
			ModTime: now,
			Type:    ark.FileTypeRegular,
		}
		open := func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(content)), nil }
		if err := fn(info, open); err != nil {
			return err
		}
	}
	return nil
}
```

The complete program is
[`examples/customsource`](https://github.com/alexjoedt/ark/tree/main/examples/customsource).

### Rules for a source

- **Order.** Entries may come in any order. The one rule: a hardlink target comes before the
  `ark.FileTypeHardlink` entries that name it. A hardlink to a symlink, a fifo or a device node
  is stored as a copy of that entry, since a hardlink in the tree names a regular file. A
  hardlink to another hardlink is stored with the regular file as its target.
- **The root.** A source that has a root directory yields it too, as an
  `ark.FileTypeDirectory` entry with the path `.`, at most once and at any point of the walk. The
  snapshot stores its mode, owner, `ModTime` and `Xattrs`. A source that yields none, as
  `ark.NewStreamSource` does, leaves the snapshot without a root entry; nothing is made up for it.
  A root that isn't a directory, or a second one, fails the backup.
- **The open function.** Pass `nil` for everything but a regular file and an entry you report as
  unreadable. For a regular file, the function yields at most `Size` bytes and does no work until
  it's called.
- **How often open is called.** At most once, and never when the parent snapshot already holds the
  file unchanged. The core closes the reader.
- **A file that changed.** When open finds another file under the name, or none, return an error
  that wraps `ark.ErrEntryChanged`: the backup leaves the entry out, with every hardlink that names
  it. When the reader's `Close` finds that the file changed while it was read, return one too: the
  backup keeps the bytes it read and stores the entry without its `ModTime`, so the next backup
  reads the file again. Each such entry is an error in `Snapshot.Warnings` and counts in
  `SnapshotStats.Warnings`. Any other open or `Close` error fails the backup. A failed `Read` fails
  it too, unless the `Close` that follows returns an error wrapping `ark.ErrEntryChanged`: the entry
  then keeps what the backup stored before the failure.
- **An entry you aren't allowed to read.** For a regular file, return an error from open that
  wraps `ark.ErrEntryUnreadable` and the cause. For any other entry, such as a directory you can't
  list or a name you can't stat, call the callback with the path, the fields you know, and an open
  function that returns that error. The core calls it once to take the error. Either way the
  backup leaves the entry out, with every hardlink that names it, and records a warning. Name each
  path once, as an entry or as unreadable, and yield nothing below an unreadable directory: probe
  a directory before you yield it. Use the error only for a refusal that belongs to the one entry,
  such as a missing permission. Return an I/O error as it is, so the backup fails instead of
  storing a snapshot with holes.
- **Cancellation.** `Walk` stops with the context's error when the context is cancelled.
- **Modification time.** A zero `ModTime` means unknown. Such a file never counts as unchanged and
  is read on every backup. Set `ModTime`, and `ChangeTime` and `Inode` where the medium has them,
  if unchanged files should be skipped.
- **Special files.** Yield a fifo as `ark.FileTypeFifo` and a device node as
  `ark.FileTypeCharDevice` or `ark.FileTypeBlockDevice` with `DevMajor` and `DevMinor`, all with
  open `nil`. Yield anything else the format doesn't model, such as a socket, as
  `ark.FileTypeUnsupported`: the backup leaves it out and counts it in `SnapshotStats.Skipped`.
- **Source type.** `Meta` returns your own `ark.SourceType`, a string that is stored with the
  snapshot. Sinks use it to reject snapshots they can't restore.

### Parallel reads

By default, a backup reads one file at a time, inside the walk callback. That fits a source that
can only move forward, such as a tar stream.

A source whose open functions are independent of the walk implements `ark.ConcurrentSource`. For
the `memSource` above, that is one more method, which the example program doesn't have:

```go
func (s memSource) ConcurrentOpen() bool { return true }
```

The open functions may then run after the callback returned, on any goroutine, and several at
once. The backup reads such a source in parallel. Implement the interface only when every open is
independent of the walk's position.

### Totals for progress

`ark.RewalkSource` adds a second, cheap walk that reads only names and sizes. A backup with
`ark.WithBackupScan` uses it to count files and bytes while the backup already runs, so progress
events can report totals.

A wrapper that embeds a `Source` hides both optional interfaces and has to forward them.

## Write your own sink

A sink has three methods:

```go
type Sink interface {
	Open(ctx context.Context, meta SourceMeta) error
	Receive(ctx context.Context, entry FileInfo, r io.Reader) error
	Close() error
}
```

This sink restores the snapshot of a directory into a zip archive:

```go
type zipSink struct {
	zw *zip.Writer
}

// Open runs once, before any entry. A sink rejects here what it cannot
// restore.
func (s *zipSink) Open(_ context.Context, meta ark.SourceMeta) error {
	if meta.Type != ark.SourceTypeFile {
		return fmt.Errorf("%w: the zip sink restores file snapshots, not %q",
			ark.ErrIncompatibleSourceType, meta.Type)
	}
	return nil
}

// Receive runs once per entry, parents before children. r is nil for
// everything but a regular file, and a regular file is read to the end.
func (s *zipSink) Receive(_ context.Context, e ark.FileInfo, r io.Reader) error {
	h := &zip.FileHeader{Name: e.Path, Modified: e.ModTime}
	switch e.Type {
	case ark.FileTypeDirectory:
		h.Name = strings.TrimSuffix(e.Path, "/") + "/"
		h.SetMode(e.Mode | fs.ModeDir)
		_, err := s.zw.CreateHeader(h)
		return err
	case ark.FileTypeRegular:
		h.Method = zip.Deflate
		h.SetMode(e.Mode)
		w, err := s.zw.CreateHeader(h)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, r)
		return err
	default:
		// Links, fifos and devices, and any type a later release adds, are
		// left out of the archive.
		return ark.ErrEntrySkipped
	}
}

// Close runs once after a successful Open, also after a failed Receive or a
// cancelled restore. It does not run when Open fails.
func (s *zipSink) Close() error {
	return s.zw.Close()
}
```

Use it like any other sink:

```go
_, err := repo.Restore(ctx, snap.ID, &zipSink{zw: zip.NewWriter(f)})
```

The complete program is
[`examples/customsink`](https://github.com/alexjoedt/ark/tree/main/examples/customsink).

### Rules for a sink

| Method | Called | Rule |
|---|---|---|
| `Open` | once, before any entry | reject a source type the sink can't restore with an error that wraps `ark.ErrIncompatibleSourceType` |
| `Receive` | once per entry | read a regular file's reader to the end; the reader is `nil` for every other type; return an error that wraps `ark.ErrEntrySkipped` for a fifo or device node the sink can't create and for a type it doesn't know (a later release may add types, so a `switch` over `FileType` needs a `default` that does), and one that wraps `ark.ErrEntryMetadata` for an entry it created without all of its metadata |
| `Close` | once after a successful `Open` | also runs after a failed `Receive` or a cancelled restore; doesn't run when `Open` fails or the restore fails before `Open`; join one error per entry whose metadata it couldn't set with `errors.Join` |

Entries arrive in walk order: parents before children, and a hardlink after its target.

The root directory's own entry arrives first, as a directory with the path `.`, when the snapshot
stores one and the restore isn't limited with `ark.WithRestorePaths`. Apply it only to a target
the restore owns, such as a directory the sink created. Any other target keeps its own mode, owner
and times, and a sink without a root directory ignores the entry. `Repository.Walk` yields the
entry first too, under `./`, since every directory carries a trailing slash there.

The `arkfs` sink applies it to a directory that its `Open` created, and sets mode and mtime in
`Close`. The `arkdocker` sink replaces what the volume holds, so it applies owner, mode and mtime
to the root of every volume it restores into.

An entry skipped with `ark.ErrEntrySkipped` doesn't fail the restore: `RestoreResult.Skipped`
lists one error per such entry, and every other entry is restored. `arkfs` skips a device node this
way when the restore runs without the privilege to create one, and a fifo or device node when the
target filesystem can't hold it. The volume sink of `arkdocker` skips each fifo or device node the
daemon doesn't create in the volume the same way.

An entry the sink created, with its content, but without all of its metadata doesn't fail the
restore either. `Receive` returns an error that wraps `ark.ErrEntryMetadata` and names what
wasn't set, at most one per entry. What the sink sets only in `Close`, such as a directory's mode
and mtime, it reports there: `Close` returns `errors.Join` of one error per such entry, each
naming the entry's path. The restore counts these entries in `FilesRestored` and lists the errors
in `RestoreResult.Warnings`; any other error from `Close` fails the restore. `arkfs` reports a
mode, mtime or extended attribute it couldn't set this way, and an owner it may set: any as root,
without root a file of the user's own and a group they are in, unless the filesystem refuses that
chown with `EPERM` or `ENOTSUP`. Any other owner it leaves alone and reports none.

## Restore one file to a path of your choice

`Restore` has no option that strips leading directories or names the target file. A sink that wraps
`arkfs.NewSink` does it: it passes the one entry you want to the wrapped sink under a new name and
drops the others. The wrapped sink sets the owner, mode, mtime and extended attributes as for any
restore.

```go
func (s *oneFileSink) Receive(ctx context.Context, e ark.FileInfo, r io.Reader) error {
	if path.Clean(e.Path) != s.from {
		return nil
	}
	e.Path = s.name
	return s.Sink.Receive(ctx, e, r)
}

// to is out/style.css, so the wrapped sink's root is out.
_, err := repo.Restore(ctx, id, sink, ark.WithRestorePaths("css/site.css"))
```

`WithRestorePaths` limits the walk, so only that file's chunks are read. The wrapper doesn't cover a
hardlink: its entry names the target through `LinkDest`, which the wrapper doesn't rewrite, so the
example fails the restore for a path that isn't a regular file. Restore a directory the usual way
if you need links kept.

The complete program, with a test that checks mode, mtime and extended attributes, is
[`examples/restoreone`](https://github.com/alexjoedt/ark/tree/main/examples/restoreone).

## Test your source and sink

`arktest.RunSourceSinkTests` checks a source and a sink as a pair: what the sink receives, the
source has to yield again. It needs a medium that both can open, a directory for `arkfs` or a
volume for `arkdocker`:

```go
func TestSourceSinkConformance(t *testing.T) {
	arktest.RunSourceSinkTests(t, ark.SourceTypeFile,
		func(t *testing.T, location string) ark.Source { ... },
		func(t *testing.T) (ark.Sink, string) { ... },
	)
}
```

`arktest.RunStreamTests` does the same for sources and sinks that carry a single stream.

The contract in full is in the package documentation under
[Writing a Source or Sink](https://pkg.go.dev/github.com/alexjoedt/ark#hdr-Writing_a_Source_or_Sink).

## Next steps

- [Backends](backends.md) covers the third extension point.
- [Progress and logging](observing.md) shows how to watch a backup.
