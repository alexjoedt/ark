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
