# Troubleshooting

This page lists the errors you're most likely to meet, what causes them, and what to do. Find your
case by the message `ark` printed or by its exit code. Every error message starts with `ark:`.

| Exit code | Meaning | Section |
|---|---|---|
| 1 | a failure that has no code of its own | depends on the message, for storage errors [S3](#s3-repositories) and [REST](#rest-repositories) |
| 2 | wrong usage, or a missing password or confirmation | [Setup](#setup-errors), [Scripts](#cron-and-scripts) |
| 3 | the repository is locked | [Locked repository](#locked-repository) |
| 4 | snapshot not found | [Snapshot IDs](#snapshot-ids) |
| 5 | missing or damaged data | [Check reports problems](#check-reports-problems) |
| 6 | wrong password | [Passwords](#passwords) |

## Setup errors

These show up on the first commands against a repository.

### `no repository given`

ark has no default repository. Set `--repo`, the `repo` key of a profile, or `ARK_REPOSITORY`.

### `repository is not initialized`

The location exists or is reachable, but it holds no repository. Usually the path is mistyped.
Check these:

- For SFTP, the path is absolute on the server. `sftp://nas/srv/ark` is `/srv/ark`, not a
  directory below the login directory.
- A new repository needs `ark init` once.

### `looks like an scp form` or `not a URI`

ark doesn't accept the scp forms `host:path` and `sftp:host:/path`. Write `sftp://host/path`. A
local path that contains a colon needs a slash in front of it, such as `./backup:old`.

### `repository path ... exists and is not empty`

`ark init` only creates a repository in an empty or missing directory. If a repository is already
there, you don't need to initialize it again. For an `s3:` or `rest:` repository, the message reads
`repository ... exists and is not empty`: the prefix already holds an object, or the served
directory a file.

### `unsupported repository format`

The repository was written by a build with another format version, or it holds something a later
release stored that this release doesn't know. The message names what it is: a format version, an
object format byte, a file type, a JSON key, or an object that doesn't decode.

- For another format version, read the repository with the build that wrote it, or create a new
  repository and back up again. ark doesn't migrate repositories.
- If the message names a key file of version 1, `v0.4.1` or an earlier build, or the retracted
  `v1.0.0` or `v1.0.1`, created the repository.
  Your password isn't the problem. Read the repository with that build, or create a new
  repository and back up again.
- If the message names a key file that doesn't decode and may be damaged, the file was cut,
  emptied, or grew: storage damage, not a later release. Put the key file back from a copy of
  the repository. Without it, nothing opens the repository unless it holds a second key file.
- For anything else, use the newer release. An older release refuses what it doesn't know
  instead of skipping it.
- If the message names a lock, a newer release holds it or left it behind. `ark unlock --force`
  removes it together with every other lock. Run it only when no ark command of any release is
  using the repository. `ark unlock` alone leaves such a lock and prints the same message. If the
  repository requires a feature your release doesn't know, the unlock is refused too: run it
  with the newer release.
- If the message names a snapshot that doesn't decode and the newer release doesn't read it
  either, `ark forget <id>` removes the snapshot.

### `repository config does not match its master key`

The password opened a key file, but the `config` object isn't the one the repository was created
with. The message says what ark saw: the config was changed or is damaged, it doesn't decode and
may be cut short, or the key file belongs to another repository. Put `config` back from a copy of
the repository. ark never rewrites it, so any copy made since `ark init` is right.

## S3 repositories

These are the usual reasons an `s3:` repository doesn't open. [S3 options](cli/index.md#s3-options)
describes where ark takes the credentials and the region from.

### `no credentials found`

ark found no key pair in `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, in the AWS credentials
file, or from IAM, and it never sends anonymous requests. Set the two variables, or check that
`AWS_PROFILE` names a profile of `~/.aws/credentials`. A cron job or a systemd unit doesn't see the
variables of your shell: give it an `--env-file`. In the middle of a run, the error means that
expired IAM credentials found no replacement, usually because the metadata endpoint didn't answer.

A key that the store doesn't know, or a wrong secret, fails later, at the first request, with the
store's message, such as `The request signature we calculated does not match the signature you
provided`.

### `the region is wrong`

The full message is `The authorization header is malformed; the region is wrong; expecting
'eu-central-1'`, or similar, with the region the store wants. `AWS_REGION` or `AWS_DEFAULT_REGION`
names another region than the bucket's. Set the region the message names, or unset both variables
so that ark asks the store.

A store that answers only requests with the bucket in the host name, `backups.s3.example.com`, can
refuse the request even with the right region, often with a message that the bucket doesn't exist.
ark puts the bucket into the path for every host except AWS S3, Google Cloud Storage, and Aliyun
OSS, and has no setting for it. Turn on path-style requests on the store, or reach it through an
endpoint that takes them.

### `The specified bucket does not exist`

The bucket in the location doesn't exist on that store. Check the bucket name, the host, and the
port in the location. Only `ark init` creates a missing bucket. Every other command fails, so a
mistyped location never fills a new bucket.

An existing bucket without a repository under the prefix fails with
[`repository is not initialized`](#repository-is-not-initialized) instead.

## REST repositories

These are the usual reasons a `rest:` repository doesn't open. [REST options](cli/index.md#rest-options)
describes the location and the token, and [`ark serve`](cli/commands.md#serve) the server.

### `access refused: 401 Unauthorized`

The full message ends with `access refused: 401 Unauthorized (check ARK_REST_TOKEN)`. The server got
no token or another one than its own. ark doesn't repeat such a request.

- Check that `ARK_REST_TOKEN` is set where ark runs. A cron job or a systemd unit doesn't see the
  variables of your shell: give it an `--env-file`. A profile hook never sees the variable.
- Compare it with the token of the server: the file of `--token-file`, or else the server's
  `ARK_REST_TOKEN`. The server reads the token only when it starts, so restart it after a change.
- `ark serve` logs `request without the right token refused` for each such request. If the line is
  missing, something in front of the server refused the request, such as a proxy with a login of its
  own. An answer 403 always comes from there.

The token isn't the password of the repository. A wrong password gives
[`wrong password or no key file matches`](#wrong-password-or-no-key-file-matches).

### `is not from an arkrest handler`

Something else answered, such as a proxy, a website, or another service on that port. The message
starts with its answer:

| Answer | Cause | Fix |
|---|---|---|
| `404 Not Found` | the host is right, but nothing is served at that path | write the path the proxy or the program uses, such as `rest:https://backup.example.com/web1` |
| `400 Bad Request` | often plain HTTP sent to an HTTPS port | write `rest:https://` |
| `413 Request Entity Too Large` | the proxy refuses a large upload; small requests still work, so only a backup fails | raise its limit, see [Behind a reverse proxy](cli/commands.md#behind-a-reverse-proxy) |
| `502 Bad Gateway`, `504 Gateway Timeout` | the proxy can't reach the server, or didn't wait long enough for it | start the server, or raise the proxy's read timeout |

Nothing was read as missing or empty, and `ark init` writes nothing at such an address.

### `404 Not Found, code "unknown_route"`

The server is right, but the location has more path than it is served at, such as
`rest:https://backup.example.com/web1/sub`. Remove the extra part. `ark serve` is served at the root,
so without a proxy the location has no path at all: `rest:http://backup.example.com:8000`.

### `is a redirect to https://..., which is not followed`

The location says `rest:http://`, and the server sends every plain HTTP request on to HTTPS. Write
`rest:https://` with the host the message names. ark doesn't follow the redirect, but it already
sent the token in plain text to get this answer. If someone could have listened, set a new token on
the server.

A redirect to another host, such as a login page, means that the location is wrong or that a login
stands in front of the server.

### `server gave HTTP response to HTTPS client`

The location says `rest:https://`, and the server speaks plain HTTP on that port. Either write
`rest:http://` and read [what that shows](cli/index.md#rest-options), or start `ark serve` with a
certificate.

### `failed to verify certificate`

The server's certificate isn't signed by a CA this machine trusts, has expired, or belongs to
another host name. The rest of the message says which. ark has no switch to skip the check. Add a
private CA to the trust store of the system. If the CA is a public one, the server may send its own
certificate without the chain.

## Passwords

### `wrong password or no key file matches`

The password doesn't open the repository. Check where ark takes it from:

```bash
ark profile show NAME        # with a profile: prints the source of every value
env | grep '^ARK_'           # without one
```

A flag beats a profile, and a profile beats the environment, so an old `ARK_PASSWORD` in your
shell doesn't override a `password-file` in a profile, but it does apply when nothing else is set.

The message ends with `or a key file is damaged`: a key file with a changed byte fails exactly
like a wrong password, and ark can't tell the two apart. If the password is right for certain, put
the files under `keys/` back from a copy of the repository.

A release up to `v0.4.1`, or the retracted `v1.0.0` or `v1.0.1`, can print this message for a
repository that another of these releases created, whatever the password. See
[Versioning and compatibility](versioning.md).

### `conflicts with`

You gave two password sources that exclude each other: a file and a command on the same level, or
`--insecure-no-password` together with any password. Remove one. See
[Password](cli/index.md#password) for the order.

### You lost the password

There is no way to recover it and no way around it. The data is encrypted with a key that only the
password unlocks.

If a machine still has the password configured, in a file or a password manager, use that machine
to set a new one with `ark key passwd`.

## Locked repository

```
ark: ... repository is locked by another operation: exclusive lock held by nas pid 4242 for 3m12s
```

Another ark process is using the repository in a way that conflicts with your command. The message
names the machine, the process, and how long it has held the lock.

- **The other process is still running.** Wait for it, or let your command wait with
  `--lock-wait 10m`.
- **An `ark mount` is open.** A mount blocks `ark prune` until you unmount it.
- **The other process crashed.** You don't have to do anything. ark ignores a lock that hasn't
  been refreshed for 30 minutes. To go on sooner, use `ark unlock --force` as described below.

`ark unlock` removes stale locks right away. `ark unlock --force` removes every lock, also one that
fails to read and those of running processes. Use it only when you're sure that no ark process is
running anywhere against this repository. Removing the lock of a running backup while you prune can cost you that backup's
data.

[Locks](concepts.md#locks) explains which commands conflict.

## Snapshot IDs

### `snapshot not found`

No snapshot has this ID or starts with this prefix. `ark snapshots` lists the IDs. Also check that
you're looking at the right repository.

### `snapshot id prefix is ambiguous`

Several snapshots start with the prefix you gave. Add a few more characters.

## Backups

### A backup was interrupted

Run it again. An interrupted backup leaves no snapshot and doesn't touch the existing ones. The
second run uploads only what the first one didn't save. A backup that is cancelled, with ctrl-c for
example, or that fails saves its progress before it exits, which can take up to 30 seconds. A
second ctrl-c exits at once and skips that. A killed process keeps only what it had saved by its
last checkpoint, about every 10 minutes.

The interrupted run can leave packs behind that no snapshot uses. `ark check` reports them as a
warning, and the next `ark prune` removes them.

### `connection lost: the server stopped answering`

Nothing arrived from the SFTP server for about a minute, so ark closed the connection instead of
waiting for it. A slow link doesn't cause this as long as the server still answers. ark doesn't
reconnect within a command. Check the network and the server, then run the command again. A backup
this ends counts as interrupted.

### `connection lost: the connection closed`

The connection to the SFTP server ended while a command ran, for example because the server
restarted. The rest of the message is the error of the connection. ark doesn't reconnect within a
command. Run the command again. A backup this ends counts as interrupted.

### A backup reads every file again

A backup skips unchanged files only when it has a parent, the newest snapshot of the same
[series](series.md). It reads everything when:

- the source name changed, for example because the directory moved or `--source` is new
- the host changed, for example a new hostname or a container that gets one per start
- you gave a `--parent` with another source name
- the parent's tree didn't load, for example because a tree pack is gone or a node has a form
  this build doesn't read

The last two cases warn and exit 7. A parent whose tree pack is damaged stops the backup with
exit 5 instead, see [`corrupt` objects](#corrupt-objects). That holds for a damaged node anywhere
in the parent's tree, also under a path the source no longer has.

Set `--source` and `--host` to fixed names if either of them isn't stable. Reading everything
again costs time but little storage, because the chunks are already in the repository.

### A backup exits 7 with `entry unreadable`

The backup stored a snapshot, but left out a file or directory that the user who runs ark isn't
allowed to read. Each one has a line on stderr:

```
warning: private/key.pem: arkfs: open /srv/app/private/key.pem: permission denied: ark: entry unreadable
```

`ark inspect <id>` shows how many entries a snapshot left out, not which. To get rid of the
warning, do one of the following:

- Run the backup as a user who can read the path, or change the path's permissions.
- Leave the path out on purpose with `--exclude`. An excluded path is never opened and doesn't
  warn.

A script that treats every non-zero exit code as a failure must accept 7 if such a snapshot is
good enough. See [Unreadable files](cli/commands.md#unreadable-files) for what is left out.

`ark snapshots` marks such a snapshot in its `WARN` column. Retention counts it like any other:
`forget --keep-last 1` keeps it over an older complete one, and warns that the kept snapshot
carries warnings. Check the warnings before a `forget --prune` removes the complete snapshot. The
count also holds a parent the backup didn't use, which leaves the snapshot complete; the output
of the backup run says which.

### A backup exits 1 with `nothing is stored`

The backup read no file below the backed-up path, most often because every directory or every
file in it turned unreadable, and stored no snapshot. A snapshot without files would otherwise
take the place of the last good one under `forget --keep-last`. The error names how many entries were left out and
the first of them. Fix the permissions, or run the backup as a user who can read the path, and run
it again.

### A backup tries to download a cloud drive

Files that exist only in iCloud or another cloud drive are downloaded when ark reads them. Add
`--exclude-cloud-files` to leave them out.

## Forget and prune

### `forget policy keeps nothing and no ids given`

`ark forget` needs to know what to keep. Give at least one keep rule, such as `--keep-last 3`, or
name the snapshot IDs to remove. To remove every matching snapshot on purpose, add `--all`.

### `forget policy keeps no snapshot of a series`

The policy would remove every snapshot of the series the message names, and ark removes nothing
at all in that case. It happens with `--keep-tag` alone, when a series has no snapshot with that
tag. Do one of these:

- Add a rule that always keeps something, such as `--keep-last 1`.
- Narrow the filters to the series that carry the tag.
- Remove the series on purpose with a filter and `--all`.

### `confirmation needed, pass --yes`

`forget`, `prune`, and `docker restore` ask before they change anything. Without a terminal there
is nobody to ask, so they stop. Add `--yes`.

### The repository doesn't shrink after forget

`ark forget` only removes snapshots. `ark prune`, or `ark forget --prune`, frees the space. Even
then, up to 5% of the repository may stay unused, and data that another snapshot still uses stays
as well. `ark info --exact` shows how much a prune would free.

## Check reports problems

`ark check` and `ark verify` exit 5 when they find missing or damaged data. The report says what
is wrong. Fix the errors before you prune.

Other commands exit 5 when they run into the damage. A `restore` or `prune` that needs a chunk or
tree that isn't stored fails with `missing chunk` or `missing tree`. Run `ark check` to see which
snapshots are affected.

### Warnings only

Warnings don't affect any snapshot, and the exit code stays 0.

| Warning | Cause | Fix |
|---|---|---|
| `objects no index lists` | a backup is running, or one didn't finish | none needed; the next `ark prune` removes them |
| an index object that doesn't open | damaged storage | the next `ark prune` rewrites the index |
| a pack `is listed by the index and not stored`, as a warning | the pack was lost, but its data has been stored again | `ark prune` or `ark repair index` drops the entry |

### `missing chunk` and the index is damaged

If check reports missing chunks together with packs that no index lists, the data is there but
the index doesn't know it. Rebuild the index:

```bash
ark repair index
ark check
```

`ark repair index` reads every pack, so on a remote repository it downloads all of them.

### `missing chunk` and a pack is gone

```
datapacks object 7c97... is listed by the index and not stored, chunks objects no stored pack holds are lost: ...
snapshot 693a...: missing chunk 63df...
```

A pack was deleted or lost on the storage. The snapshots that check names can't be restored
completely. What you can do depends on whether the original files still exist:

**If the files still exist,** back them up again:

1. Run `ark check`, if you haven't yet. It records in the repository that a pack is lost. Without
   that record, the next backup trusts its parent and skips the unchanged files.
2. Run the backup. It reads the files whose data is missing and stores that data again.
3. Run `ark check` again. If the files haven't changed since the damaged snapshots were made,
   those snapshots are complete again.
4. Run `ark prune` to drop the index entries of the lost pack.

**If the files are gone,** the damaged snapshots stay incomplete:

1. Restore what is left of them. A plain `ark restore` stops at the first file with a missing
   chunk, so restore the intact directories one by one with `--path`.
2. Remove the damaged snapshots with `ark forget <id>`.
3. Run `ark prune`. Until then, `ark check` keeps reporting the lost pack.

### `corrupt` objects

```
snapshot efdb...: corrupt chunk 6375...
```

A pack is still there, but part of it no longer decrypts. The storage changed it: a failing disk,
a bad transfer, or someone with write access. Check the storage before you trust it with new
backups.

A backup doesn't replace the damaged data on its own, because the index still lists the pack.
When the damage is in the tree of its parent, the backup stores nothing and exits 5 with
`parent snapshot <id> has a damaged tree`. A backup reads no other snapshot's tree, so without a
parent, or beside one that doesn't reach the damaged node, it can store a snapshot that shares a
damaged tree node and still exit 0 or 7. To repair the snapshots, turn the damaged pack into a
lost one:

1. Find the damaged pack. `ark check --read-packs` names every pack whose content no longer
   matches its name. So does the `sha256sum` command in
   [Check packs without ark](format.md#check-packs-without-ark), which runs on the storage host,
   without ark and without the password.
2. Move that pack out of the repository. Don't delete it yet.
3. Follow the steps for [a pack that is gone](#missing-chunk-and-a-pack-is-gone).

Every snapshot that used a chunk from that pack is affected, not only the one check named first.
Snapshots whose original files no longer exist stay incomplete.

### A pack `is not named by the hash of its bytes`

Only `ark check --read-packs` reports this. A plain `ark check` reads what the snapshots use;
`--read-packs` also reads every pack whole and compares its hash with its name. The storage
changed the pack, cut it short, or added to it.

- If check also reports a `corrupt` or `missing` object, follow the steps for
  [`corrupt` objects](#corrupt-objects).
- If it reports nothing else, every snapshot still restores. The damage is in a part of the pack
  that no snapshot reads: the table at its end, or an object that no snapshot uses.
  `ark repair index` can't read such a pack, and keeps what the index says about it.

In both cases, check the storage before you trust it with new backups. The pack stays reported
until a prune removes or repacks it.

## Cron and scripts

A command that works in your shell can fail under cron or systemd, because there is no terminal.

- **No password prompt.** The password must come from a file, a command, or the environment.
  Otherwise the command exits 2 with `no repository password given`.
- **No confirmation prompt.** `forget`, `prune`, and `docker restore` need `--yes`.
- **Another environment.** Cron doesn't load your shell profile. Variables such as
  `ARK_REPOSITORY` aren't set, and `ark` may not be on the `PATH`. Use a
  [profile](cli/profiles.md) and the full path of the binary.

With `--json`, an error is an object on stdout with a `code` field, which is easier to handle in a
script than the message. [Exit codes](cli/index.md#exit-codes) lists the codes.

## Mount

### The mount fails to start

Mounting needs FUSE: the package `fuse3` on Linux, macFUSE on macOS. See
[Platforms](mount.md#platforms).

### Ctrl-C doesn't unmount

Some process still uses the mount, often a shell whose working directory is inside it. Leave the
directory and ark unmounts within a second.

## Docker volumes

### `ark restore` refuses a snapshot

A snapshot of a Docker volume is restored with `ark docker restore`. To unpack one into a
directory, use `ark export <id> | tar x`.

### A profile is refused by `ark backup -P`

A profile that names a volume runs with `ark profile backup NAME` or `ark docker backup -P NAME`.
The error names the command to use.

## Next steps

- [Exit codes](cli/index.md#exit-codes) has the full table with the JSON codes.
- [Security](SECURITY.md) explains what ark detects when the storage is tampered with.
