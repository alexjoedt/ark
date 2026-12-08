# Export archive

`ark export` and `Repository.Export` write one snapshot as a tar archive; `ark import` and
`Repository.Import` store such an archive as a new snapshot. The archive is part of the format
promise of version 1, see [Versioning](../versioning.md), and the way from one format version to
the next, see [Version](../format.md#version). This page is its whole contract: a writer and a
reader can be built from it and the [Manifest](../format.md#manifest) section alone.

Any tar tool reads the archive without ark. `tar x` unpacks the snapshot under `data/`.

## Layout

The archive is an uncompressed tar stream in the PAX format (POSIX.1-2001), in this order:

1. `metadata.json`, a regular file: the snapshot's manifest, see [Metadata](#metadata)
2. `data/`, the root directory, when the snapshot stores one, see [Root directory](#root-directory)
3. one member per entry of the snapshot, named `data/` followed by the entry's path, see
   [Data members](#data-members)
4. the two 512-byte blocks of zeros that end every tar stream

A member that needs no PAX record goes out as a plain ustar header, which every PAX reader reads.
ark writes no global header and nothing else.

An import also takes the archive compressed with gzip: a stream that starts with the bytes
`1f 8b` is read through gzip first. ark never writes one; pipe the export through `gzip` for it.

## Metadata

`metadata.json` is the snapshot's manifest as JSON, indented by two spaces, with the keys of
[Manifest](../format.md#manifest) and every string in its
[stored form](../format.md#stored-form-of-a-string). Its header has mode `0644`, owner 0, and the
mtime 0.

An import reads the member wherever it stands in the archive and takes up to 4194304 bytes, four
times the maximum of a stored manifest. A key that a manifest always holds may be missing: the
import stores its zero value, `0001-01-01T00:00:00Z` for `created_at`. What the import keeps and
what it writes anew, per key:

| Key | On import |
|---|---|
| `version` | must be written `1`, see [What an import refuses](#what-an-import-refuses) |
| `id` | kept when it's 32 lowercase hex characters. Any other value becomes the first 32 hex characters of the SHA-256 of its bytes, and an empty or missing one a new random ID |
| `parent_id` | kept when it's empty or 32 lowercase hex characters, also when the repository holds no such snapshot. Any other value becomes the first 32 hex characters of the SHA-256 of its bytes, the ID an import gives an `id` of that value, so the chain to an imported parent holds |
| `created_at` | kept, stored in UTC |
| `source_name` | kept |
| `source_type` | kept |
| `labels` | kept, the keys under `ark/` too: an archive can carry any, as a source can |
| `excludes` | kept |
| `tags` | kept |
| `host` | kept |
| `comment` | kept |
| `root` | written anew: the import stores the tree again, see [Root directory](#root-directory) |
| `root_tree` | written anew, the same way |
| `stats` | written anew from the import: the chunks are cut by the importing repository's chunker, `files_unchanged` and `warnings` are 0, `skipped` counts the members passed over, and `duration` is the import's run time |
| `writer` | written anew: the importing build |

The import refuses an `id` that the repository already holds, so it never replaces a snapshot.

## Data members

Every entry of the snapshot is one member named `data/` followed by its path from the snapshot
root, the names joined by `/` as raw bytes. A directory's name ends with `/`. The header carries:

- the type, see [Types](#types)
- the mode: the permission bits, setuid `04000`, setgid `02000`, and sticky `01000`
- the user and group ID. No user or group name: the tree stores none. A source without owners
  stores `4294967295`, and the member carries that
- the mtime
- for a regular file its size, followed by its content
- for a symlink its target as raw bytes, for a hardlink the member name of its target, see
  [Hardlinks](#hardlinks)
- for a device node its numbers, see [Devices](#devices)
- one PAX record per xattr, see [PAX records](#pax-records)

ark writes the entries in the order a restore visits them: depth first, each directory before
the entries below it, the entries of one directory in the byte order of their names, and every
hardlink after all other entries.

An import takes the members in any order but one: a hardlink after its target. A member whose
directories have no member of their own gets them: the import stores each as a directory of mode
`0755` with the member's owner and mtime. It passes over a member outside `data/` other than
`metadata.json`, and doesn't count it.

### Types

| tar type | Entry | Written by ark |
|---|---|---|
| `0`, and NUL as older tars write it | regular file | `0` |
| `7`, a contiguous file | regular file | no |
| `S`, a GNU sparse file, read with the holes filled in | regular file | no |
| `1` | hardlink | yes |
| `2` | symlink | yes |
| `3` | character device | yes |
| `4` | block device | yes |
| `5` | directory | yes |
| `6` | fifo | yes |

A member of any other type under `data/` is passed over and counted in `skipped`.

### PAX records

A PAX record carries what a ustar header field can't hold. ark sets the first three records of
the table; the tar layer writes the others when a value doesn't fit its field.

| Record | Written by | When |
|---|---|---|
| `SCHILY.xattr.<name>` | ark | once per xattr of the entry. `<name>` is the xattr name and the value its bytes, both raw |
| `SCHILY.devmajor` | ark | a device major above 2097151, in decimal. The header field then holds 0 |
| `SCHILY.devminor` | ark | a device minor above 2097151, the same way |
| `path` | the tar layer | a member name longer than 100 bytes or not ASCII |
| `linkpath` | the tar layer | a link target longer than 100 bytes or not ASCII |
| `mtime` | the tar layer | an mtime with a fraction of a second, before 1970, or from 2242-03-16T12:56:32Z on, in seconds with up to nine decimals |
| `uid` | the tar layer | a user ID above 2097151 |
| `gid` | the tar layer | a group ID above 2097151 |
| `size` | the tar layer | a size above 8589934591 bytes |

- `path`, `linkpath`, and xattr names and values hold the bytes as the snapshot has them, also
  when they aren't UTF-8, which POSIX asks of a record. A tool that converts them may change such
  a name.
- `SCHILY.xattr.` is the prefix GNU tar and star write and read. `SCHILY.devmajor` and
  `SCHILY.devminor` are the records of star and libarchive: bsdtar reads them, GNU tar doesn't.
- An import reads every record of the table. Of the others it ignores `uname`, `gname`,
  `atime`, `ctime`, and every record it doesn't know; the tar layer applies the `GNU.sparse`
  records of a sparse file.

## Root directory

A snapshot that stores its root directory, one whose manifest names a `root`, exports it as the
member `data/`, a directory with the root's mode, owner, mtime, and xattrs. A snapshot without
one, as of a byte stream, has no `data/` member.

An import that finds a `data/` member, or `data/.`, stores the root node from it and names it
under `root`. Without one it stores no root directory and names the node of the top-level
entries under `root_tree`.

## Hardlinks

ark writes a hardlink as a member of type `1` whose link name is the member name of the regular
file: `data/` and the file's path. Its header holds the mode, owner, and mtime of its own name and
a size of 0. Every hardlink of ark's tree names a regular file, so ark never writes a link to
another link.

An import takes more: a link to another link is stored with that link's target, and a link to a
symlink, a fifo, or a device node is stored as a copy of that entry under the link's name, as
[Tree node](tree-node.md#fields) says for a backup.

## Devices

A character or block device carries its major and minor number in the ustar fields, each up to
2097151. A larger number goes into `SCHILY.devmajor` or `SCHILY.devminor`. A fifo carries 0 in
both fields. An import takes the record over the field, and refuses a number above 4294967295,
which the tree can't hold.

## Times

An mtime goes out to the nanosecond, also one before 1970, see [PAX records](#pax-records). An
entry that has no mtime, which the tree stores as the lowest value, goes out with the mtime 0,
1970-01-01T00:00:00Z, and no record. An import stores that as a time, so the imported tree
differs from the exported one in that entry.

## How the archive grows

An import of version 1 reads the members it knows and drops the rest, so a later build adds to
the archive only by moves it can survive:

- What a restore may leave out goes into a PAX record or a tar member type that an import
  ignores: it drops every record it doesn't know, see [PAX records](#pax-records), and passes over
  a member of another type under `data/`, see [Types](#types).
- What a restore must honour, such as the archive form of a flag bit of the tree node, can't go
  there, since an import of version 1 would drop it and store a snapshot that restores without it.
  A later build that exports it also adds a key to `metadata.json` for it, which an import of
  version 1 refuses with `ErrUnsupportedFormat`, see
  [What an import refuses](#what-an-import-refuses).
- Another container is no move at all. An import tells gzip by its first bytes and reads anything
  else as a tar stream, so a zstd or encrypted archive fails as a stream that doesn't read, an
  error and not `ErrUnsupportedFormat`. A later build writes an uncompressed tar stream, and the
  user compresses it.

## What an export loses

The archive holds every byte of content, every entry, and every field of a tree entry except:

- the [extra field](tree-node.md#extra-field): no reader of version 1 hands it out
- ctime and inode: tar has no place for them, so the imported snapshot stores neither
- the absence of an mtime, see [Times](#times)
- the chunk boundaries and the tree node names: the import cuts and names them with the importing
  repository's keys and chunker
- `stats`, `writer`, and an `id` or `parent_id` that isn't 32 lowercase hex, see [Metadata](#metadata)

## What an import refuses

An import refuses what a later build may have written with `ErrUnsupportedFormat`, as a reader
of a repository does, see [Errors](../format.md#errors). The archive carries no tag, so anything
else it refuses may be damage or an archive no writer of version 1 made: such a refusal is an
error of none of the classes, in the table `error`. An import that fails stores no snapshot.

| Input | Class |
|---|---|
| a `metadata.json` above 4194304 bytes | unsupported |
| a `version` not written `1`, `1.0` among them, or none, judged before any data after the JSON value | unsupported |
| a key the manifest has no field for | unsupported |
| metadata that doesn't decode: not one JSON object, a value of another type, a number outside the range its row gives, or data after the JSON value | error |
| a string that begins with `hex:` in a way its stored form doesn't allow | error |
| metadata whose manifest would be above the maximum of a stored manifest | error |
| an `id` the repository holds | error |
| no `metadata.json`, or a second one | error |
| a tar or gzip stream that doesn't read | error |
| a member path that isn't clean: absolute, or with `.`, `..`, or an empty name in it | error |
| two members of one path, or two root members | error |
| a `data/` member that isn't a directory | error |
| a symlink or hardlink without a target | error |
| a hardlink whose target is outside `data/`, absolute or not clean, comes later in the archive, is missing, or is a directory | error |
| a device number above 4294967295 | error |

The size is judged first, then the `version`, then the keys, whatever else in the metadata
doesn't decode, as for a stored manifest.
