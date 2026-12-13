# 0004: v0 line and release tagging

Status: accepted
Date: 2026-11-07

## Context

`v1.0.0` and `v1.0.1` were published before the exported API and the on-disk format had settled.
The Go module proxy caches a tag for good, even when it is deleted from the repository, so a
published tag cannot be taken back. At the same time ark has no users yet, and the
hardening work (crash safety, concurrent writers, performance, security) needs room to change the
API and the format without a deprecation cycle.

## Decision

- `v1.0.0` and `v1.0.1` are retracted in the `go.mod` of each tagged module (`go.mod`,
  `arkdocker/go.mod`, `cmd/ark/go.mod`). `examples` is never tagged and needs no `retract`. A
  `retract` directive is the only fix the proxy leaves.
- ark runs on the v0 line. Exported API, CLI flags and `--json` output may change between minors.
- The on-disk format may change, but `repoFormatVersion` (`config.go`) is bumped only when an older
  build would misread a repository or a newer build needs a field unconditionally. Additive,
  optional fields keep the number. There are no migrations before the freeze: a repository an
  older format wrote is re-created.
- Minor tags are cut by hand when the maintainer decides a release is due, not per merge or per
  finished body of work.
- `v1.1.0` is the first stable release and freezes the API (Go compatibility rules) and the 1.x
  on-disk format. Majors from 2 on are refused, since the module paths carry no `/vN` suffix.
- Not deleting the bad tags and re-tagging `v1.0.0`, because the proxy keeps serving the first
  content it saw.
- Not `v1.0.2` and on, because a v1 line promises compatibility the project cannot keep yet.

## Consequences

Breaking changes before `v1.1.0` are cheap and need no migration code. Embedders pin a minor and
read the release notes of the next one. `docs/releasing.md` carries the same rules for the person
cutting a tag, and `scripts/release.sh` tags the three modules in lockstep. The cost is that nothing is stable until `v1.1.0`, and the retracted versions stay
visible in `go list -m -versions` for good.

Amended 2026-12-07, before the tag: the third decision, that a bump of `repoFormatVersion` is rare
and optional fields keep the number, is narrower than it reads. An optional field is no free
addition in 1.x: a reader refuses every JSON key it has no field for, so an earlier build refuses
the object that carries one. The format version changes only when none of the moves of "How
version 1 grows" in `docs/format.md` can carry the change, and every later release reads version 1
(0051). The key file has a version of its own (0049): `v1.0.0` and `v1.0.1` wrote key file version
1 like `v0.4.1`, so the repositories of those releases are refused as ones of an earlier build.

Amended 2026-12-13, before the tag: the fifth decision split in two. The on-disk format froze
first, with `v0.5.0`, the first release that writes repository format version 1 (0048); every
release since reads what an earlier one from `v0.5.0` on wrote. `v1.1.0` stays the first stable
release and freezes the rest: the Go API, CLI flags, `--json` output, exit codes and environment
variables. `docs/versioning.md` states the promise and what lies outside it, `docs/upgrading.md`
the breaks between `v0.5.0` and `v1.1.0`. "Nothing is stable until `v1.1.0`" above holds for the
API and the CLI only.
