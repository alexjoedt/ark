# Commands

This page is the reference for every `ark` command: its arguments, its flags, and what it does.
The [global flags](index.md#global-flags) apply to all of them. `ark <command> --help` prints the
same flags in the terminal.

Conventions on this page:

- `<id>` is a snapshot ID or a unique prefix of one.
- Every command needs a repository and a password, see [CLI overview](index.md). The exceptions
  are `ark profile list`, `ark profile show`, `ark version`, `ark serve`, which needs a
  repository location but no password, and `ark docker volumes`, which opens a repository only when
  one is configured.

| Command | Purpose |
|---|---|
| [`init`](#init) | create an empty repository |
| [`backup`](#backup) | back up a directory |
| [`restore`](#restore) | restore a snapshot into a directory |
| [`snapshots`](#snapshots) | list snapshots |
| [`ls`](#ls) | list the files in a snapshot |
| [`find`](#find) | find files in snapshots by pattern |
| [`mount`](#mount) | serve every snapshot read-only through FUSE |
| [`inspect`](#inspect) | show one snapshot in detail |
| [`info`](#info) | show what a repository holds |
| [`debug node`](#debug-node) | print a stored tree node as JSON |
| [`forget`](#forget) | remove snapshots by ID or policy |
| [`prune`](#prune) | delete packs that no snapshot references |
| [`repair index`](#repair-index) | rebuild the index from the stored packs |
| [`verify`](#verify) | verify one snapshot |
| [`check`](#check) | verify every snapshot |
| [`export`](#export) | write a snapshot as a tar archive |
| [`import`](#import) | read a tar archive written by `export` as a new snapshot |
| [`unlock`](#unlock) | remove stale repository locks |
| [`serve`](#serve) | serve a local repository directory over HTTP, for `rest:` locations |
| [`docker`](#docker) | list, back up, and restore Docker volumes |
| [`key passwd`](#key-passwd) | change the repository password |
| [`profile`](#profile) | list profiles, show their values, and run their backup |
| `version` | print version information |

## init

```
ark init [--chunk-min SIZE] [--chunk-avg SIZE] [--chunk-max SIZE]
```

Writes the repository config and a key file sealed with the password.

- Fails if the repository directory, local or over SFTP, exists and isn't empty.
- Without a password (`--insecure-no-password`, the profile key, or the variable) it creates the
  repository and warns on stderr that anyone with access to the storage can read it. `--quiet`
  hides the warning; `--json` output doesn't change.
- The chunk sizes default to 256KiB, 1MiB, and 4MiB. They are stored in the repository and can't
  be changed later.
- `--chunk-avg` must be a power of two, and `--chunk-max` can be at most 64MiB. SIZE is in
  [Sizes](index.md#sizes).

## backup

```
ark backup [options] <path>
```

Backs up the directory at `<path>` as one snapshot. Prints the summary on stderr and the full
snapshot ID on stdout.

A `<path>` that is a regular file is backed up as that one file: the snapshot holds it under its
name, and `ark restore` writes it as `<target>/<name>`. Its series is named by the file's absolute
path, so `ark backup /etc/hosts` is a series of its own beside `/etc`, and `--source` overrides the
name. `--exclude` and `--exclude-file` on a file, from flags or a profile, exit 2.

A `<path>` that is a symlink is followed, to a directory or to a regular file; symlinks below the
root stay links. The series is named by the path of the link, not of its target, so it survives a
moved target. A symlink whose target does not exist fails with an error that says so.

| Flag | Meaning |
|---|---|
| `--tag TAG`, `-t` | add a tag; repeatable; a comma splits the value, so `-t a,b` is two tags; an empty tag exits 2 |
| `--comment TEXT`, `-c` | free text stored with the snapshot |
| `--source NAME`, `-s` | the source name; default: the absolute path, or with `-P` the profile's `backup.source` |
| `--host NAME` | the host; default: the machine's hostname |
| `--label KEY=VALUE` | record a label; repeatable; see [Labels](../labels.md) |
| `--parent ID` | use this snapshot as the parent |
| `--time TIME` | the time of the snapshot instead of now, as `"2006-01-02 15:04:05"` in local time or as RFC 3339, such as `2026-12-11T10:00:00Z` |
| `--exclude PATTERN`, `-e` | leave out paths that match PATTERN; repeatable |
| `--exclude-file FILE` | read exclude patterns from FILE; repeatable; `-` names a file called `-`, not stdin |
| `--exclude-cloud-files` | leave out files that exist only in the cloud |
| `--dry-run`, `-n` | show what the backup would add, store nothing; see [Dry run](#dry-run) |

The parent is the newest snapshot of the same [series](../series.md): the same source type, source
name, and host. `--parent` overrides it.

### Dry run

`--dry-run` runs the backup as a real one does and stores nothing but its lock, as restic's
`backup --dry-run` does. It reads every changed file, chunks, compresses, and encrypts it, and
looks it up against the parent and the index, so it takes about as long as the backup.

- The summary shows `none, dry run` for the snapshot and `would add` for the data new after
  deduplication. Nothing goes to stdout. `--verbose` lists every path as a backup does.
- `--json` prints the [backup object](json.md#ark-backup) with an empty `id` and `"dry_run": true`.
- Warnings and exit 7 are those of the backup.
- It takes the shared lock, so it runs beside other backups.
- The hooks of a profile don't run.

### Backdated snapshots

`--time` dates a backup of data as it was at an earlier time. It takes the form `"2006-01-02
15:04:05"` in local time, or RFC 3339 with its own zone, such as `2026-12-11T10:00:00Z` or
`2026-12-11T11:00:00+01:00`: the `created_at` that `ark snapshots --json` prints goes back in as
it is. RFC 3339 without a zone is refused.

- `ark snapshots` shows this time, and `ark forget` counts the snapshot in its hour, day, week,
  month, and year.
- The parent is still the newest snapshot of the series by time, so a snapshot can be dated before
  its parent.
- A time in the future is refused. Exit 2.
- A time that the local clocks skip when daylight saving time starts is refused. Exit 2.
- For an hour that the clocks show twice when daylight saving time ends, either of the two is
  taken. Both count in the same hour.

### Excludes

```bash
ark backup ~ -e node_modules -e '*.tmp' -e /Library --exclude-file ~/.config/ark/excludes
```

- A pattern uses `path.Match` syntax per path component (`*`, `?`, `[...]`), plus `**` for any
  number of components. The separator is `/` on every OS.
- A pattern without a leading `/` matches at any depth. `node_modules` leaves out every directory
  of that name.
- A leading `/` anchors the pattern at the backed-up directory, not at the file system root. In the
  example, `/Library` matches only `~/Library`.
- A matched directory is left out with everything below it.
- A comma stays part of the pattern. `-e 'a,b'` is one pattern.
- An exclude file holds one pattern per line. Surrounding whitespace is trimmed. Blank lines and
  lines that start with `#` are skipped.
- A bad pattern exits 2 before the repository is opened.
- The patterns are stored with the snapshot. `ark inspect` shows them.

`--exclude-cloud-files` skips files that exist only in the cloud, so a backup doesn't download a
whole cloud share. That covers iCloud `.name.icloud` placeholders, and on macOS every dataless File
Provider entry.

Differences from restic: no `!` negation, no `$VAR` expansion in exclude files (`$` stays literal),
and `/` anchors at the backed-up directory instead of the file system root.

### A repository inside the source

A local repository that lies in the backed-up directory is left out of the backup, so the
repository does not store itself. The repository is matched by device and inode, so a repository
named through a symlink is left out too, and a different repository in the directory is backed up
like any other files. ark says so in one line on stderr, which `--quiet` hides. The snapshot does
not record it, and `--json` prints no extra key.

- Backing up the repository directory itself or a directory inside it is refused. Exit 2.
- An SFTP repository changes nothing, even when it is the same directory over SFTP to localhost.
- A second mount of the same file system is not recognized.

### Unreadable files

A file or directory that the user who runs ark isn't allowed to read doesn't fail the backup. ark
leaves it out, stores everything else, and exits 7.

- A file that can't be opened is left out, with every hardlink to it.
- A directory that can't be listed is left out with everything below it.
- A directory that can be listed but not searched, mode `0600` for example, is stored without
  its entries. Each entry gets a warning of its own.
- A name that disappears between the listing of its directory and the read is left out as
  changed.

Each entry gets one `warning: <path>: <reason>` line on stderr, also with `--json` and `--quiet`.
The snapshot stores the count: `--json` has it in `stats.warnings` and the lines in `warnings`,
and `ark inspect` shows it later. The paths themselves aren't stored, so keep the output of the
run if you need them.

A backup that leaves out at least one entry and keeps no file below `<path>` stores no snapshot
and exits 1, as for a `<path>` that can't be listed: such a snapshot would hold no file content,
and `forget` would count it like the good one before it. Directories, symlinks and other entries
kept beside the unreadable files don't count. A `<path>` that is empty, with nothing left out,
still stores its empty snapshot. One file read beside unreadable directories is enough to store
the snapshot, with its warnings.

Only a missing permission is skipped. Any other read error, an I/O error for example, fails the
backup with exit 1 and stores no snapshot, and so does a `<path>` that can't be listed itself. A
path that matches an exclude pattern is never looked at and gets no warning. A file that the
parent snapshot already holds unchanged isn't opened, so it stays in the snapshot without a
warning.

### Summary

```
  snapshot   4f9c2a1e
  files      548 974  (530 112 unchanged, 3 skipped)
  size       9.2 GiB
  new        6.7 GiB, stored as 3.4 GiB
```

| Line | Meaning |
|---|---|
| `snapshot` | the short ID of the new snapshot |
| `files` | regular files, plus every further name of a hardlinked file; the note appears when files were taken unchanged from the parent, skipped or warned of (entries that changed while the backup ran or that it couldn't read) |
| `size` | the bytes of every regular file in the tree, a file under several names counted once; unchanged files count too |
| `new` | the raw size of the distinct chunks this run wrote |
| `stored as` | what those chunks take in the repository, compressed and encrypted |

- A chunk counts once in `new`, however often it occurs. `new` therefore stays below `size` even
  on an empty repository when several files hold the same content.
- Directory and file metadata count in neither `new` nor `stored as`.

Differences from restic:

- restic's "processed" counts the bytes of a hardlinked file once per name, so on a tree with
  hardlinks, for example a Cargo `target/` directory, it comes out above `size`.
- restic's "Added to the repository" and its stored size include the tree blobs, which are a few
  MiB even for large trees. They don't include pack overhead.
- The chunkers cut at different places (ark: 256 KiB to 4 MiB, restic: 512 KiB to 8 MiB with a
  chunker polynomial picked per repository), so the two find different duplicate chunks. restic's
  "Added" can come out a few percent above or below `new`, and differs between two restic
  repositories of the same tree.

## restore

```
ark restore [options] <id> <dest>
```

Restores a snapshot into `<dest>`. The directory is created if missing. Existing files are
overwritten: an entry already at a restored path is removed and created anew, never written
through, so a symlink there doesn't lead the restore out of `<dest>`. An entry that can't be
removed, for example in a read-only directory the snapshot doesn't hold, fails the restore of that
path. A directory stays where the snapshot holds a directory.

A regular file is written under the name `.ark-tmp-<name>-<random>` in its directory and renamed to
its name once it is whole, so a restore that fails or is killed never leaves a partial file under a
name of the snapshot. A restore that is killed can leave such a temp file behind; delete it by hand,
the restore doesn't clean up the target.

- A file that `<dest>` already holds stays until the new one is whole, so a restore over an existing
  tree needs free space for the largest file it replaces on top of what the snapshot adds.
- The restore doesn't sync files to disk. After a power loss or a system crash a restored file can
  be empty or cut short: run the restore again.

`<dest>` itself may be a symlink or lie behind one. Below it the restore follows none: a symlink
in `<dest>` is replaced where the snapshot holds a directory or a file of that name, and a path
that would still run through a symlink fails the restore with an error that names the entry.

Owners need root, with one exception. As root, every entry gets its stored owner and group.
Without root, that is with an effective user ID other than 0, an entry gets its stored owner and
group only when the stored user ID is the effective user ID of the user who runs the restore and
the stored group is their effective group or one of their supplementary groups; a chown that then
fails is a warning, as for the other metadata, unless the filesystem refuses it (`EPERM` or
`ENOTSUP`, as vfat, exFAT and NFS with root_squash do), which counts as not set. Every other entry
belongs to the user who runs the restore with the group it was created with: one line on stderr says
`owners were not set: only root can set them`, and the exit code stays 0. `--quiet` hides the
line. Extended attributes that only root can write, `security.*` and `trusted.*`, are left out the
same way.

An entry other than a directory that doesn't end up with its stored owner and group loses its
setuid and setgid bits, as `cp` does, so a restored program doesn't run as the user who restored
it. A directory keeps them.

Every entry gets its stored mtime, a symlink its own and not that of its target.

An entry whose mode, mtime or extended attributes the restore can't set, or its owner where the restore may set
it, is still restored with its content. The restore prints one `warning: restore: <path>: ...` line per
such entry on stderr, naming what wasn't set, also with `--json` and `--quiet`, and `--json` lists
the lines under `warnings`. The restore goes on and exits 7. A target filesystem without extended
attributes warns of every entry that has some. Owners without root don't count: they never warn.

A snapshot stores the content of a sparse file, zeros included, and not where its holes were. The
restore finds them again: it doesn't write a run of zeros that fills a block of 4096 bytes, so the
file system leaves a hole there. The content is the same; the holes can lie elsewhere than in the
source, and a file of zeros that had no hole comes back with one. `ark docker restore` writes
through tar in a container and restores such a file dense.

No option turns this off. A file that must hold all its blocks, such as a swap file (`swapon`
refuses one with holes) or a preallocated disk image, has to be made dense again after the
restore, for example by copying it with `dd`, which writes every block.

The directory the snapshot was taken of comes back too, with its mode, owner, mtime and extended
attributes, when the restore creates `<dest>`. A `<dest>` that already exists keeps its own, `/`
included, and so does every `<dest>` of a restore with `--path`. Parent directories that the
restore creates above `<dest>` get the mode 0755 under the umask. A snapshot of a build that
stored no root directory, and one read from stdin, restores as before: `<dest>` is created with
the mode 0755 under the umask.

A device node needs the privilege to create one, usually root, and a fifo or device node needs a
filesystem that holds them; vfat, exFAT and SMB shares don't. Otherwise the restore skips each such
entry with a warning on stderr, also with `--json` and `--quiet`, restores everything else, and
exits 7. `--json` lists the skipped entries' errors under `skipped`.

A restore exits 0 only when every entry is back as stored, owners without root aside. `--json`
always carries `skipped` and `warnings`, as empty lists when there are none.

| Flag | Meaning |
|---|---|
| `--path PREFIX`, `-p` | restore only the entries under PREFIX; repeatable; a PREFIX that matches no entry exits 4 and writes nothing |
| `--dry-run`, `-n` | list what would be restored, write nothing |
| `--cache SIZE` | the chunk cache during the restore; `0` disables it; default 256MiB; see [Sizes](index.md#sizes) |

Docker volume snapshots are refused. Use [`ark docker restore`](#docker), or unpack one into a
directory with `ark export <id> | tar x`.

A stream snapshot is refused too, before `<dest>` is made, also with `--dry-run`: `ark export <id>`
writes its content out. Both refusals exit 1.

## snapshots

```
ark snapshots [options]
```

Lists snapshots, newest first.

| Flag | Meaning |
|---|---|
| `--source NAME`, `-s` | only this source name |
| `--type TYPE` | only this source type: `file`, `docker-volume`, or `stream`; any other value exits 2. A snapshot of an embedder's own source type is listed without the flag |
| `--tag TAG`, `-t` | only snapshots with this tag; repeatable, all must match |
| `--host NAME` | only this host |
| `--label KEY=VALUE` | only snapshots with this label; repeatable, all must match |
| `--last N` | the newest N of every series; 0 is no limit, a negative N exits 2 |

The `WARN` column shows how many warnings the backup stored, empty when there were none: one for
each entry left out or cut short, see [Unreadable files](#unreadable-files), and one for a parent
it didn't use, which leaves the snapshot complete. The backup's output says which. `--json` has
the count in `stats.warnings`.

With `-P`, only the profile's snapshots are listed. See
[Which snapshots a profile selects](profiles.md#which-snapshots-a-profile-selects).

## ls

```
ark ls [--long] <id> [path]
```

Lists the entries of a snapshot, optionally only those below `path`. It streams, so it works on a
snapshot of any size. `--long`, `-l` adds mode, uid, gid, size, and mtime. A `path` that no entry is
at or below exits 4, `find` without a hit exits 0, and so does `ls` of a path that is a file, which
lists nothing.

```
$ ark ls -l 3f9a1c20
drwxr-xr-x  1000  1000          0 2026-12-11 10:00:00 sub/
-rw-r--r--  1000  1000       1204 2026-12-11 10:00:00 sub/notes.txt
lrwxrwxrwx  1000  1000          0 2026-12-11 10:00:00 sub/latest
-rwsr-xr-x     0     0      51096 2026-12-11 10:00:00 bin/su
```

The mode starts with the type: `d` directory, `l` symlink, `p` fifo, `c` character device, `b` block
device, `-` regular file and hardlink, `?` an entry of a type ark does not restore. `s` or `S` replaces the execute character for setuid and
setgid, `t` or `T` for sticky, as `ls -l` shows them. With `--json` `mode` is a string of octal
digits, permission and special bits only, as `ark debug node` prints it, at least four characters
wide: `"0755"`, `"04755"`, `"0000"`.
`restore --dry-run --json` prints the same.

The root directory's own entry isn't listed, and neither does `restore --dry-run` list it.
[`ark debug node`](#debug-node) shows it.

Names are raw bytes. On a terminal, `ls` and `find` write every byte that isn't valid UTF-8 and
every byte of a control or format character (such as a bidi override or a zero-width space) or a
line or paragraph separator as `\xNN`, and every backslash as `\\`. In a pipe they write the bytes
as stored. With `--json`, `path` stays and `path_raw` holds the base64 of the bytes, only for a
name that isn't valid UTF-8; `link_dest_raw` does the same for a link target.

Every other command escapes text the same way, so a repository can't steer the terminal: on a
terminal stdout, every table cell and every line that carries source, host, tags, comment, excludes,
labels or a lock host; on a terminal stderr, every message line, `ark: <error>` included, with the
line breaks kept. Table cells and messages keep a backslash as one backslash. A pipe carries the
bytes unchanged.

JSON holds only UTF-8. So `--json` prints source name, source type, host, tags, comment, excludes,
label values, and a lock host in the form the repository stores: a string that isn't valid UTF-8,
or that begins with `hex:`, prints as `hex:` followed by the lowercase hex of its bytes. A tag in
a keep reason of `forget` and the volume of `docker restore` print in that form too. A flag takes
the bytes as they are and never reads that form. See
[Names outside UTF-8](../series.md#names-outside-utf-8).

## find

```
ark find [options] <pattern>...
```

Lists every entry whose path matches a pattern, grouped by snapshot, newest snapshot first.

- Patterns follow the rules of [`--exclude`](#excludes): without a `/`, a pattern matches a base
  name at any depth; a leading `/` anchors it at the snapshot root; a matched directory lists
  everything below it.
- Several patterns are alternatives.
- The filters are those of [`ark snapshots`](#snapshots), without `--last`.

## mount

```
ark mount <dir>
```

Serves every snapshot read-only through FUSE at `<dir>` until Ctrl-C. The tree has `ids/<id>/`,
`tags/<tag>/<time>/`, and `sources/<type>/<host>/<source>/<time>/` with a `latest` link per series.

The mount holds a shared lock, so `ark prune` and `ark forget` exit 3 until it's unmounted.
Linux needs FUSE 3, macOS needs macFUSE. See [Mount](../mount.md).

## inspect

```
ark inspect <id>
```

Shows one snapshot: ID, source and type, host, time, parent, tags, file count, size with what was
stored new and what was reused, deduplication and compression ratios, duration, comment, and the
exclude patterns. `--json` adds the labels.

## info

```
ark info [--exact]
```

Shows what a repository holds:

- the number of snapshots
- the total size of the files they cover
- the stored size, split into data packs, tree packs, indexes, snapshots, keys, and other objects
  (config, locks, the lost-pack marker)
- the ratio of total size to stored size

The total size is summed over the snapshots and not deduplicated. A file in ten snapshots counts
ten times, so the ratio grows with every unchanged backup. A ratio below 0.05 prints as `<0.1x`.

Without `--exact`, the command reads the snapshot list and the object sizes that the backend
lists. It reads no data and takes no lock.

`--exact` adds the bytes that no snapshot uses and how many of them a prune frees. It runs a prune
dry run: it reads every tree and index and takes the exclusive lock, so it waits for a running
backup or fails on it, as prune does.

`--json` prints one object:

| Field | Meaning |
|---|---|
| `snapshots` | the number of snapshots |
| `total_size` | the summed size of the files |
| `stored_size` | the size of the repository |
| `stored` | bytes per kind: `data_packs`, `tree_packs`, `indexes`, `snapshots`, `keys`, `other` |
| `bytes_freed` | with `--exact`: what a prune deletes |
| `bytes_unused` | with `--exact`: unused bytes that a prune leaves in place |

## forget

```
ark forget [options] [<id>...]
```

Removes snapshots: either the named IDs, or those that a policy doesn't keep. The chunks stay in
the repository until a prune.

[Retention policies](../retention.md) explains what each rule keeps, with timelines. This section
only lists the flags and how the command behaves.

| Flag | Value | Keeps |
|---|---|---|
| `--keep-last` | N | the N newest snapshots |
| `--keep-hourly`, `--keep-daily`, `--keep-weekly`, `--keep-monthly`, `--keep-yearly` | N | the newest snapshot of each of the N most recent hours, days, weeks, months, or years that have one |
| `--keep-within` | DURATION | every snapshot younger than DURATION; `m` is months, so `5m` is five months, see [Durations](index.md#durations) |
| `--keep-within-hourly`, `--keep-within-daily`, `--keep-within-weekly`, `--keep-within-monthly`, `--keep-within-yearly` | DURATION | the newest snapshot of every hour, day, week, month, or year younger than DURATION |
| `--keep-tag` | TAG[,TAG...] | every snapshot that carries all tags of the list; repeatable |

| Flag | Meaning |
|---|---|
| `--all` | remove every matching snapshot |
| `--source`, `--type`, `--tag`, `--host`, `--label` | filters, as for [`ark snapshots`](#snapshots) |
| `--prune` | run prune afterward |
| `--dry-run`, `-n` | show the keep and remove lists, delete nothing |
| `--yes`, `-y` | skip the confirmation prompt |

```bash
ark forget --keep-last 3 --source /etc --prune
ark forget --keep-daily 7 --keep-weekly 4 --keep-monthly 6
ark forget --keep-within 30d
ark forget --keep-within-daily 14d --keep-within-monthly 1y
ark forget --keep-daily 7 --keep-yearly unlimited
ark forget --keep-last 5 --keep-tag pinned
```

### Values

- N is a whole number or the word `unlimited`. A negative number exits 2.
- DURATION is whole numbers followed by `y`, `m`, `d`, or `h`, each unit at most once and in that
  order: `30d`, `72h`, `1y6m`. `m` means months and goes up to 11. See
  [Durations](../retention.md#durations).
- A `--keep-tag` value is a list of tags separated by commas. `''` stands for snapshots without a
  tag. A list with a stray comma, such as `pinned,`, exits 2.

### Behavior

- **Scope.** A policy applies per [series](../series.md), among the snapshots that the filters
  match. Without a filter, `ark forget --keep-last 1` keeps the newest snapshot of every series.
- **Confirmation.** On a terminal, `forget` lists the snapshots it will remove and asks once. With
  `--prune`, that question covers the prune too. With `--yes`, it asks nothing and lists each
  snapshot after removing it. It asks while it holds the exclusive lock, so a running backup or
  mount fails the run before the question, and a backup started meanwhile fails, or waits for the
  answer with `--lock-wait`.
- **Named IDs.** `ark forget <id>...` removes exactly those snapshots. A filter flag (`--source`,
  `--type`, `--host`, `--tag`, `--label`) beside an ID exits 2 and removes nothing, as a keep rule
  or `--all` does.
- **No rule.** A policy without a keep rule and without IDs exits 2. `--all` removes every
  matching snapshot on purpose; it exits 2 beside a keep flag, and it ignores the forget
  policy of a profile: `ark forget -P NAME --all` removes every snapshot in the profile's scope
  after the prompt.
- **Prune.** `--prune`, or `forget.prune` in a profile, runs the prune even when the policy
  removes nothing. Then no removal question ran, so the prune asks `prune unreferenced data` as
  `ark prune` does; `--yes` skips it, and without a terminal or with `--json` a missing `--yes`
  exits 2 before anything is printed.
- **JSON with `--prune`.** `forget --prune --json` prints two JSON documents, the forget result and
  then the prune result.
- **Nothing kept.** When the policy keeps no snapshot of one series, `forget` removes nothing, of
  no series, and exits 1 naming that series. `--dry-run` fails the same way. Only `--keep-tag` can
  cause this; every other rule keeps at least the newest snapshot of a series.
- **Future snapshots.** A snapshot dated after the time of the run is kept, and `forget` warns
  about it on stderr. See
  [Snapshots dated in the future](../retention.md#snapshots-dated-in-the-future).
- **Warnings.** A snapshot whose backup warned counts in every rule like any other. `forget`
  warns on stderr about each such snapshot it keeps, and its removal lines add the count, so a
  snapshot that may lack files doesn't quietly displace a complete one. The count also holds a
  parent the backup didn't use, which leaves the snapshot complete; the backup's output says
  which. See [Unreadable files](#unreadable-files).
- **Missing tree.** A snapshot whose tree isn't stored is kept and counted in no rule, and
  `forget` warns about it on stderr. See
  [Snapshots whose tree is missing](../retention.md#snapshots-whose-tree-is-missing).
- **Time zone.** Hours, days, weeks, months, and years are counted in the local time zone of the
  machine that runs `forget`. Set `TZ` to count in another zone.
- **Reasons.** `--json` lists, for every kept snapshot, the reasons it was kept, such as
  `daily snapshot` or `within 30d`.
- **Locking.** `forget` takes the exclusive lock, so it exits 3 while a backup or another forget
  runs. Give a scheduled `forget` that may overlap a backup `--lock-wait`. `--dry-run` takes the
  shared lock and runs beside backups. See
  [Concurrent runs](../retention.md#concurrent-runs).

### With a profile

With `-P`, the profile's `forget` section is the policy, and the profile selects the series. See
[Profiles](profiles.md).

- A flag replaces the profile's value of the same name. `--keep-tag` replaces all of the
  profile's `keep-tag` lists.
- `0` switches off a counted rule that the profile sets.
- An empty value, as in `--keep-within-daily ''`, switches off a duration rule that the profile
  sets.
- Snapshot IDs given on the command line are removed as named, without the profile's policy or
  filter.

## prune

```
ark prune [--dry-run] [--yes]
```

Deletes the packs that hold no chunk or tree a snapshot references. Packs that hold both used and
unused data are rewritten until at most 5% of the repository is unused.

- Takes the exclusive lock.
- `--dry-run`, `-n` shows what would be freed.
- `--yes`, `-y` skips the confirmation prompt.

## repair index

```
ark repair index
```

Reads every stored pack, writes a new index from what the packs say about themselves, and deletes
the old index objects.

- Run it when `check` or `prune` reports a lost or damaged index object, or a pack that no index
  lists and a snapshot needs.
- A blob whose pack is lost isn't brought back. `check` names the snapshots that miss it.
- A pack whose own table doesn't open is listed, and the command exits 5. The new index keeps for
  that pack what the old one listed.
- Takes the exclusive lock, so no backup, restore, or prune can run meanwhile.

## debug node

```
ark debug node <id> [path]
```

Prints the stored tree node of a snapshot as JSON: the root directory, or the directory at `path`.
Every entry shows its name, type, mode (octal), uid, gid, times in nanoseconds since the epoch,
inode, and the fields of its type: chunks, the tree of a directory, the target of a link, the
device numbers, xattrs. A name, link target, or xattr name that isn't valid UTF-8 also appears as
base64 in a `name_raw`, `target_raw`, or xattr `name_raw` field. `path` takes the stored bytes as
they are, so a directory whose name isn't valid UTF-8 opens too.

An entry that a later build stored with an
[extra field](../format/tree-node.md#extra-field) lists its pairs under `extra`, each `value` in
base64. This build gives them no meaning, and no other command shows them.

- Without `path`, a snapshot that stores its root directory also shows that entry, under `root`:
  the mode, owner, times and xattrs of the directory the snapshot was taken of.
- Exits 1 when `path` isn't a directory of the snapshot.
- The output is for people, and may change in any release.

## verify

```
ark verify <id>
```

Reads every chunk of one snapshot and checks its hash, and resolves the target of every hardlink.
Exits 5 when it finds a problem.

A hardlink whose target the snapshot doesn't hold as a regular file is a problem: a restore of the
snapshot fails at it. Only a snapshot written by an older version can hold one. Verify prints each
on a line that names the link and counts them as `broken`; with `--json` they are in
`broken_entries`.

## check

```
ark check [--read-packs]
```

Verifies every snapshot and reports missing or corrupt objects and every hardlink a restore can't
resolve, as [`verify`](#verify) does. Exits 5 when it finds a problem.

It reads the snapshots, the index, and every chunk and directory that a snapshot uses. It doesn't
read the rest of a pack: the table at its end, or an object that no snapshot uses.

- `--read-packs` also reads every pack whole and compares the SHA-256 of its bytes with its name.
  That finds a pack with a changed byte anywhere, a pack that was cut short, and one that grew.
  Each is reported as an error that names the pack, and the command exits 5. A pack it can't read,
  such as for an I/O error, isn't damage: the check goes on, names the pack as not compared, and
  exits 1 unless it found damage, which exits 5. It reads the whole repository, so on a remote
  repository it downloads all of it.

Two findings are warnings and don't change the exit code: a pack that no index lists, which an
unfinished backup leaves behind, and an index object that doesn't open. Prune removes both.

An aside file is a warning too. On an SFTP server without `posix-rename@openssh.com`, a write over
an object renames the old one to a name that starts with `.ark-old-` first, and a write that fails
midway can leave it behind. The warning names the `mv`, run in the repository, that puts it back.
Run it only when the object it names is missing; otherwise the aside file is an older copy you can
delete.

## export

```
ark export <id> [file]
```

Writes a snapshot as an uncompressed tar stream to `file` or, without a file, to stdout:
`metadata.json` first, then `data/<path>`. A file of `-` names a file called `-`. Pipe the stdout
stream through `gzip` to compress it.

The archive is in the PAX format (POSIX.1-2001), which GNU tar, bsdtar, and every current tar
read. An entry carries its mtime to the nanosecond, also one before 1970, and its xattrs as
`SCHILY.xattr.` records. A device number above 2097151 leaves as a `SCHILY.devmajor` or
`SCHILY.devminor` record, which bsdtar reads and GNU tar doesn't. An entry without an mtime
leaves with the time 0, 1970-01-01. The whole layout is in [Export archive](../format/archive.md).

## import

```
ark import <file|->
```

Reads a tar archive written by `ark export` from `file` or stdin and stores it as a new snapshot.
What it keeps, writes anew, and refuses is in [Export archive](../format/archive.md).

## unlock

```
ark unlock [--force]
```

Removes stale locks. `--force` removes every lock, stale or not. Make sure that no ark process is
running before you use it.

## serve

```
ark serve [--listen ADDR] [--tls-cert FILE --tls-key FILE] [--token-file FILE | --insecure-no-auth]
```

Serves the local directory at `--repo` over HTTP until Ctrl-C, so that another ark reaches it as
`rest:http://host:8000`, or as `rest:https://host:8000` with a certificate.

It serves a local directory only, and one repository. To put SFTP, S3, or several repositories
behind HTTP, mount the same handler in a program of your own, see
[REST](../library/backends.md#rest).

| Flag | Meaning |
|---|---|
| `--listen ADDR` | the address to listen on, `host:port` or `:port`; default `:8000` |
| `--tls-cert FILE`, `--tls-key FILE` | serve HTTPS, TLS 1.2 or later, with this PEM certificate chain and private key; one without the other, or an empty value, exits 2 |
| `--token-file FILE` | read the token from FILE; wins over `ARK_REST_TOKEN` |
| `--insecure-no-auth` | serve without a token; with one, exit 2 |

- The directory must exist, and it may be empty. `ark serve` never creates it. An `sftp://`, `s3:`,
  or `rest:` location exits 2.
- When the directory is unmounted or replaced while it is served, every write fails until the same
  directory is back, and no object is reported as missing meanwhile.
- The server needs no repository password and never asks for one. The client needs it as always.
- A client sends the token in `ARK_REST_TOKEN`. Without a token, `ark serve` exits 2 unless
  `--insecure-no-auth` is set. The token is visible ASCII without spaces; a token file loses one
  trailing line break, and one that group or others can read gets a warning,
  as does such a TLS key file.
- Whoever has the token can read, replace, and delete every object. Over plain HTTP, anyone on the
  network path can read it; `ark serve` warns about that when it listens beyond loopback.
- stderr gets one line at the start, with the directory and the address, and one line per failed
  request. A refused token shows as `request without the right token refused` with the client's
  address. `--verbose` adds one line per request that had the token, with the method, path, status,
  size of the answer, duration, and client address.

### A certificate of its own

Create a token once and give it to both sides. This server ends TLS itself:

```bash
# on the server
(umask 077; openssl rand -hex 32 > /etc/ark/token)
mkdir -p /srv/ark/web1
ark serve -r /srv/ark/web1 --token-file /etc/ark/token \
  --tls-cert /etc/ark/cert.pem --tls-key /etc/ark/key.pem

# on the client, with the same token
export ARK_REST_TOKEN=...
ark init -r rest:https://backup.example.com:8000
```

The certificate file holds the whole chain. `ark serve` reads it, the key, and the token once, so
restart it after you renew one of them.

### Behind a reverse proxy

A proxy can end TLS and put several servers below one host name. Let `ark serve` listen on loopback
only, so that nobody reaches it past the proxy:

```bash
ark serve -r /srv/ark/web1 --token-file /etc/ark/token --listen 127.0.0.1:8000
```

This is the nginx side:

```nginx
server {
	listen 443 ssl;
	server_name backup.example.com;
	ssl_certificate /etc/ssl/backup.pem;
	ssl_certificate_key /etc/ssl/backup.key;

	location /web1/ {
		proxy_pass http://127.0.0.1:8000/;
		client_max_body_size 0;
		proxy_read_timeout 10m;
	}
}
```

The client uses the path of the proxy: `rest:https://backup.example.com/web1`.

- The `/` at the end of `proxy_pass` removes `/web1` from the path. `ark serve` has no setting for a
  path of its own.
- nginx refuses a body above 1 MB by default. A full pack has 16 MiB or more, so turn that limit off.
- The proxy must wait longer for an answer than the disk needs to write its data out. During that
  time, at the end of a backup for example, the server is silent. A long listing is never silent
  for more than 15 seconds.
- The log names the address of the proxy as the client of a refused request.

### Stop the server

Ctrl-C, SIGTERM, or SIGHUP lets no new connection in and gives the open requests 30 seconds. If all
are done by then, `ark serve` exits 0. Otherwise, it cuts them, waits up to 10 seconds more for them
to clean up, and exits 1. A second Ctrl-C or SIGTERM quits at once. A cut upload leaves the object
that was there before, or none, and the client sends it again.

`docker stop` kills a container after 10 seconds. Start it with `--stop-timeout 45` to leave the
server its time. The default of systemd, 90 seconds, is enough.

## docker

```
ark docker [--docker-host ADDR] volumes [--host NAME]
ark docker [--docker-host ADDR] backup [options] <volume>
ark docker [--docker-host ADDR] restore [options] <id> [volume]
```

Lists, backs up, and restores Docker volumes. [Docker volumes](../docker.md) is the guide.

The daemon comes from `--docker-host`, else a profile's `docker-host`, else `DOCKER_HOST`.

### docker volumes

Lists the volumes with driver and mount point. When a repository is configured, it adds the last
snapshot of each volume. A configured location that holds no repository yet prints a warning and
the list without that column. `--host NAME` names the host whose snapshots count.

### docker backup

Stops the running containers that use the volume, backs it up, and starts them again. A container
that isn't running a minute later exits 1 after the snapshot is printed.

| Flag | Meaning |
|---|---|
| `--tag`, `--comment`, `--label`, `--host`, `--parent`, `--time` | as for [`ark backup`](#backup) |
| `--no-stop` | don't stop the containers |
| `--stop-timeout DURATION` | how long a container gets to stop; default 30s, whole seconds, rounded up; `0` kills it at once, a negative value exits 2; `m` is minutes, see [Durations](index.md#durations) |

The host defaults to this machine's hostname, or to the daemon's own name for a remote
`--docker-host`.

### docker restore

Restores a snapshot into `volume`. The default is the volume the snapshot came from. A missing
volume is created. The contents of an existing one are replaced. The containers come back as for
`docker backup`, also after a failed restore.

The root directory of the volume gets the owner, mode and mtime that the snapshot stores, in a new
volume and in a replaced one. A restore with `--path` leaves the root directory as it is.

A fifo or device node the daemon doesn't create in the volume is skipped with a warning on stderr,
also with `--json` and `--quiet`, and the restore exits 7. `--json` lists the skipped entries'
errors under `skipped`, and carries `warnings` as an empty list: the volume is written through tar
in a container, so ark doesn't learn which metadata it set.

| Flag | Meaning |
|---|---|
| `--path PREFIX`, `-p` | restore only the entries under PREFIX; repeatable; a PREFIX that matches no entry exits 4 before a container is stopped |
| `--dry-run`, `-n` | show the affected containers and whether data is replaced |
| `--yes`, `-y` | skip the confirmation prompt |
| `--no-stop` | don't stop the containers |
| `--stop-timeout DURATION` | how long a container gets to stop; default 30s, whole seconds, rounded up; `0` kills it at once, a negative value exits 2; `m` is minutes, see [Durations](index.md#durations) |

Refuses a snapshot whose source type isn't `docker-volume`.

### With a profile

For a profile with `backup.volume`:

- `ark docker backup -P NAME` takes no volume argument. It backs up `backup.volume` on the
  profile's `docker-host` with the profile's tags, labels, comment, `backup.host`,
  `backup.no-stop`, and `backup.stop-timeout`, and runs the profile's backup hooks. A flag beats
  the profile's value.
- A volume argument other than `backup.volume` exits 2.
- `ark docker restore -P NAME <id>` restores into `backup.volume` unless a volume is given.
  Without one, it refuses a snapshot of another volume. `<id>` stays required.

See [Volume profiles](profiles.md#volume-profiles).

## key passwd

```
ark key passwd [--new-password-file FILE | --new-insecure-no-password]
```

Opens the repository with the current password, then stores the master key under the new one.

- The new password comes from `--new-password-file`, then `ARK_NEW_PASSWORD`, then a prompt that
  asks twice.
- `--new-insecure-no-password` removes the password.
- The master key stays the same. Whoever could read it before still can.

## profile

```
ark profile list
ark profile show NAME | -f FILE
ark profile backup NAME | -f FILE
```

| Command | Does |
|---|---|
| `list` | prints the name, repository, and backup path or `volume NAME` of every profile in the profile directory; `--json` gives `path` or `volume` |
| `show` | prints every value a command would use with the profile, and where each comes from |
| `backup` | backs up what the profile names, with the profile's values alone; takes no backup flags |

`ark profile backup` runs a `backup.path` as `ark backup -P NAME` does, and a `backup.volume` as
`ark docker backup -P NAME` does. See [Profiles](profiles.md).
