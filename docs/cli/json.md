# JSON output

With `--json`, every `ark` command that prints a result prints it as JSON on stdout. This page
lists the keys of each command, with their type and when they appear. Logs, warnings, and
progress stay on stderr. Keys only get added within 1.x, see [Versioning](../versioning.md).

Conventions on this page:

- A key path joins nested keys with `.`, and `[]` stands for every element of an array:
  `stats.total_files`, `keep[].reasons`, `[].name`.
- `.` is the document itself.
- A key marked `optional` is left out in some runs; the table says when. Every other key is
  always printed, also when its value is `0`, `""`, `false`, or `[]`.
- A list is `[]` when it's empty, never `null`. A `map of strings` holds keys that the data
  chooses, such as label names.
- Times are strings in RFC 3339 form with a fraction of up to nine digits, trailing zeros
  dropped, and no fraction on a whole second: `2026-12-11T10:00:00.123456789+01:00`,
  `2026-12-11T10:00:00.5Z`, `2026-12-11T10:00:00Z`. This is Go's `time.RFC3339Nano` layout.
- Strings from the repository (source name, source type, host, tags, comment, excludes, label
  values, lock host) are in the form the repository stores, see
  [Commands](commands.md#ls).
- `ark debug node` prints a stored tree node for debugging. Its JSON isn't covered here and
  can change in any release.

A test runs every command below and compares the keys it prints with this page, so the page and
the binary agree.

## Errors

A command that fails prints an error object on stdout instead of its result, and exits with the
code from [Exit codes](index.md#exit-codes).

### Error object

The error object has one key, `error`.

| Key | Type | Meaning |
|---|---|---|
| `error` | object | the error |
| `error.code` | string | the kind of error, see below |
| `error.message` | string | the error message, as it prints without `--json` |

`code` is one of:

| `code` | Exit code |
|---|---|
| `error` | 1 |
| `usage` | 2 |
| `locked` | 3 |
| `not_found` | 4 |
| `ambiguous_id` | 4 |
| `verify_failed` | 5 |
| `wrong_password` | 6 |

A later release may add a code. Treat a `code` you don't know like `error`: the command failed.

`ark ls`, `ark find`, and `ark restore --dry-run` print one line per entry as they go. When one of
them fails after it printed some, the error object follows those lines, indented over several lines
as every error object is, not as one more line.

Some failures print their result and no error object:

- `ark verify`, `ark check`, and `ark repair index` print their report and exit 5 when it lists
  damage. `ark check --read-packs` prints it and exits 1 when it lists no damage but a pack it
  couldn't read.
- `ark backup`, `ark restore`, `ark docker backup`, and `ark docker restore` print their result
  and exit 7 when they left something out; the result carries the warnings.
- `ark profile list` prints its list and exits 1 when no profile loads.

## Objects

Several commands print the same object. Their tables link here.

### Snapshot

A snapshot, as `ark snapshots`, `ark inspect`, `ark import`, and `ark forget` print it, and with
`warnings` as `ark backup` prints it.

| Key | Type | Meaning |
|---|---|---|
| `id` | string | the snapshot ID |
| `created_at` | time | when the backup started, or its `--time` |
| `source_name` | string | the source name |
| `source_type` | string | `file`, `docker-volume`, or `stream` |
| `host` | string | the host |
| `tags` | array of strings | the tags |
| `comment` | string | the comment |
| `excludes` | array of strings | the exclude patterns |
| `labels` | map of strings | the labels, `ark/path` included |
| `parent_id` | string | the parent snapshot's ID, `""` without one |
| `stats` | object | what the backup read and wrote |
| `stats.total_files` | integer | files in the snapshot |
| `stats.total_dirs` | integer | directories in the snapshot |
| `stats.skipped` | integer | entries the format doesn't store |
| `stats.files_unchanged` | integer, optional | files taken from the parent unread; left out when `0` |
| `stats.warnings` | integer, optional | entries left out or cut short, plus 1 for a parent not used; left out when `0` |
| `stats.total_size` | integer | bytes of file content |
| `stats.stored_size` | integer | bytes the new chunks take in packs |
| `stats.new_chunks_raw_size` | integer | bytes of new chunks before compression |
| `stats.chunks_total` | integer | chunks in the snapshot |
| `stats.chunks_new` | integer | chunks this backup stored |
| `stats.chunks_reused` | integer | chunks already stored |
| `stats.deduplication_ratio` | number | `1 - new_chunks_raw_size / total_size` |
| `stats.compression_ratio` | number | `1 - stored_size / new_chunks_raw_size` |
| `stats.duration` | string | how long the backup took, as Go prints a duration: `1.5s` |
| `writer` | string | the program that wrote the snapshot, `ark v1.1.0` |

### Entry

An entry of a snapshot, one line per entry, as `ark ls` and `ark restore --dry-run` print it.

| Key | Type | Meaning |
|---|---|---|
| `path` | string | the path in the snapshot; a directory's path ends in `/` |
| `path_raw` | string, optional | the base64 of the path's bytes; only when the path isn't valid UTF-8 |
| `type` | string | `regular`, `directory`, `symlink`, `hardlink`, `fifo`, `chardev`, `blockdev`, or `unsupported` |
| `size` | integer | bytes of content |
| `mode` | string | permission and special bits in octal, `"0755"` |
| `uid` | integer | the owner's user ID; `-1` when the snapshot stores no owner, `4294967295` in the [tree node](../format/tree-node.md) |
| `gid` | integer | the owner's group ID; `-1` when the snapshot stores no group, as for `uid` |
| `mtime` | time | the modification time |
| `link_dest` | string | the link target, `""` for an entry that isn't a link |
| `link_dest_raw` | string, optional | the base64 of the target's bytes; only when it isn't valid UTF-8 |

## Commands

Each command prints one object unless its section says otherwise.

### ark init

| Key | Type | Meaning |
|---|---|---|
| `repository` | string | the repository location |
| `chunker` | object | the chunk sizes in bytes |
| `chunker.min` | integer | the smallest chunk |
| `chunker.avg` | integer | the average chunk |
| `chunker.max` | integer | the largest chunk |

### ark backup

The stored snapshot. `ark profile backup` and `ark docker backup` print the same object.

| Key | Type | Meaning |
|---|---|---|
| `.` | [Snapshot](#snapshot) | the snapshot |
| `warnings` | array of strings | one message per entry left out or cut short, and for a parent not used |
| `dry_run` | boolean, optional | `true` with `--dry-run`, whose snapshot has an empty `id` and was not stored; left out otherwise |

### ark restore

| Key | Type | Meaning |
|---|---|---|
| `snapshot_id` | string | the restored snapshot |
| `files_restored` | integer | regular files and hardlinks written; directories, symlinks, and the other types don't count |
| `bytes_restored` | integer | bytes of content written |
| `skipped` | array of strings | one message per entry not restored |
| `warnings` | array of strings | one message per entry restored without all of its metadata |

### ark restore --dry-run

One [Entry](#entry) per line, for every entry a restore would write. A snapshot with no entries
prints nothing.

| Key | Type | Meaning |
|---|---|---|
| `.` | [Entry](#entry) | an entry |

### ark snapshots

An array, `[]` when no snapshot matches.

| Key | Type | Meaning |
|---|---|---|
| `.` | array of [Snapshot](#snapshot) | the snapshots |

### ark ls

One [Entry](#entry) per line. A snapshot with no entries prints nothing.

| Key | Type | Meaning |
|---|---|---|
| `.` | [Entry](#entry) | an entry |

### ark find

One object per line and match, newest snapshot first. No match prints nothing and `no matches` on
stderr.

| Key | Type | Meaning |
|---|---|---|
| `snapshot_id` | string | the snapshot the match is in |
| `path` | string | the path in the snapshot; a directory's path ends in `/` |
| `path_raw` | string, optional | the base64 of the path's bytes; only when the path isn't valid UTF-8 |
| `type` | string | the entry type, as in [Entry](#entry) |
| `size` | integer | bytes of content |
| `mtime` | time | the modification time |
| `labels` | map of strings | the snapshot's labels |

### ark inspect

| Key | Type | Meaning |
|---|---|---|
| `.` | [Snapshot](#snapshot) | the snapshot |

### ark info

An empty repository prints `0` for `snapshots` and `total_size`.

| Key | Type | Meaning |
|---|---|---|
| `snapshots` | integer | the number of snapshots |
| `total_size` | integer | the summed `stats.total_size` of the snapshots |
| `stored_size` | integer | the size of the repository |
| `stored` | object | bytes per kind |
| `stored.data_packs` | integer | data packs |
| `stored.tree_packs` | integer | tree packs |
| `stored.indexes` | integer | indexes |
| `stored.snapshots` | integer | snapshot manifests |
| `stored.keys` | integer | key files |
| `stored.other` | integer | config, locks, and set-aside packs |
| `bytes_freed` | integer, optional | only with `--exact`: what a prune deletes |
| `bytes_unused` | integer, optional | only with `--exact`: unused bytes a prune leaves in place |

### ark forget

Also with `--dry-run`. A policy that removes nothing prints `[]` for `remove`.

| Key | Type | Meaning |
|---|---|---|
| `dry_run` | boolean | `true` with `--dry-run` |
| `keep` | array of [Snapshot](#snapshot) | the snapshots kept |
| `keep[].reasons` | array of strings | the rules that keep it, `[]` for a snapshot kept outside the policy; free text for people, such as `daily snapshot` or `has tags [db, prod]`, not values from a fixed set |
| `remove` | array of [Snapshot](#snapshot) | the snapshots removed, or that would be |

### ark forget --prune

Prints two documents one after the other: the [`ark forget`](#ark-forget) object, then the
[`ark prune`](#ark-prune) object. With `--dry-run` only the first, since nothing is pruned.

### ark prune

Also with `--dry-run`.

| Key | Type | Meaning |
|---|---|---|
| `dry_run` | boolean | `true` with `--dry-run` |
| `blobs_removed` | integer | blobs deleted |
| `packs_deleted` | integer | packs deleted |
| `bytes_freed` | integer | bytes deleted |
| `bytes_repacked` | integer | bytes copied into new packs |
| `bytes_unused` | integer | unused bytes left in place |

### ark repair index

| Key | Type | Meaning |
|---|---|---|
| `packs_indexed` | integer | packs the new index lists |
| `blobs_indexed` | integer | blobs the new index lists |
| `unreadable_packs` | array of strings | packs whose table doesn't open; exit 5 when not empty |

### ark verify

| Key | Type | Meaning |
|---|---|---|
| `snapshot_id` | string | the snapshot |
| `chunks_checked` | integer | chunks read |
| `missing_chunks` | array of strings | chunks not stored |
| `corrupt_chunks` | array of strings | chunks that don't open |
| `broken_entries` | array of strings | hardlinks a restore can't resolve |
| `ok` | boolean | `false` when one of the lists isn't empty; exit 5 then |

### ark check

| Key | Type | Meaning |
|---|---|---|
| `snapshots_checked` | integer | snapshots checked |
| `errors` | array of strings | damage; exit 5 when not empty |
| `warnings` | array of strings | findings that leave every snapshot intact |
| `unread` | array of strings | packs `--read-packs` couldn't read, such as for an I/O error, and didn't compare; exit 1 when not empty and `errors` is empty |

### ark export

Only with a `file` operand. Without one, stdout carries the archive and no JSON.

| Key | Type | Meaning |
|---|---|---|
| `snapshot_id` | string | the exported snapshot |
| `file` | string | the archive file |
| `bytes` | integer | bytes written |

### ark import

| Key | Type | Meaning |
|---|---|---|
| `.` | [Snapshot](#snapshot) | the new snapshot |

### ark unlock

| Key | Type | Meaning |
|---|---|---|
| `removed` | integer | locks removed |
| `locks` | array of objects | the locks left, `[]` when none |
| `locks[].id` | string | the lock's name |
| `locks[].time` | time | when the lock was last refreshed |
| `locks[].exclusive` | boolean | `true` for an exclusive lock |
| `locks[].hostname` | string | the host that holds it |
| `locks[].pid` | integer | the process that holds it |
| `locks[].stale` | boolean | `true` when it's no longer refreshed |

### ark key passwd

| Key | Type | Meaning |
|---|---|---|
| `password` | boolean | `false` after `--new-insecure-no-password` |

### ark version

| Key | Type | Meaning |
|---|---|---|
| `version` | string | the ark version, `v1.1.0` |
| `commit` | string | the commit it was built from; in a release the commit that bumps the requires of the `cmd/ark` tag |
| `date` | string | the date of that commit, not the time of the build |
| `go` | string | the Go version it was built with |
| `format` | integer | the repository format version it writes |

### ark profile list

An array, `[]` when the profile directory holds no file.

| Key | Type | Meaning |
|---|---|---|
| `.` | array of objects | one per file |
| `[].name` | string | the profile name, or the file name of an ignored file |
| `[].repo` | string | the repository, `""` for a file that doesn't load |
| `[].path` | string, optional | `backup.path`; only when set |
| `[].volume` | string, optional | `backup.volume`; only when set |
| `[].error` | string, optional | why the file doesn't load or is ignored; only then |

### ark profile show

| Key | Type | Meaning |
|---|---|---|
| `profile` | string | the profile name |
| `values` | array of objects | one per setting |
| `values[].key` | string | the setting |
| `values[].value` | string | its value |
| `values[].source` | string | where the value comes from |

### ark profile backup

| Key | Type | Meaning |
|---|---|---|
| `.` | [ark backup](#ark-backup) | the stored snapshot |

### ark docker volumes

An array, `[]` when the daemon has no volume.

| Key | Type | Meaning |
|---|---|---|
| `.` | array of objects | one per volume |
| `[].name` | string | the volume |
| `[].driver` | string | its driver |
| `[].mountpoint` | string | its mount point on the daemon's host |
| `[].last_snapshot` | time or null, optional | the newest snapshot of the volume, `null` for none; only with a repository |

### ark docker backup

| Key | Type | Meaning |
|---|---|---|
| `.` | [ark backup](#ark-backup) | the stored snapshot |

### ark docker restore

| Key | Type | Meaning |
|---|---|---|
| `snapshot_id` | string | the restored snapshot |
| `volume` | string | the volume |
| `files_restored` | integer | regular files and hardlinks written; directories, symlinks, and the other types don't count |
| `bytes_restored` | integer | bytes of content written |
| `skipped` | array of strings | one message per entry not restored |
| `warnings` | array of strings | always `[]` |

### ark docker restore --dry-run

| Key | Type | Meaning |
|---|---|---|
| `snapshot_id` | string | the snapshot |
| `volume` | string | the volume |
| `replaces_data` | boolean | `true` when the volume exists: the restore replaces its data |
| `containers_affected` | array of strings | containers the restore stops and starts again |
