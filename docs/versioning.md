# Versioning and compatibility

ark is on the v0 line. This page says what may change between releases today, and what will be
stable from the first stable release, `v1.1.0`, onward.

## Today: v0

Until `v1.1.0`, a minor release may break things:

| Area | What may change |
|---|---|
| Go API | the exported API of every module, without a deprecation cycle |
| repository format | the on-disk format |
| CLI | flags and `--json` output |

There are no migrations. A repository that an older format wrote has to be created again: run
`ark init` on a new location and back up again. A build refuses a repository of another format
version with a clear error instead of misreading it.

That holds from the first release after `v0.4.1` on. Every release from there on names a
repository that `v0.4.1` or an earlier build created as one: `unsupported repository format`, with
a key file of version 1. `v0.4.1` and the builds before it refuse a repository of a later release
the same way, by its key file of version 2. Between two builds up to `v0.4.1`, the error can be
`wrong password or no key file matches` although the password is right.

The format version changes only when it has to: when no move in
[How version 1 grows](format.md#how-version-1-grows) can carry the change. A key added to a
stored object keeps the number, and an older build refuses that object.

## From v1.1.0

The first stable release will be `v1.1.0`. From then on:

| Area | Promise |
|---|---|
| Go API | follows the Go compatibility rules: minor releases add, only a major release removes |
| repository format | every 1.x release reads what any earlier 1.x release wrote, and writes nothing that an earlier one refuses unless you turn it on; an older release refuses what it doesn't know with `ErrUnsupportedFormat` |
| CLI flags | keep their meaning |
| `--json` output | only gains fields |
| `ark export` | writes plain tar in the PAX format (POSIX.1-2001), and `ark import` reads it, see [Export archive](format/archive.md) |

The API promise covers the exported API of `ark`, `arkfs`, `arkglob`, `arklocal`, `arksftp`,
`arkuri`, `arkmem`, `arktest`, `chunker`, and `arkdocker`.

Repository format version 1 is frozen with `v1.1.0`. See [Repository format](format.md).

Releases of the 1.x line can therefore share a repository. A later release that offers something
an older one can't read writes it only once you turn it on. From then on, the older release
refuses the objects that use it, or the whole repository, and never misreads them. What a later
release may add, and what an older one does with each addition, is in
[How version 1 grows](format.md#how-version-1-grows).

A later format version doesn't end that. Every later release, of any major version, still lists,
restores, exports and checks a repository of version 1, but backs up only into its own format.
To keep backing up after such a release, export the repository and import it into a new one.

Dependency versions, including the Docker SDK, aren't covered.

## Why not v1.0.0

`v1.0.0` and `v1.0.1` were published before the API and the format had settled. Both are
retracted in all three `go.mod` files, so `go get` doesn't pick them. A version number can't be
reused, because the Go module proxy keeps the old content. That is why the first stable release is
`v1.1.0`.

The repository format promise starts with `v1.1.0` too. `v1.0.0` and `v1.0.1` wrote key file
version 1 like `v0.4.1`, so `v1.1.0` refuses their repositories as ones of an earlier build. They
never open a repository of `v1.1.0` or a later release, whose key files have version 2, and they
refuse an archive a later release exported.

## Modules

ark ships three modules under one version number:

| Module | Holds |
|---|---|
| `github.com/alexjoedt/ark` | the library |
| `github.com/alexjoedt/ark/arkdocker` | Docker volumes |
| `github.com/alexjoedt/ark/cmd/ark` | the `ark` command |

A release tags all three with the same version. Use the same version of the library and of
`arkdocker` in one program.

How a release is cut is described in
[releasing.md](https://github.com/alexjoedt/ark/blob/main/docs/releasing.md) in the repository.
