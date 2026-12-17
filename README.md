<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/ark-logo-dark.svg" />
    <img src="assets/ark-logo-light.svg" alt="ark logo: a paper boat next to the word ark" width="320" />
  </picture>
</p>

# ark

Deduplicated, compressed and encrypted backups of directories and Docker volumes in a local, SFTP,
S3 or REST repository, as a Go library with a CLI on top. A Go program can plug in its own Source or Sink.

**Documentation: <https://alexjoedt.github.io/ark/>**

> [!NOTE]
> The on-disk repository format is stable: version 1 is frozen since `v0.5.0`. A repository that
> `v0.4.1` or an earlier build, or the retracted `v1.0.0` or `v1.0.1`, created doesn't open with
> `v0.5.0` or later. The Go API, CLI flags, `--json` output, exit codes and environment variables
> are stable from `v1.1.0` on. See [Versioning](https://alexjoedt.github.io/ark/versioning).

ark backs up anything you can walk as a tree of files: a directory, a Docker volume, a database dump,
an API export. Content is split with FastCDC, stored once, compressed with zstd and encrypted.

- `github.com/alexjoedt/ark` is the library module: the core package `ark`, the backends `arklocal`,
  `arksftp` and `arkmem`, `arkuri`, `arkfs` for directories, `arkprofile`, `arkfind`, `arkglob`
  and the conformance suites in `arktest`.
- `github.com/alexjoedt/ark/arkdocker` adds Docker volumes, in its own module so the Docker SDK stays
  out of the core.
- `github.com/alexjoedt/ark/arks3` is the S3 backend, in its own module so the S3 client stays out
  of the core.
- `github.com/alexjoedt/ark/arkrest` reaches a repository over HTTP: the client backend and an
  `http.Handler` that serves any backend, in its own module at v0.
- `github.com/alexjoedt/ark/cmd/ark` is the `ark` binary, a restic-style CLI. `ark serve` puts a local
  repository behind HTTP.

## Install

Download the archive for your platform from the
[GitHub releases](https://github.com/alexjoedt/ark/releases): Linux and macOS (darwin), each on
amd64 and arm64. Every release has a SHA-256 checksums file beside the archives; the archives are
not signed. Or build the CLI from source:

```bash
go install github.com/alexjoedt/ark/cmd/ark@latest
ark version    # ark v1.1.0 (go1.27.5, 2026-12-11T10:00:00Z, 3b01c21...)
```

Release notes are on [GitHub releases](https://github.com/alexjoedt/ark/releases). Coming from
`v0.5.0`, see [Upgrading from v0.5.0](https://alexjoedt.github.io/ark/upgrading).

The library:

```bash
go get github.com/alexjoedt/ark
```

## Quick start

CLI:

```bash
export ARK_REPOSITORY=/srv/ark        # or sftp://backup@nas/srv/ark, s3:https://host/bucket/ark, rest:https://host/ark
export ARK_PASSWORD_FILE=/etc/ark/password

ark init
ark backup /etc --tag daily
ark snapshots
ark restore <id> /tmp/etc-restore
ark forget --keep-daily 7 --keep-weekly 4 --prune
```

Library:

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

## Documentation

- [Getting started](https://alexjoedt.github.io/ark/getting-started): repository, password, first backup, restore, retention
- [How ark works](https://alexjoedt.github.io/ark/concepts): snapshots, deduplication, forget and prune
- [CLI](https://alexjoedt.github.io/ark/cli/): every command and flag, [profiles](https://alexjoedt.github.io/ark/cli/profiles), exit codes
- [Library](https://alexjoedt.github.io/ark/library): packages, [backends](https://alexjoedt.github.io/ark/library/backends), [sources and sinks](https://alexjoedt.github.io/ark/library/sources-and-sinks), examples
- [Series](https://alexjoedt.github.io/ark/series), [Labels](https://alexjoedt.github.io/ark/labels), [Retention policies](https://alexjoedt.github.io/ark/retention)
- [Docker volumes](https://alexjoedt.github.io/ark/docker), [Mount](https://alexjoedt.github.io/ark/mount), [Troubleshooting](https://alexjoedt.github.io/ark/troubleshooting)
- [Repository format](https://alexjoedt.github.io/ark/format), [Security](https://alexjoedt.github.io/ark/SECURITY), [Versioning](https://alexjoedt.github.io/ark/versioning)

The same pages are in [docs/](docs/), along with [how a release is cut](docs/releasing.md).

## Development

Six modules in one workspace: the root, `arkdocker/`, `arkrest/`, `arks3/`, `cmd/ark/` and the
untagged `examples/`.

```bash
task test    # go test across the workspace, then go mod verify
task modules # build and tidy-check the root module outside the workspace, as CI does
task api     # check the exported API against testdata/api; ARK_UPDATE_GOLDEN=1 regenerates it
task vet
task lint    # golangci-lint in each tagged module
task build   # builds bin/ark
task tidy    # tidies every module and syncs the workspace
```

`go build ./...` stops at the root module. Use `go build github.com/alexjoedt/ark/...`.

## License

Apache License 2.0, see [LICENSE](LICENSE).

## Disclaimer

Use ark at your own risk. You are responsible for your data, including verifying that backups are
complete and restorable. The developer and contributors accept no liability for data loss,
corruption or any other damage resulting from the use of this software. See the warranty and
liability sections of the [LICENSE](LICENSE).
