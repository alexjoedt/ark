# CLI overview

`ark` is the command line on top of the library. This page covers what every command shares: the
repository, the password, the global flags, the environment, the output, and the exit codes.

- [Commands](commands.md) describes each command.
- [Profiles](profiles.md) describes profile files and scheduling.
- `ark <command> --help` lists the flags of a command.

Install the binary from a release archive or with Go:

```bash
go install github.com/alexjoedt/ark/cmd/ark@latest
```

`ark version` and `ark --version` print the same line:

```
ark v1.1.0 (go1.27.5, 2026-12-11T10:00:00Z, 3b01c21ae5d6...)
```

`ark version --json` prints `version`, `commit`, `date`, `go` and `format`, the repository format
version this build writes. A release build sets them. A `go install pkg@version` build takes only the
version from the build info; commit and date are `unknown` there, and a build inside a checkout
takes the commit and the commit time. The version always starts with `v`, a build without
a module version prints `(devel)`.

## Repository

A command takes the repository from the first of these that is set. There is no default.

1. `--repo URI`
2. the `repo` key of a profile
3. `ARK_REPOSITORY`

`ark profile list`, `ark profile show`, and `ark version` need neither a repository nor a
password. `ark serve` needs a local directory and no password. `ark docker volumes` opens a repository only when one is configured.

### Locations

