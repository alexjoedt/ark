**v1.1.0 is the first stable release of ark.** From it on, the Go API and the CLI are stable:
a minor or patch release doesn't break them, as
[Versioning and compatibility](https://alexjoedt.github.io/ark/versioning#from-v1-1-0) promises.
[Upgrading from v0.5.0](https://alexjoedt.github.io/ark/upgrading) lists every breaking change since
`v0.5.0` and what to write instead.

**Upgrading from v0.4.1 or earlier (also from the retracted v1.0.0 and v1.0.1):** a repository
created by one of those builds does not open with this release, it fails with `unsupported
repository format`. There is no migration. Run `ark init` on a new location and back up again; the
old repository stays readable by the build that created it. A repository created by this release
or a later one is opened by every later release. See
[Versioning and compatibility](https://alexjoedt.github.io/ark/versioning) for which build reads
which repository.

**Inputs v1.1.1 refuses or reads differently.** Each was misread in silence or broke a documented
rule in `v1.1.0`:

- A URI fragment: `v1.1.0` dropped it, so `local:///srv/ark#x` used `/srv/ark`. `v1.1.1` refuses
  it with exit 2. Write `%23` for a `#` in the path; a plain path with a `#` is unchanged.
- A repeated or malformed query parameter: `v1.1.0` kept the first of a repeat and lost a pair with
  a semicolon or a bad escape, so `?insecure=1;x=y` lost `insecure`. `v1.1.1` refuses both with
  exit 2.
- An empty `-t` on `snapshots`, `find` and `forget`: `v1.1.0` exited 0 with an empty result.
  `v1.1.1` exits 2, as `backup -t ''` always did.
- `forget <id>` with `--source`, `--type`, `--host`, `-t` or `--label`: `v1.1.0` removed the
  snapshot only when it matched the filter and said nothing otherwise. `v1.1.1` behaves the same
  and prints a warning with the number of named snapshots the filter kept.
- `export <id> -`: `v1.1.0` wrote a file called `-`. `v1.1.1` does too, and the page now says so;
  `ark export <id>` without a file is the form that writes to stdout.

**New exported names.** Every addition is backward compatible; nothing was removed or changed:

- `ark.(*Reader).Walk`: walks the entries of one snapshot.
- `ark.ParseStoredString`: the inverse of `StoredString`.
- `arkfind.FindReader` and `arkfind.WithLimit`: search through a `Reader` you already hold, and cap
  the number of matches.
- `arkfs.WithExcludeDir`: skip one directory, matched by device and inode, such as the repository directory.
- `arklocal.(*Backend).Empty` and `ark.(*InstrumentedBackend).Empty`: tell whether a backend holds
  no objects.
- `arkprofile.CheckPasswordFile`: the password file mode check the CLI applies.

**Calls that behave differently than in v1.1.0.**

- After `Close`, every `Repository` method returns an error for which `errors.Is(err, fs.ErrClosed)`
  holds; before, `Snapshots` still answered and a chunk read failed with `ErrUnsupportedFormat`. A
  second `Close` returns nil.
- `Close` during a running `Backup`, `Restore` or with an open `Reader` cancels it and returns
  after the operation has stopped; before, it raced with the operation. Don't call `Close` from a
  callback of a running operation.
- `arkfs.NewSource` and `ark backup` accept a regular file as the source root; before, both failed
  with "is not a directory". The series name and the `ark/path` label are the absolute path of the
  file, `WithName` overrides the name, and exclude patterns on a file root exit with 2.
- A symlink at the source root is followed; before, it failed with "is not a directory". Symlinks
  below the root stay links. Series name and label are the path of the link, and a dangling link
  fails with a message that says so.
- The finalize event of a backup carries `FilesTotal == FilesDone` and `BytesTotal == BytesDone`,
  also with `WithBackupScan`; before, the totals were 0 there.
- A source root that is the repository directory or lies inside it exits with 2 (`Profile.Source`
  returns an error). A local repository below a source root is skipped by the backup, so a repeated
  backup no longer stores the repository again.
- A backup that ends without a manifest (cancelled, or failed on the source or the backend) flushes
  the index of the packs it has written, within 30 s, as long as it holds the lock. The next backup
  reuses those packs and a prune no longer counts them as free. A `v1.1.0` build checks and
  restores such a repository.
- `arkfind.Find` searches every snapshot under one lock.
