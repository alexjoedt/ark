# Versioning and compatibility

The repository format is stable: every release from `v0.5.0` on writes repository format
version 1, and that format is frozen. The Go API and the CLI are stable from the first stable
release, `v1.1.0`, onward. This page says what is promised from `v1.1.0` and what is not.

## From v1.1.0

From `v1.1.0` on, a minor or patch release doesn't break any of these:

| Area | Promise |
|---|---|
| Go API | follows the Go compatibility rules: minor releases add, only a major release removes |
| CLI flags | keep their name, their meaning and the values they accept; a minor release adds flags |
| `--json` output | keeps every key and its type and only gains fields, see [JSON output](cli/json.md) |
| Exit codes | keep their meaning, see [Exit codes](cli/index.md#exit-codes); a minor release may move a failure from exit 1 to a new, more specific code, so treat every unknown non-zero code as a failure, and an unknown `error.code` like `error`, see [JSON output](cli/json.md#error-object) |
| Environment variables | the variables in [Environment variables](cli/index.md#environment-variables), including `DOCKER_HOST`, `XDG_CONFIG_HOME`, `TZ` and the hook variables `ARK_PROFILE`, `ARK_COMMAND` and `ARK_ERROR`, keep their name and meaning; a minor release adds variables. The syntax of the [env file](cli/index.md#env-file) is inside the promise too. `DOCKER_CERT_PATH`, `DOCKER_TLS_VERIFY` and `DOCKER_API_VERSION` are read by the Docker SDK, not by ark: ark keeps handing them to it, and they mean what the Docker client makes of them |
| Profile keys | the keys of a [profile](cli/profiles.md#keys) keep their name and mean what the flag of the same name means, except that `stop-timeout: 0s` keeps the default where `--stop-timeout 0` kills at once; a minor release adds keys |
| `ark export` | writes plain tar in the PAX format (POSIX.1-2001), and `ark import` reads it, see [Export archive](format/archive.md) |

Outside the promise are:

- `ark debug` and its output
- the profiling variables `ARK_CPUPROFILE` and `ARK_MEMPROFILE`
- human-readable text on stdout and stderr: tables, messages, warnings, progress and logs. Read
  `--json` and the exit code instead.

The API promise covers the exported API of `ark`, `arkdocker`, `arkfind`, `arkfs`, `arkglob`,
`arklocal`, `arkmem`, `arkprofile`, `arks3`, `arksftp`, `arktest` and `arkuri`. Packages under `internal/`,
`cmd/`, `examples/` and `scripts/` aren't importable or aren't part of the library, and aren't
covered.

Interfaces that callers implement (`Backend`, `Source`, `Sink`, `Leftovers`, `ConcurrentSource`
and `RewalkSource`) never gain methods. They grow through optional interfaces that the library
finds with a type assertion.

For the conformance suites in `arktest` only the signatures of `RunBackendTests`,
`RunSourceSinkTests` and `RunStreamTests` are promised. A minor release may add conformance
checks, so an implementation that passes today can fail a check after an upgrade; the new check
names a clause of the documented contract. Subtest names aren't promised.

Struct literals of ark types should be keyed, because a minor release may add fields.

What changed between `v0.5.0` and `v1.1.0`, and what to write instead, is in
[Upgrading from v0.5.0](upgrading.md).

## Repository format

Repository format version 1 is frozen since `v0.5.0`, the first release that writes it. See
[Repository format](format.md). Every release from `v0.5.0` on reads what any earlier release from
`v0.5.0` on wrote, and writes nothing that an earlier one refuses unless you turn it on; an older
release refuses what it doesn't know with `ErrUnsupportedFormat`.

Releases from `v0.5.0` on can therefore share a repository. A later release that offers something
an older one can't read writes it only once you turn it on. From then on, the older release
refuses the objects that use it, or the whole repository, and never misreads them. What a later
release may add, and what an older one does with each addition, is in
[How version 1 grows](format.md#how-version-1-grows).

The format version changes only when it has to: when no move in
[How version 1 grows](format.md#how-version-1-grows) can carry the change. A key added to a
stored object keeps the number, and an older build refuses that object.

A later format version doesn't end that. Every later release, of any major version, still lists,
restores, exports and checks a repository of version 1, but backs up only into its own format.
To keep backing up after such a release, export the repository and import it into a new one.

Dependency versions, including the Docker SDK, aren't covered.

### Which build reads which repository

| Build | Writes | Reads |
|---|---|---|
| `v0.1.0` to `v0.4.1`, and the retracted `v1.0.0` and `v1.0.1` | an earlier format, with key files of version 1 | a repository of the build that wrote it; it refuses a repository of `v0.5.0` or later by its key file of version 2 |
| `v0.5.0` and later | repository format version 1, with key files of version 2 | every repository of format version 1; it refuses a repository of the builds above as `unsupported repository format`, naming a key file of version 1 |

There are no migrations. Restore a repository of an earlier build with the build that wrote it. To
go on backing up with `v0.5.0` or later, run `ark init` on a new location and back up again.
Between two of the builds above that write key file 1, the error can be
`wrong password or no key file matches` although the password is right.

## Why not v1.0.0

`v1.0.0` and `v1.0.1` were published before the API and the format had settled. Both are
retracted in all three `go.mod` files, so `go get` doesn't pick them. A version number can't be
reused, because the Go module proxy keeps the old content. That is why the first stable release is
`v1.1.0`.

Their repositories have key files of version 1 like those of `v0.4.1`, see
[Which build reads which repository](#which-build-reads-which-repository). They also refuse an
archive that `v0.5.0` or a later release exported.

## Modules

ark ships five modules. All but `arkrest` share one version number:

| Module | Holds |
|---|---|
| `github.com/alexjoedt/ark` | the library |
| `github.com/alexjoedt/ark/arkdocker` | Docker volumes |
| `github.com/alexjoedt/ark/arks3` | S3 object storage |
| `github.com/alexjoedt/ark/arkrest` | the HTTP client backend and handler, at v0 |
| `github.com/alexjoedt/ark/cmd/ark` | the `ark` command |

A release tags those four with the same version. Use the same version of the library and of
`arkdocker` or `arks3` in one program. `arkrest` has a version of its own, `v0.Y.0`: it is tagged
by a release that changed it, and until v1 its exported API may still change in a minor version.

How a release is cut is described in
[releasing.md](https://github.com/alexjoedt/ark/blob/main/docs/releasing.md) in the repository.
