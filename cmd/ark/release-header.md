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
