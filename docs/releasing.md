# Releasing

ark ships five modules. Four of them share one version number: `github.com/alexjoedt/ark` (the
library), `arkdocker`, `arks3` and `cmd/ark`. `arkrest` is at v0 with a version of its own. A release is
four tags, the root one on the tip of `main`, plus an `arkrest` tag when it changed, plus the CLI
archives built from the `cmd/ark` tag.

## Versioning

Repository format version 1 is frozen since `v0.5.0`, and the Go API and the CLI are stable since
`v1.1.0`: a minor or patch release does not break them. What is promised, and what is not, is in
[Versioning and compatibility](versioning.md).

For the maintainer:

- Minor tags are cut by hand when a release is due. No change requires one.
- A change that breaks the promise has no release to go into: majors from 2 on are refused (see
  [Cutting a release](#cutting-a-release)).
- `repoFormatVersion` (config.go) is bumped only when no move in
  [How version 1 grows](format.md#how-version-1-grows) can carry the change: a bump is a new
  repository for every user. Since `v0.5.0`, a change that an older build would misread goes
  behind a name in `required` of the `features` object, and that build refuses the repository. A
  key added to a stored object keeps the number, and every older build refuses that object.
- `v1.0.0` can never be tagged again, because the proxy keeps the old content.

## Tag order

| Order | Tag | Why here |
|---|---|---|
| 1 | `vX.Y.Z` | The library requires nothing from the other three. |
| 2 | `arkdocker/vX.Y.Z` | Requires the root at `vX.Y.Z`; its tidy fetches that tag from the remote. |
| 3 | `arks3/vX.Y.Z` | Requires the root at `vX.Y.Z`, the same way. |
| 4 | `arkrest/v0.Y.0` | Requires the root at `vX.Y.Z`. Tagged only when `arkrest/` changed, see [arkrest](#arkrest). |
| 5 | `cmd/ark/vX.Y.Z` | Requires the four others. The CLI archives are built from it. |

Every bump is its own commit, so the nested tags sit on different commits. `main` is
protected (pull requests and status checks, admins may bypass), so the bump commits never land on
it: they sit on a detached HEAD, kept alive by the tags. The requires on `main` stay at the
previous release until a normal PR bumps them (`go mod edit -require` plus `task tidy`), which the
workspace makes optional.

`cmd/ark` imports internal packages of the root (`internal/debugnode` for `ark debug node`, `internal/repoformat` for `ark version`,
`internal/v1fixture` in a test). That holds only because its tag requires the root at the same
`vX.Y.Z` and is a main module, so no other build picks a different root for it. A change to such a
package must keep `cmd/ark` at the same commit building. `arkdocker` is imported by other modules,
which may pick a newer root, so it imports no internal package of the root.

`scripts/release.sh` does all of it: tag the root, detach, bump and tidy `arkdocker` outside the
workspace, commit, tag, then the same for `arks3`, `arkrest` and `cmd/ark`, and return to `main`. Each tidy resolves the
previous tag from the remote, so a real run needs `--push`: it pushes each tag before the next
step, never `main`. Existing tags are skipped, so after a failure you fix the cause and rerun the
same command.

## arkrest

`arkrest` has a version of its own, `v0.Y.0`, and goes to v1 once a program outside this repository
has used it. `scripts/release.sh` derives it from the tags, with no file and no argument:

- `arkrest/` without `go.mod` and `go.sum` is compared with the last final `arkrest/v0.*` tag by
  tree, not by ancestry: the tags hang off bump commits, not off `main`.
- Unchanged: no `arkrest` tag, and `cmd/ark` requires the last one.
- Changed: the tag `arkrest/v0.(Y+1).0`, the first one `arkrest/v0.1.0`. A root `X.Y.Z-rc.N` gives the
  same version with `-rc.N`, or the next free number when that tag exists with other code, such as
  from an abandoned root version; the final release then tags it without.
- Existing tags are skipped, so a rerun after a failure finds the tag it made, keeps it and pushes it.

While the epic branch of `arkrest` is open, `cmd/ark/go.mod` and `examples/go.mod` on it require an
`arkrest` commit (a pseudo-version), and `examples/go.mod` requires a root commit as well, since
`examples/restproxy` needs `arksftp.Backend.Lost`, which `v1.2.0` doesn't have. After the squash merge
of that branch, re-pin all three to a commit on `main` before the next release, then run `task tidy`:

```bash
(cd cmd/ark && go get github.com/alexjoedt/ark/arkrest@<commit>)
(cd examples && go get github.com/alexjoedt/ark@<commit> github.com/alexjoedt/ark/arkrest@<commit>)
(cd examples && GOWORK=off go vet ./...)
```

The last line shows whether the examples build with their own requires, which the workspace hides.
The script checks only the pin of `cmd/ark`.
`scripts/release.sh`, also with `--dry-run`, refuses a pin whose commit is not on `main` or is older
than the last change under `arkrest/` on `main`, as long as the root tag does not exist. Once it does,
the script only warns: a re-pin would move `main` away from the tag, and the release writes its own
require into `cmd/ark`.

## Cutting a release

Run `task test` and `task modules` on `main`, then the dry run, which stops on a stale `arkrest` pin
(see [arkrest](#arkrest)). Only then tag the tip of `main` with the root tag and push it:

```bash
scripts/release.sh --dry-run X.Y.Z
git tag -a vX.Y.Z -m "ark vX.Y.Z" && git push origin vX.Y.Z
```

The `release` workflow (`.github/workflows/release.yml`) takes it from there. It checks that the tag
is the tip of `main`, waits for a green Go run on the tagged commit, runs
`scripts/release.sh --push X.Y.Z` for the nested tags, then builds and publishes the archives
from the `cmd/ark` tag. If a step fails, fix the cause and re-run the job: tags that exist are
skipped.

The wait is up to 20 min (`scripts/wait-for-go-run.sh`, every 30 s): the first finished `go.yml`
push run on the commit with every job green lets the release go on, and a re-run that turns green
counts. The push of the release tag starts a Go run of its own, so for the first 3 min a red or
missing run does not fail the job. After that, when every run has finished red, the job fails naming
the runs, and when none is listed it says so; a run that is still going or red after 20 min fails it
too. No tag for `arkdocker`, `arks3`, `arkrest` or `cmd/ark` is made then. Fix the cause or re-run the failed Go jobs,
then re-run the `release` job. A failed `gh` call is retried at the next poll.

Majors from 2 on are refused, since the module paths carry no `/vN` suffix.

### Publishing

goreleaser runs inside `cmd/ark` (`cmd/ark/.goreleaser.yaml`). It builds the binaries with
`CGO_ENABLED=0` for linux and darwin and the archives.

goreleaser OSS cannot strip the `cmd/ark/` prefix from a tag. The release therefore runs under the
root tag of the same version (`GORELEASER_CURRENT_TAG=vX.Y.Z`) with `--skip=validate`, because that
tag does not point at HEAD. The GitHub release lands on `vX.Y.Z`, and `ark version` prints `vX.Y.Z`.
A version with a prerelease suffix such as `X.Y.Z-rc.1` becomes a GitHub prerelease.

Each archive holds `ark`, `LICENSE` and `README.md`. The release notes start with the upgrade note
in `cmd/ark/release-header.md` (what `v1.1.0` promises, and that a v0.4.1 repository does not
open), followed by the commit list
without `docs`, `test` and `chore` commits. To put the same note on an older release, prepend that
file to its body with `gh release edit`.

### Without CI

The same steps by hand, with goreleaser v2 and a clean tree on `main`:

1. Preview: `scripts/release.sh --dry-run X.Y.Z`
2. Tag and push: `scripts/release.sh --push X.Y.Z`
3. `git checkout cmd/ark/vX.Y.Z`
4. `GITHUB_TOKEN=<token with contents:write> task release-publish`
5. `git checkout main`

`task release-publish` checks for a clean tree and a `cmd/ark/v*` tag at HEAD before it calls
goreleaser. `task release-snapshot` builds everything locally without publishing.