| Form | Backend |
|---|---|
| `/srv/ark` or `local:///srv/ark` | a local directory |
| `sftp://host/srv/ark` | a directory over SFTP; user and port from `~/.ssh/config` or the defaults |
| `sftp://user@host/srv/ark` | the same as `user` |
| `sftp://user@host:2222/srv/ark` | user and port in the URI |
| `s3:https://host/bucket/prefix` | the keys under `prefix` in an S3 bucket, over HTTPS; see [S3 options](#s3-options) |
| `s3:http://host:9000/bucket` | the root of an S3 bucket, over plain HTTP |
| `rest:https://host/path` | a repository that [`ark serve`](commands.md#serve) or a program with the `arkrest` handler serves, over HTTPS; see [REST options](#rest-options) |
| `rest:http://host:8000` | the same over plain HTTP |

- The path after the host is absolute on the server. `sftp://host/srv/ark` is `/srv/ark`, not a
  path below the login directory.
- The scp forms `host:path`, `user@host:path`, and `sftp:host:/path` are rejected.
- A location ark can't use, such as an unknown scheme, `sftp://` without a host, or a query
  parameter that isn't in the table below, exits 2 before anything is opened. `local://` takes no
  query parameters.
- A URI takes no fragment: `local:///srv/ark#x` exits 2. Write a `#` in the path of a URI as
  `%23`, as in `local:///srv/ark%23x`; a plain path such as `/srv/ark#x` needs no escape. A query
  parameter given twice and a query with a `;` exit 2 as well.
- A colon before the first `/` makes a location remote. A local path that contains a colon needs
  a slash in front of it: `./host:path` or `/srv/a:b`.

### S3 options

An `s3:` location is `s3:https://host[:port]/bucket[/prefix]`, or `s3:http://` for plain HTTP.
`ark init` creates a missing bucket; every other command fails on one.

- The prefix is taken literally. One trailing `/` is dropped; an empty segment, as in `a//b`, and
  a segment that starts with a dot, such as `..`, exit 2.
- An `s3:` location takes no user, password, query, or fragment, and `s3://host/bucket` and
  `s3:host/bucket` exit 2.
- `s3:http://` sends every request in plain text. Use it only on a network you trust, such as a
  store on the same host.

Credentials come from the first of these that holds a key pair:

1. `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, with an optional `AWS_SESSION_TOKEN`
2. the AWS shared credentials file, `~/.aws/credentials` or `AWS_SHARED_CREDENTIALS_FILE`, under
   the profile `AWS_PROFILE` or `default`
3. IAM: an EC2 instance role, an ECS task role, or a web identity token

Without credentials, a command exits 1; ark never sends anonymous requests. The region comes from
`AWS_REGION`, then `AWS_DEFAULT_REGION`; with neither, ark asks the store. `ark init` creates a
missing bucket in that region, or in `us-east-1` when none is set.

```bash
export AWS_ACCESS_KEY_ID=backup-web1
export AWS_SECRET_ACCESS_KEY=...
ark init -r s3:https://s3.example.com/backups/web1
```

[S3](../library/backends.md#s3) lists the tested stores and what the backend leaves out.

### REST options

A `rest:` location is `rest:https://host[:port][/path]`, or `rest:http://` for plain HTTP. It's the
URL the server is reached at, with `rest:` in front. Without a port, it's 443 for HTTPS and 80 for
HTTP, while `ark serve` listens on 8000 by default.

- One trailing `/` is dropped. An empty segment, as in `a//b`, and the segments `.` and `..` exit 2.
- A `rest:` location takes no user, password, query, or fragment.
- The token comes from `ARK_REST_TOKEN`, never from a flag or the location. Without one, ark sends
  none. A scheduled job gets it through an [env file](#env-file).
- The server's certificate must be valid for the host and signed by a CA the system trusts. ark has
  no option for a private CA: add it to the system's trust store.
- `rest:http://` sends the token in plain text, and whoever has it can delete the repository. Use it
  only on a network you trust. The backups themselves are encrypted before they're sent.
- ark uses the proxy in `HTTP_PROXY` for `rest:http://` and the one in `HTTPS_PROXY` for
  `rest:https://`, except for hosts in `NO_PROXY`. The first one sees the token, the second doesn't.
- ark follows no redirect. Write the location with `https://` if the server redirects to it.

A command repeats a request after a broken connection or a temporary error of the server, up to ten
times with about 75 seconds of waiting, so it outlasts a restart of the server. If the server has
never answered, the command fails after about 8 seconds.

```bash
export ARK_REST_TOKEN=...
ark snapshots -r rest:https://backup.example.com/web1
```

### SFTP options

Options that aren't secret go into the URI as query parameters:

| Parameter | Meaning | Default |
|---|---|---|
| `known_hosts=FILE` | the file the host key is checked against | `~/.ssh/known_hosts` |
| `identity=FILE` | the private key file | see below |
| `insecure=1` | skip the host key check; `1`, `t`, `T`, `true`, `TRUE`, and `True` turn it on, `0`, `f`, `F`, `false`, `FALSE`, and `False` off | off |

A user, port, or identity that the URI leaves out comes from the host's entry in `~/.ssh/config`,
then from `/etc/ssh/ssh_config`. ark reads `User`, `Port`, `IdentityFile`, and `HostName` there; a
`HostName` replaces the host. `Match` blocks are ignored with a warning. Without an entry, the user is the current user and the port is 22.

ark tries these ways to authenticate, in order:

1. the keys of a running ssh-agent (`SSH_AUTH_SOCK`)
2. the identity file, or without one the default keys `id_rsa`, `id_ecdsa`, and `id_ed25519` in
   `~/.ssh`
3. the password in `ARK_SFTP_PASSWORD`

`ARK_SFTP_KEY_PASSPHRASE` unlocks an encrypted key file. Secrets never go into the URI.

## Password

The password comes from the first source that is set:

| Order | Source | Flag, profile key, or variable |
|---|---|---|
| 1 | a file | `--password-file` |
| 1 | the output of a shell command | `--password-command` |
| 2 | the profile | `password-file`, or `password-env` naming a variable |
| 3 | a file or command named in the environment | `ARK_PASSWORD_FILE`, `ARK_PASSWORD_COMMAND` |
| 4 | the environment | `ARK_PASSWORD` |
| 5 | a prompt, on a terminal only | every command asks once, `ark init` twice |

- A file or command output loses one trailing `\n` or `\r\n`.
- A password file that group or others can read, mode `0644` for example, gets a warning on stderr
  and is still read. Only the warning for others advises `chmod 600`; a file only its group can
  read, such as `root:backup 0640` for a service user, gets a warning without it. `--quiet` hides
  it. It applies to every file source: `--password-file`, `ARK_PASSWORD_FILE`, a profile's
  `password-file`, and `--new-password-file`. Docker and Kubernetes secret files are `0444` or
  `0644` by default, so they trigger it; set a `mode` of `0400` on the secret where you can. An
  `--env-file` is not checked for readability.
- A command runs with `sh -c` and shares stdin and stderr. A non-zero exit fails the ark command.
- A file and a command on the same level conflict. Exit 2.
- Without a source and without a terminal, a command exits 2.

There is no `--password` flag, it would show in the process list.

`ark key passwd` changes the password. See [Commands](commands.md#key-passwd).

### Repositories without a password

`--insecure-no-password`, the profile key `insecure-no-password: true`, and
`ARK_INSECURE_NO_PASSWORD=1` stand for a repository that has no password. Anyone with access to
the storage can read such a repository.

This setting isn't a step in the order above. It conflicts with every password source on every
level, and giving both exits 2.

## Global flags

Global flags go before or after the command name. `ark --json snapshots` and `ark snapshots --json`
are the same.

| Flag | Meaning |
|---|---|
| `--repo URI`, `-r` | the repository; env `ARK_REPOSITORY` |
| `--profile NAME`, `-P` | fill the flags from the profile NAME, see [Profiles](profiles.md) |
| `--profile-file FILE`, `-f` | fill the flags from the profile in FILE; with `-P`, exit 2 |
| `--password-file FILE` | read the password from FILE, `-` names a file called `-`, not stdin; env `ARK_PASSWORD_FILE` |
| `--password-command COMMAND` | read the password from the output of `sh -c COMMAND`; env `ARK_PASSWORD_COMMAND` |
| `--insecure-no-password` | the repository has no password; env `ARK_INSECURE_NO_PASSWORD` |
| `--json`, `-j` | machine-readable output on stdout, logs on stderr |
| `--verbose`, `-v` | debug logs and progress per file |
| `--quiet`, `-q` | errors only, no progress; with `--verbose`, exit 2 |
| `--env-file FILE` | load environment variables from FILE before the flags are read; a variable that is already set wins; see [Env file](#env-file) |
| `--lock-wait DURATION` | wait up to DURATION for a repository lock instead of failing at once; default 0; a negative value exits 2; `m` is minutes, see [Durations](#durations) |
| `--concurrency N` | the most backend operations the stage that moves data runs at a time, at least 1; default twice the CPU count; a run has up to two more in flight |

### Env file

An env file holds one entry per line:

- `KEY=VALUE`, with `KEY` made of letters, digits and `_` and not starting with a digit, and
  `export ` allowed in front of `KEY`
- Blank lines and lines that start with `#` are ignored. There are no inline comments: a `#` in a
  value is part of it.
- Space and tabs around an unquoted value are dropped, and the line may end in CRLF.
- A value wholly enclosed in `'...'` or `"..."` loses the quotes, and what is inside stays as it
  is, spaces included. There are no escapes and no values over several lines.
- `$` is a plain character everywhere: `ARK_PASSWORD=p$HOME` sets the password `p$HOME`, and
  nothing is expanded.
- The first `=` ends the name, so a value may hold more of them.

Any other line, such as one without `=`, one with a name that doesn't fit or an unclosed quote,
exits 2 with the file and the line number, never the value. A key that appears twice exits 2 too.
A variable that is already set in the environment wins over the file. This syntax is part of the
promise in [Versioning](../versioning.md): a minor release doesn't change what a valid line sets.

An env file can set `ARK_PASSWORD_COMMAND`, so ark refuses one that someone else could have
written. A missing file, a file that doesn't parse, and the files below exit 2 before any variable
is set:

- a file writable by the group or by others
- a file owned by someone other than you or root
- a line with a NUL byte in its value

Under `sudo`, you're root, so the env file must belong to root: a file of the user who ran `sudo`
is refused. A file on a file system without Unix permissions, such as FAT, exFAT, or SMB, reports
every file as writable by all and is refused, and so is a file mounted into a container from a host
user other than the container's. Copy the file to a Unix file system you own instead.
`/dev/null` and other character devices skip the check.

## Durations

Every flag and profile key that takes a duration is in this table. The unit `m` means months in
the first group and minutes in the second, so `5m` is five months after `--keep-within` and five
minutes after `--lock-wait`.

| Flag, profile key | Syntax | Examples |
|---|---|---|
| `--keep-within`, `--keep-within-hourly`, `--keep-within-daily`, `--keep-within-weekly`, `--keep-within-monthly`, `--keep-within-yearly`, and the `forget` keys of the same names | whole numbers of `y` (years), `m` (months, up to 11), `d` (days) and `h` (hours), each at most once and in that order; no `s`, no minutes | `30d`, `72h`, `1y6m` |
| `--lock-wait`, `lock-wait` | a Go duration: numbers with `ns`, `us`, `ms`, `s`, `m` (minutes) and `h`, in any order; `0` waits not at all, and a profile writes it `0s`, since `lock-wait: 0` exits 2 | `30s`, `5m`, `1h30m` |
| `--stop-timeout`, `backup.stop-timeout` | a Go duration, as `--lock-wait`, in whole seconds, rounded up | `30s`, `2m` |

`--time` is a time, not a duration: see [Backdated snapshots](commands.md#backdated-snapshots).

## Sizes

`--chunk-min`, `--chunk-avg`, `--chunk-max`, and `--cache` take a SIZE: a number, then a unit.

- The number may have a fraction, such as `1.5M`. The result is rounded down to whole bytes and
  must be at least 1 byte; `--cache 0` is the one exception, it turns the cache off.
- The unit is `K`, `M`, `G`, `T`, `P`, or `E`, in either case, alone or followed by `B`, `i`, or
  `iB`. Every unit is binary: `MB`, `M`, and `MiB` each mean 1048576 bytes, never 1000000.
- A number without a unit, or with `B` alone, is bytes: `4096`.
- A space between number and unit is allowed: `2 MB`.
- Anything else exits 2, such as `1e3`, `-1`, or `1x`.

## Environment variables

| Variable | Meaning |
|---|---|
| `ARK_REPOSITORY` | the repository, as `--repo` |
| `ARK_PASSWORD` | the password itself |
| `ARK_PASSWORD_FILE` | a file that holds the password, as `--password-file` |
| `ARK_PASSWORD_COMMAND` | a shell command that prints the password, as `--password-command` |
| `ARK_INSECURE_NO_PASSWORD` | `1` for a repository without a password; also `t`, `T`, `true`, `TRUE`, or `True`; `0`, `f`, `F`, `false`, `FALSE`, `False`, or empty for one with a password; anything else exits 2 |
| `ARK_NEW_PASSWORD` | the new password for `ark key passwd` |
| `ARK_SFTP_PASSWORD` | the SSH password of an `sftp://` repository |
| `ARK_SFTP_KEY_PASSPHRASE` | the passphrase of an encrypted SSH key file |
| `ARK_REST_TOKEN` | the bearer token of a `rest:` repository, and the one [`ark serve`](commands.md#serve) asks for |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN` | the key pair of an `s3:` repository; see [S3 options](#s3-options) |
| `AWS_SHARED_CREDENTIALS_FILE`, `AWS_PROFILE` | the AWS credentials file and the profile in it |
| `AWS_REGION`, `AWS_DEFAULT_REGION` | the region of an `s3:` repository's bucket |
| `DOCKER_HOST` | the Docker daemon of `ark docker`, as `--docker-host` |
| `XDG_CONFIG_HOME` | the base of the profile directory; else `~/.config` |
| `TZ` | the time zone `ark forget` counts days, weeks, months, and years in |

Profile hooks see `ARK_PROFILE`, `ARK_COMMAND`, and `ARK_ERROR`. `ARK_COMMAND` is `backup` for
`ark backup`, `ark docker backup`, and `ark profile backup`, and `forget` for `ark forget`. See
[Hooks](profiles.md#hooks).

## Output

Without `--json`:

- Results go to stdout as tables and text.
- Progress and logs go to stderr.
- On a terminal, long commands draw a live progress block. `--quiet` turns it off.

With `--json`:

- Results go to stdout as JSON, logs to stderr. [JSON output](json.md) lists the keys of every
  command.
- An error is an object on stdout:

  ```json
  {
    "error": {
      "code": "not_found",
      "message": "restore abcd: ark: snapshot not found: abcd"
    }
  }
  ```

- `ark verify`, `ark check`, and `ark repair index` print their report object instead of an error
  object, and still exit 5 when it lists damage. `ark check --read-packs` prints it and exits 1
  when it lists no damage but a pack it couldn't read.
- `ark profile list` prints its entries, a broken profile with its `error`. When no profile
  loads, it exits 1 without an error object.

### Confirmation

`forget`, `prune`, and `docker restore` ask for confirmation on a terminal. Without a terminal,
and always with `--json`, they exit 2 unless `--yes` is set.

## Exit codes

| Exit code | JSON `code` | Meaning |
|---|---|---|
| 0 | | success |
| 1 | `error` | any other failure, also a write to stdout that fails, such as to a full device or a closed pipe |
| 2 | `usage` | usage error, see below |
| 3 | `locked` | the repository is locked by another process |
| 4 | `not_found`, `ambiguous_id` | snapshot not found, an ID prefix matches several, or a path of `ls` or `restore --path` matches nothing in the snapshot |
| 5 | `verify_failed` | damage, see below |
| 6 | `wrong_password` | wrong password |
| 7 | | `backup` stored a snapshot, but left out entries it couldn't read or that changed while it ran; `restore` or `docker restore` skipped an entry or couldn't set all of its metadata, see below |

Exit 2 covers:

- a bad flag or argument, also `help` with an unknown command
- a value out of range: `--concurrency` below 1, a negative `--lock-wait` or `--stop-timeout`, an
  empty `--tag` of `backup`, `snapshots`, `find` or `forget`, or chunk sizes `init` can't store
- a repository location ark can't use
- a bad profile
- a conflicting password source
- an empty password from a file, command, or prompt
- passwords that don't match at the prompt
- no password without a terminal
- a forget policy without a keep rule
- a missing confirmation

Exit 5 covers:

- `verify` or `check` found damage
- `repair index` found an unreadable pack
- a read hit a corrupt object or config
- a `restore` or `prune` needs a chunk or tree that isn't stored
- a `backup` found its parent's tree damaged, before it stored anything

Exit 7 is for `backup` and `restore`. For `backup`, the snapshot is stored, and a file that changed while it was read,
or was swapped before it was opened, is left out or stored as far as it was read. A file or
directory that the user who runs ark isn't allowed to read is left out too, see
[Unreadable files](commands.md#unreadable-files). A backup also
exits 7 when it takes no files from a parent: none was found because a manifest was refused or
unreadable, the parent belongs to another source, or the parent's tree didn't load. A parent
whose tree pack is damaged exits 5 instead, see
[`corrupt` objects](../troubleshooting.md#corrupt-objects). `backup` prints one
`warning: <path>: <reason>` line per entry and one `warning:` line for the parent on stderr, also
with `--json` and `--quiet`, and `--json` carries them in `warnings`. A backup that fails after it
saw such entries prints the same lines before its error.

`restore` exits 7 when it skipped an entry, a device node without root for example, or restored an
entry without all of its mode, mtime, extended attributes or, as root, owner; see
[restore](commands.md#restore). It prints one `warning:` line per entry, also with `--json` and
`--quiet`, and `--json` carries them in `skipped` and `warnings`. Owners not set without root
don't count. `docker restore` exits 7 for a skipped entry the same way; its `warnings` stay
empty.

Ctrl-C, SIGTERM and SIGHUP, which a dropped ssh session sends, stop the command the same way: it
releases its lock, `docker` restarts the containers it stopped, and ark exits 1. `mount` unmounts
and exits 0. A second Ctrl-C or SIGTERM quits at once. A second SIGHUP changes nothing: a dropped
session sends more than one. Started with SIGHUP ignored, as `nohup` does, ark keeps running
through it. When the reader of stdout or stderr goes away, as in `ark export ID | head`, the
command stops the same way and exits 1 without an error line. A command that had already failed
with an exit code of its own keeps that code.

[Troubleshooting](../troubleshooting.md) lists the common errors by message.
