# Mount

`ark mount` shows every snapshot of a repository as a read-only directory tree. You can browse
old versions with `ls`, compare them with `diff`, and copy single files back with `cp`, without
restoring a whole snapshot.

## Mount a repository

Mounting needs FUSE on your machine, see [Platforms](#platforms). Then:

```bash
mkdir -p /mnt/ark
ark mount /mnt/ark
```

The command keeps running and serves the mount until you press Ctrl-C. Work in a second shell:

```bash
ls /mnt/ark/sources/files/laptop/home/alex/latest/
cp /mnt/ark/sources/files/laptop/home/alex/latest/notes.txt ~/notes.txt
```

The mount shows the snapshots that existed when it started. To see newer ones, unmount and mount
again.

## Find a snapshot

The mount offers three ways to reach a snapshot:

```
/mnt/ark/
  ids/<id>/                                  one directory per snapshot
  tags/<tag>/<time>/                         the snapshots with that tag
  sources/<type>/<host>/<source>/
      <time>/                                one directory per snapshot of the series
      latest -> <newest time>
```

`sources/` is usually the one you want. It follows the [series](series.md): pick the type, the
host, and the source, and you get that series' snapshots by time, with `latest` pointing at the
newest.

Take a repository with two directory backups from the host `laptop`, a Docker volume, and a stream
from a program that recorded no host:

```
sources/
  files/
    laptop/
      home/alex/
        2026-11-16 09:00:00/
        2026-11-16 21:00:00/
        latest -> 2026-11-16 21:00:00
      srv/app/
        2026-11-16 12:00:00/
        latest -> 2026-11-16 12:00:00
  docker-volumes/
    laptop/postgres_data/...
  streams/
    _/dump/...
```

- `<type>` is the source type in the plural: `files`, `docker-volumes`, `streams`.
- A source path nests. `/home/alex` becomes `home/alex/`, so `/home` and `/home/alex` share `home/`.
- An empty host shows as `_`.

## Unmount

Press Ctrl-C in the shell that runs `ark mount`. SIGTERM and SIGHUP, which a dropped ssh session
sends, unmount the same way.

If a process still uses the mount, for example a shell whose working directory is inside it, ark
keeps serving and tries again every second. Leave the directory, and the unmount goes through. A
second Ctrl-C, or SIGTERM, quits at once with exit code 1 and leaves the mount point for you to
unmount by hand. A second SIGHUP doesn't: after a dropped session ark keeps trying until the mount
is free.

## Mount and prune

A mount holds a shared [lock](concepts.md#locks) for as long as it runs. Backups and restores work
as usual, but `ark prune` and `ark forget` exit 3 until you unmount. With `--lock-wait`,
they wait that long first.

## Platforms

| Platform | Requirement |
|---|---|
| Linux | FUSE 3: `/dev/fuse` and `fusermount3`, in the package `fuse3` |
| macOS | [macFUSE](https://macfuse.github.io/); best effort |
| Windows, 32-bit Linux | not supported |

## Details: special files

A fifo or a device node of a snapshot shows up with its type and, for a device, its major and
minor number. A device number the kernel can't hold (on Linux a major above 4095 or a minor above
20 bits) shows as 0, 0. ark mounts with `nodev` on Linux, so opening a device node fails and never
reaches the device of your machine. Opening a fifo blocks: the kernel opens it as a pipe that
nothing writes to. A tool that reads every file, such as `diff -r` or `sha256sum`, hangs on one;
leave fifos out, for example with `find -type f`.

## Details: names and extended attributes

A file name that isn't valid UTF-8 shows up under the bytes the snapshot stores, so you can list,
read, and copy it like any other file. The extended attributes a snapshot stores show up as well:
`getfattr -d -m -` lists them and `cp -a` carries them along. Plain `getfattr -d` shows only the
`user.` ones. A hardlink shows its target's attributes. The mount is read-only, so setting an
attribute fails. On Linux, a value or a list of names longer than 64 KiB can't be read through the
mount: the kernel hands out no more, and reading it fails with "Argument list too long".

ark mounts with `nosuid` on Linux, so a setuid bit or a file capability a snapshot stores gives a
program run from the mount no privilege on your machine.

## Details: the directory of a snapshot

The directory of a snapshot, such as `ids/<id>/`, shows the mode, owner and mtime of the directory
the snapshot was taken of, so `cp -a` of it carries them along. A snapshot that stores no root
directory, such as one read from stdin, shows the mode 0755 and the time of the snapshot.

Showing them opens the snapshot. The kernel asks for the attributes of every entry it lists, so
the first `ls` of a directory of snapshots, such as `ids/`, reads from the repository once per
snapshot in it. On a remote repository with many snapshots that listing takes a while; the next
one is served from memory.

A snapshot that can't be opened keeps its directory. It shows the mode 0755 and the time of the
snapshot, and reading below it fails. `ark mount` prints the reason.

## Details: link counts and sizes

Every entry shows a link count of 1, also a file with hardlinks in the snapshot. A hardlink shares
the inode of its target, but nothing in the mount says the file has several links. `cp -a` out of
the mount therefore makes independent copies. To keep hardlinks, restore with `ark restore`. Every
entry reports its size in 512-byte blocks, the same on every platform. `du` therefore counts a
hardlinked file once per name, so its total can exceed what `ark restore` writes.

## Details: directory names

Hosts and source names are free text, and not every one of them works as a directory name. ark
adjusts the names that don't:

- A `/` in a host becomes `_`.
- A host or path element gets a `_` in front when it's empty, is named `latest`, looks like a
  time, or starts with `.` or `_`.
- Two snapshots in the same second in one directory, a series or a tag: the second one gets the
  suffix `-1`, the next one `-2`.
- `ids/` uses the short ID. When two snapshots share that prefix, it uses the full ID.

Two names can end up the same after these changes, or a relative source name can collide with an
absolute one. The later one then gets a `-1` or `-2` suffix. Only such names depend on which other
snapshots exist:

| Name | Directory | Becomes, once the other exists |
|---|---|---|
| relative source `home` | `home/` | `home-1/`, when a snapshot of `/home` exists |
| host `a/b` | `a_b/` | `a_b-1/`, when a host named `a_b` exists |
