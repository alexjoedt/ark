**Upgrading from v0.4.1 or earlier (also from the retracted v1.0.0 and v1.0.1):** a repository
created by one of those builds does not open with this release, it fails with `unsupported
repository format`. There is no migration. Run `ark init` on a new location and back up again; the
old repository stays readable by the build that created it. A repository created by this release
or a later one is opened by every later release. See
[Versioning and compatibility](https://alexjoedt.github.io/ark/versioning) for which build reads
which repository.

