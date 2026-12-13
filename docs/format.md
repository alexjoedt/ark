# Repository format

This page describes what ark stores in a repository, format version 1. The byte layout is the
contract of the version: a build reads and writes exactly this. What each object reveals to
someone who can read the storage is in [Security](SECURITY.md).

For the ideas without the bytes, see [How ark works](concepts.md).

Fixed inputs and outputs for the wrap key, sealing, names, packs, and index objects are on
[Test vectors](format/vectors.md).

## Version

The `config` object carries `version`.

- A build opens its own version and every earlier one from version 1 on. It refuses a later
  version with `ErrUnsupportedFormat`; the message names the version found and the version the
  build reads.
- A build reads `version` of the config before it opens a key file, and judges a number above
  its own before anything else in the config: whatever a later format version adds, removes, or
  writes in another form, a build of version 1 reaches that message. The config isn't
  authenticated at that point; the number only picks the error. Any other `version` is judged
  once a key file has bound the config, as [What a reader refuses](#what-a-reader-refuses) says.
- Version 1 is the first stable format. `v0.5.0` is the first release that writes it, and it is
  frozen since: every later release reads what an earlier one from `v0.5.0` on wrote, and writes
  nothing that an earlier one refuses unless the user turns it on.
- A later release changes version 1 only in ways an earlier build refuses, never reads, or
  carries without giving it a meaning, see [How version 1 grows](#how-version-1-grows). Anything
  else is another format version.
- A later format version reads version 1 for good, but writes only itself (ADR 0051). Moving a
  repository to it is an export and an import into a new repository, through the
  [Export archive](format/archive.md).

## Errors

The errors on this page are the sentinels of ark's Go package. Another implementation needs no
names, only the classes they fall into, because each class asks a reader for something else:

| Class | Errors | What a reader does |
|---|---|---|
| unsupported | `ErrUnsupportedFormat` | stops: a later build wrote it. Never skip, repair, or delete it. |
| damaged | `ErrCorruptConfig`, `ErrCorruptManifest`, `ErrCorruptChunk`, `ErrCorruptTree`, `ErrCorruptIndex` | reports damage to that object |
| missing | `ErrMissingChunk`, `ErrMissingTree` | reports a blob the index doesn't place in a stored pack; an unindexed pack may still hold it |
| no password | `ErrPasswordRequired` | asks for a password: the repository has one |
| wrong password | `ErrWrongPassword` | asks for another password |
| needs no password | `ErrNotPasswordProtected` | opens without a password: the repository has none |
| locked | `ErrRepoLocked` | waits and tries again, or gives up: another operation holds a conflicting lock |

A tag that doesn't verify is never unsupported: only a holder of the key can write something a
later build reads. It is damage, or a wrong password for the master key.

## Layout

```
config/      config: plaintext JSON, authenticated through a hash sealed in the master key
             features: optional sealed JSON, the features the repository requires
keys/        key files: the master key sealed under the password
datapacks/   packs of file content chunks
treepacks/   packs of directory nodes
dataindex/   index objects: which pack holds which chunk
treeindex/   index objects: the same for directory nodes
snapshots/   one sealed manifest per snapshot, named by a random ID
locks/       sealed shared and exclusive locks
lostpacks/   at most one sealed marker, see below
```

- `config`, `features`, the key files, the manifests, the locks, and the marker are single
  objects, one per file.
- Chunks and directory nodes are never stored alone. They live in packs, and the index finds them.
- A directory node is binary, not JSON. Its layout is on a page of its own:
  [Tree node](format/tree-node.md).
- A snapshot ID is 128 random bits as 32 lowercase hex characters. It says nothing about the
  snapshot's series or time.

### Sharding

The directory and SFTP backends shard `datapacks/` and `treepacks/` one level deep by the first two
characters of the name. A pack is `datapacks/3f/3f9a...`. That makes at most 256 directories per
namespace, created when first needed. All other namespaces are flat. A name of one character has
no shard and is stored next to the shard directories. No object of the format has such a name: a
pack name is 64 characters.

Sharding is a property of those backends, not of the format. The memory backend and any other
implementation of `ark.Backend` store the same names.

The same two backends write an object to a temporary file in its directory and rename it into
place. The temporary file's name starts with `.ark-tmp-`, and a write that was cut off leaves it
behind until the next prune removes it, except in `locks`. Where the server can't rename over an
object, the backend first renames the old object aside to a name that starts with `.ark-old-`, and
a write that fails can leave that file behind too. Nothing removes an aside file: it may hold the
only copy of the object, which belongs at the same path without the prefix. No object of the format
has a name that starts with `.`, and no name is empty or holds `/` or `\`. A backend refuses such a
name, so none can reach outside its namespace or shard (`ark.CheckName`).

The listings of both backends skip every name that a backend refuses: one that starts with `.`, and
one that holds `\`, which a file name can on Linux. So does a reader of their layout. They also
skip every entry outside the layout: a directory in a flat namespace, a file next to the shards
whose name has two characters or more, a directory next to the shards whose name isn't two
characters, a directory in a shard, and a file in a shard whose name doesn't start with the shard's
name. That covers what other tools leave, such as `@eaDir`, `.DS_Store`, or `lost+found`. A file of
one character next to the shards is inside the layout, so a listing names it as an object: to ark,
a pack that no index lists. A listing follows symbolic links and Windows junctions,
so a namespace or a shard can live on another disk.

## Sealed objects

A sealed object is these bytes, in this order:

| Bytes | Content |
|---|---|
| 1 | the format byte |
| 24 | the nonce, random for every object |
| rest | the XChaCha20-Poly1305 ciphertext of the payload, its 16-byte tag at the end |

- Under format byte `0x02`, the payload is one zstd frame of the content.
- Under format byte `0x03`, the payload is the content as it is. The writer picks it when the
  zstd frame wouldn't be smaller.
- The byte `0x01` is retired. No object of version 1 carries it, and no later codec is ever
  assigned to it.
- The associated data is the format byte followed by `<namespace>/<name>` in ASCII, for example
  `snapshots/<id>` for a manifest. An object moved to another name or relabelled with the other
  codec fails on its tag.
- A reader opens both format bytes, for every object. It checks the tag first and judges the byte
  after it.
- An object shorter than 41 bytes, the format byte, nonce and tag, doesn't open.

Every key is the 32 raw bytes that its 64 hex characters in the [master key](#master-key) decode
to, never the hex text: `data_key` is the XChaCha20-Poly1305 key, `id_key` the HMAC-SHA256 key.

The zstd frame follows RFC 8878:

- A writer writes exactly one frame, with no dictionary. A content checksum is optional; a reader
  verifies it when the frame carries one. A writer keeps the window at most 8 MiB, the size RFC
  8878 asks every decoder to support. A reader takes the same windows for every object, up to 8
  MiB, and refuses a larger window; only the decompressed content is bounded by the object's
  [maximum](#maximum-size).
- A frame whose tag verifies and that doesn't decompress, with a dictionary, a larger window, or
  bytes that aren't a frame, is `ErrUnsupportedFormat`, like an unknown format byte.
- A `0x02` object whose payload is empty or holds only a skippable frame reads as empty content.
  ark doesn't check for it, and it stays valid.
- ark also reads several frames in a row and skippable frames. No writer of version 1 writes
  them, and another reader may refuse them.
- The codec is the writer's choice. ark writes zstd at its default level and falls back to raw,
  but another writer may use any level, or raw for every object. No name depends on the codec:
  names hash the content, not the sealed bytes.

Index objects, manifests, locks, the lost-pack marker, and `features` are sealed with the data key
under their own name. The `key` field of a key file is sealed under the wrap key, with the
associated data `keys/<name>`. The config isn't sealed. Blobs and pack tables have their own
associated data, see [Packs](#packs).

### Maximum size

Every single object that a reader reads has a maximum. It bounds the stored object and its
decompressed content alike:

| Object | Maximum, bytes |
|---|---|
| config, key file | 65536, as stored |
| `features` | 65536, stored or decompressed |
| lock | 65536 |
| manifest | 1048576 |
| index object | 67108864 |

- A writer never stores a larger one. It keeps the content of a lock, manifest, or index object 41
  bytes under the maximum, so the object fits even when it's stored raw. A backup checks the
  manifest it would store, with every field it doesn't know yet at its widest, before it reads a
  file. An import checks it the same way once it reads the archive metadata, under the root key
  that metadata names.
- A reader reads at most the maximum and one byte of the object, and refuses a larger one with
  `ErrUnsupportedFormat` before it checks the tag. After the tag it refuses content past the maximum
  with `ErrUnsupportedFormat` too, whatever the window of its frame. A first frame that declares a content size above the maximum
  is refused before any decoding. For a maximum under 8 MiB, any other frame is decompressed only
  until it passes the maximum, a block at most past it, however many frames follow and whether
  they declare a size.
- Packs have none: a reader takes a blob by its range, and a pack whole only to check or rebuild.
  The lost-pack marker has none either: a reader asks whether it exists and never reads it.
- Index objects stay far under their maximum. An object is closed only between packs, so the
  largest one a build writes lists 49 999 blobs of earlier packs and a full pack of 41-byte blobs,
  about 21 MiB.

## JSON objects

`config`, `features`, key files, the master key, manifests, and locks are JSON objects. The
tables below name every key a version 1 build writes or reads. A key marked optional is left out
when it's empty or zero.

### Times

- A writer stores every time in these objects as an RFC 3339 string in UTC, with up to nine
  fractional digits, for example `2026-11-21T18:35:07.123456789Z`.
- A reader accepts any offset and takes the instant. It keeps no zone.
- A time lies in the years 0 to 9999, the years RFC 3339 spells with four digits. A reader refuses
  a time outside them like any value of another form, and a writer has none to store: a backup
  with such a snapshot time fails.

### Numbers

- Every number is a whole number in the range its row gives, both ends included. The range is the
  same on every platform: no number is as wide as the machine word of the build that wrote it.
- A writer refuses to store a number outside its range.
- A reader refuses a number outside its range, as [What a reader refuses](#what-a-reader-refuses)
  says for its object. It refuses a number with a fraction or an exponent in the same way, also
  one whose value is whole, as `1.0` or `1e3`.
- The ranges of the [statistics](#statistics) end at 9223372036854775807, which is 2^63 - 1. A
  reader must not read a number as a double: a double holds every whole number only up to
  9007199254740992, which is 2^53, and a JSON library that decodes every number into one changes
  the larger ones.

### Spelling

A writer writes:

- UTF-8 JSON, every key exactly as a table below spells it, in lower case, and each key once
- no `null`: a key without a value is left out when its row marks it optional, else it holds the
  zero value of its type
- every number as a decimal integer, with no fraction and no exponent
- hex in lower case
- a string that a person or a system gives in its [stored form](#stored-form-of-a-string)

A string may escape any character. ark escapes what Go's `encoding/json` escapes by default:
besides `"`, `\` and control characters, `<`, `>`, `&`, U+2028, and U+2029 as `\u003c`, `\u003e`,
`\u0026`, `\u2028`, and `\u2029`. Whitespace between tokens is allowed.

ark reads more than that, because it decodes with Go's `encoding/json`:

- a key in another case, `Version` for `version`. A later version never adds a key that differs
  from an existing one only in case.
- a key twice: the last one counts
- `null`: the field keeps its zero value
- a key left out that isn't optional: the field keeps its zero value too, which is the empty
  string, 0, `false`, an object of zero values, or the time `0001-01-01T00:00:00Z`. Where a rule
  of this page refuses that value, the object is refused: a `version` of 0, an empty `kdf`, a
  chunker size of 0. Otherwise the object reads, and the zero
  value counts where the key is used: a key file without `key` doesn't open and is
  `ErrWrongPassword` (see [Key file](#key-file)), a master key without `config_hash` fails `Open`
  with `ErrCorruptConfig` (see [Master key](#master-key)), and a lock without `time` carries the
  year 1 and is [stale](#stale-locks) for every reader at once.
- a string that isn't valid UTF-8: each invalid byte reads as U+FFFD
- `-0` for a number of the [statistics](#statistics): it reads as 0. Every other number refuses
  it.
- upper case hex in `data_key`, `id_key`, and `chunker_seed` of the master key, and in `key` of a
  key file. A `salt` in upper case is refused, see [What a reader refuses](#what-a-reader-refuses).

No writer of version 1 writes any of these. Another reader may refuse them with
`ErrUnsupportedFormat`.

### Stored form of a string

A manifest and a lock hold strings that a person or a system gives: a path, a host name, a tag.
Such a string is any run of bytes, and JSON holds only UTF-8. A writer stores it in one of two
ways:

- A string that isn't valid UTF-8, or that begins with `hex:`, is stored as `hex:` followed by
  the lowercase hex of its bytes.
- Every other string is stored as it is.

| String | Stored form |
|---|---|
| `/srv/data` | `/srv/data` |
| `d` and the byte `0xe9` | `hex:64e9` |
| `hex:beef` | `hex:6865783a62656566` |

The rule covers the strings whose rows say "string, stored form":

- in a [manifest](#manifest): `source_name`, `source_type`, `host`, `comment`, every string in
  `tags` and `excludes`, and every value in `labels`
- in a [lock](#lock): `hostname` and `username`

It covers no key and no string that has a form of its own, such as an ID or a time. A key in
`labels` is always valid UTF-8: a writer refuses any other key.

- Two different strings never have the same stored form.
- No writer of version 1 stores U+FFFD in place of a byte that isn't valid UTF-8.
- A reader that finds `hex:` at the start of such a string takes the bytes from the hex. It
  refuses a `hex:` string that no writer stores: hex of odd length, hex in upper case, anything
  that isn't hex, and the hex of bytes that a writer stores as they are, as `hex:64` for `d`.
  See [What a reader refuses](#what-a-reader-refuses).
- ark holds such a string as its bytes: it compares, filters, and groups snapshots by the bytes,
  never by the stored form.

### What a reader refuses

A reader refuses what a later build may have written with `ErrUnsupportedFormat`. It never skips
such an object and never reports it as damaged.

| Input | Where |
|---|---|
| a format byte other than `0x02` or `0x03`, on an object whose tag verifies | every sealed object but the `key` of a key file |
| a key the reader has no field for | every JSON object on this page but the master key |
| a `version` from 0 to 4294967295 other than 1 | config, manifest |
| a `version` from 0 to 4294967295 other than 2 | key file |
| a `kdf` other than `argon2id` or `none` | key file |
| with `argon2id`, a `time`, `memory`, or `threads` outside the range its row gives, or a `salt` that isn't 16 bytes in lowercase hex | key file |
| with `none`, a `time`, `memory`, `threads`, or `salt` | key file |
| a `key` of more than 970 characters | key file |
| an `id` that isn't 64 lowercase hex characters | config |
| a `chunker` size outside the range its row gives, a `min` above `avg`, an `avg` above `max`, or an `avg` that isn't a power of two | config |
| a config, key file, or `features` object above 65536 bytes as stored | config, key file, features |
| a `features` object above 65536 bytes decompressed | features |
| a lock above 65536 bytes, a manifest above 1048576 bytes, or an index object above 67108864 bytes, stored or decompressed | lock, manifest, index object |
| more than 1000 objects in `keys/` | repository |
| no object in `keys/` | repository |
| a name in `required` | features |
| a name in `required_to_write`, in an operation that writes | features |
| a name in `required_to_remove`, in an operation that removes | features |
| a name that isn't 32 lowercase hex characters | manifest, once its tag verifies |
| both `root` and `root_tree`, or neither | manifest, once its tag verifies |

- An object can also fail to decode: it isn't valid JSON, a value has another type, a number has
  a fraction or an exponent or lies outside the range its row gives, a string begins with `hex:`
  in a way its [stored form](#stored-form-of-a-string) doesn't allow, or data follows its JSON
  value. Every JSON object like that is `ErrUnsupportedFormat` too, the sealed ones once their
  tag verifies: only a holder of the key stored it, so it's no torn write.
  A key file is plain JSON, so damage can leave one like that as well: the class stays, and the
  message says the key file may be damaged. A changed byte in its `key` fails like a wrong
  password, and the message of `ErrWrongPassword` names a damaged key file beside it.
- What a key file's `key` seals is the exception to every rule above. A reader judges none of it
  apart from the password: whatever keeps it from being a master key the reader uses is
  `ErrWrongPassword`, see [Master key](#master-key).
- An object whose tag doesn't verify is damaged, not unsupported. It gets the error of its
  namespace, for example `ErrCorruptManifest`. An object stored above its maximum is the
  exception: a reader refuses it by its size, before it checks the tag, see
  [Maximum size](#maximum-size).
- A key file is the one object a reader passes over when it refuses it: another key file may
  open the repository, see [Key file](#key-file).
- A lock that a reader refuses stops every operation that would take a lock, and it's never
  stale: its `time` isn't read. A lock whose tag doesn't verify is passed over.
- A manifest that a reader refuses stops every operation that lists the manifests or reads that
  one: `ark snapshots`, `find`, `info`, `check`, `prune`, forget by policy, a restore, `ls`,
  export or verify of that snapshot. Beside it
  these run, because they read no other manifest: restore, `ls`, export and verify of another
  snapshot by its full id, `forget <id>` of another snapshot, import, `repair index` and
  `key passwd`. `ark backup` runs too, since it can do without a parent: it finds none, reads
  every file again, stores the snapshot without a `parent_id` and warns once, naming the refused
  manifest, so that it exits 7. `ark forget <id>` still
  deletes one that doesn't decode, whose name isn't 32 lowercase hex characters, or that's past
  its maximum, stored or decompressed, unread, as it deletes one whose tag doesn't verify.
  It deletes no other refused manifest. A manifest whose `version` is absent or anything but `1`, or that has a key
  the reader has no field for, is refused for that, whatever else in it doesn't decode.
- A manifest past its maximum, stored or decompressed, is the one a reader passes over when it
  lists: `ark snapshots`, `find`, forget by policy, `forget --all`, `mount` and the docker volume
  listing leave it out, warn once for it and keep it, naming the `forget <id>` that removes it.
  `info`, `check` and `prune` still stop on it, as on any refused manifest: prune can't tell which
  objects it references. A backup goes on without a parent and warns, as beside any refused
  manifest. Naming it by id to the Go API `Snapshots`, with an ID filter, fails with the error
  instead of listing nothing; a filter that names others passes it over.

### Config

`config/config` is plain JSON, not sealed, with no byte before it. Its bytes are written once, by
`Init`. The SHA-256 of these bytes as stored is the master key's `config_hash`, so a changed byte
fails `Open` with `ErrCorruptConfig`. A reader hashes the bytes, not a canonical form, so the
spelling is the writer's choice; ark writes the keys in this order with no whitespace. A reader
reads at most 65536 bytes of it before anything authenticates it; ark writes well under 1 KiB.

| Key | Type | Optional | Content |
|---|---|---|---|
| `version` | number, 0 to 4294967295 | no | the format version, 1 |
| `id` | string, 64 lowercase hex | no | the repository ID, 32 random bytes |
| `created_at` | string, time | no | when `Init` ran |
| `chunker` | object | no | the chunk boundaries, see [Chunker](#chunker) |

### Chunker

The `chunker` object of the config. Every backup into the repository cuts chunks with these sizes,
in bytes.

| Key | Type | Optional | Content |
|---|---|---|---|
| `min` | number, 1 to 67108864 | no | no chunk but the last of a file is shorter than this, at most `avg` |
| `avg` | number, 1 to 67108864 | no | the target size, a power of two, at most `max` |
| `max` | number, 1 to 67108864 | no | the largest chunk, at most 64 MiB |

`ark init` writes `min` 262144 (256 KiB), `avg` 1048576 (1 MiB), and `max` 4194304 (4 MiB),
unless `--chunk-min`, `--chunk-avg`, or `--chunk-max` is given, see [init](cli/commands.md#init).
The bound on `max` lets every reader hold a buffer of `max` bytes, as ark's chunker does. `max`
binds the writer of this repository only: no reader compares the size of a chunk it reads with
it, so a later writer may cut differently.

### Chunker algorithm

ark cuts chunks with FastCDC and a gear hash. A writer that cuts the same way, with the same
sizes and `chunker_seed`, gets the same chunks as ark, and with the same `id_key` the same chunk
names. A writer that
cuts differently still writes a valid repository; its chunks just don't deduplicate against
ark's.

**Gear table.** The seed is the 32 bytes the master key's `chunker_seed` decodes to. The table is
256 unsigned 64-bit numbers: the first 2048 bytes of the ChaCha20 keystream (RFC 8439, 20 rounds)
with the seed as key, a zero nonce of 12 bytes, and block counter 0, where `gear[i]` is bytes `8i`
to `8i+7` read little endian. With a zero nonce, the original ChaCha20 with its 8-byte nonce and
64-bit counter gives the same keystream.

**Masks.** With `b` the base 2 logarithm of `avg`, rounded down. A config's `avg` is a power of
two, so `avg = 2^b`; only a test vector below takes another `avg`:

- `maskS = 2^(b+1) - 1`, the low `b+1` bits
- `maskL = 2^(b-1) - 1`, the low `b-1` bits, and 0 when `avg` is 1
- `normal = min + (avg - min) / 2`, with integer division

**Cut rule.** Every file is cut on its own, from its first byte. An empty file has no chunks. The
first chunk of the rest of a file, `data` of `n` bytes, is `cut(data)` bytes long; the cut repeats
on what follows it until nothing is left. All arithmetic on `fp` is unsigned 64-bit and wraps.

```text
cut(data):
  if n <= min: return n
  end = smaller of n and max
  fp = 0
  for i = min; i < end; i++:
    fp = (fp << 1) + gear[data[i]]
    mask = maskS if i < normal else maskL
    if (fp & mask) == 0: return i + 1
  return end
```

- The hash starts at 0 at offset `min` of each chunk. The bytes before it don't enter the hash.
- Up to `normal` the wider `maskS` makes a cut rarer, after it the narrower `maskL` makes one more
  likely. That keeps chunk sizes close to `avg`.
- A file's rest of at most `min` bytes is its last chunk. A rest without a cut point up to `max`
  is cut at `max`, or ends the file when it is shorter.

#### Chunker test vectors

Each vector gives a seed and the sizes, an input, and the chunk lengths in order. An input
`chacha20 <key> <n>` is the first `n` bytes of the keystream of the gear table rule with `<key>`
as key. An input `zero <n>` is `n` zero bytes. Seeds and keys are 32 bytes in hex.

```text
seed    000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f
min     4096
avg     16384
max     65536
input   chacha20 202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f 262144
lengths 6207 5867 27212 17014 7171 39978 9910 10137 15598 21079 5907 11909 13167 14185 18610
        13740 12098 12355
```

`avg` 3000 takes the masks of 2048, and `normal` is 2000:

```text
seed    404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f
min     1000
avg     3000
max     9000
input   chacha20 0000000000000000000000000000000000000000000000000000000000000000 65536
lengths 2479 2252 1895 1526 2153 2827 6888 1023 2147 2634 3094 2602 2277 3570 2841 2298 2651
        3414 3340 2288 3663 1402 3467 2805
```

Small sizes put many cuts near `min` and `normal`, and this input ends in a chunk of 1 byte:

```text
seed    6162636465666768696a6b6c6d6e6f707172737475767778797a7b7c7d7e7f80
min     64
avg     256
max     1024
input   chacha20 8485868788898a8b8c8d8e8f909192939495969798999a9b9c9d9e9fa0a1a2a3 8192
lengths 190 663 189 999 211 338 483 253 87 401 254 68 202 173 485 305 94 244 198 218 224 893
        201 218 167 161 272 1
```

Input without a cut point is cut at `max`:

```text
seed    000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f
min     4096
avg     16384
max     65536
input   zero 200000
lengths 65536 65536 65536 3392
```

### Key file

A key file is plain JSON, named by 16 random bytes as 32 lowercase hex characters. A reader reads
at most 65536 bytes of one; ark writes well under 1 KiB.

`Open` lists `keys/` and goes through the key files in listing order:

- `keys/` holds at most 1000 objects. `Open` refuses a repository with more with
  `ErrUnsupportedFormat` before it reads one, and a writer stores no key file beyond that.
- A reader tries only key files named 32 lowercase hex characters, the name a writer gives. It
  ignores every other name: the object isn't read, no KDF runs for it, and it isn't counted among
  the key files passed over; a failed `Open` names how many were ignored. The 1000 objects of the
  previous point count whatever their names.
- A key file the reader refuses (see [What a reader refuses](#what-a-reader-refuses)) is passed
  over, and so is one that vanished since the listing. No KDF runs for it. A later kind of key
  file beside one this build reads locks nobody out.
- argon2id runs for at most 20 key files. The ones after that aren't tried, so a password whose
  key file comes later in the listing doesn't open the repository. A key file with `none` costs
  no run and doesn't count. A writer stores no key file sealed under a password in a repository
  that holds 20 of them: the name is random, so the new one could be the 21st.
- The first key file that opens and is bound to the config wins. A key file that seals a master
  key of its own, under the user's password, listed before the genuine one, wins too, and the user
  then writes under keys it holds. 20 key files listed first that a reader tries lock out the right
  password, whoever stored them.
- A key file of `version` 1 is what `v0.4.1` and the builds before it wrote, and the retracted
  `v1.0.0` and `v1.0.1`. It has the keys of the table below, and its `key` can be sealed in a way
  that fails here like a wrong password, so the number is all that tells it apart. A reader
  passes it over like any other key file it refuses, and when it refuses every key file of the
  repository, the error names the earlier build.
- A `key` that isn't hex, or that decodes to fewer than the 41 bytes of a
  [sealed object](#sealed-objects), is no reason to pass the key file over. It is tried, and it
  doesn't open, like a `key` whose tag doesn't verify: `ErrWrongPassword`, also in a repository
  without a password. So is a `key` whose content is above 1024 bytes decompressed, ark writes at
  most 444: a first frame that declares more is refused before any decoding, and any other is
  decompressed only until it passes 1024 bytes, a block at most past it. A planted frame still
  costs the decoder an allocation of its declared window, at most 8 MiB: measured in process, 2 to
  3 ms and an allocation of that size against 0.1 ms and 10 KiB for a wrong guess, invisible beside
  argon2id at the CLI.
- A repository with no object in `keys/` fails `Open` with `ErrUnsupportedFormat`. So does one
  whose key files all vanished since the listing.
- When none opens, the error names how many key files were passed over, how many were
  ignored for their name and, when the 20 runs were used up, how many were left out behind them.
  An error about a changed config or a key file without a binding names none. Only when no key file was tried at all is the error the
  `ErrUnsupportedFormat` of a passed-over key file.

| Key | Type | Optional | Content |
|---|---|---|---|
| `version` | number, 0 to 4294967295 | no | 2 |
| `kdf` | string | no | `argon2id`, or `none` for a repository without a password |
| `time` | number, 1 to 16 | yes, absent with `none` | argon2id passes |
| `memory` | number, 8 to 1048576 | yes, absent with `none` | argon2id memory in KiB, at least 8 per thread, at most 1 GiB |
| `threads` | number, 1 to 255 | yes, absent with `none` | argon2id lanes |
| `salt` | string, lowercase hex | yes, absent with `none` | 16 random bytes; a reader refuses any other length |
| `key` | string, lowercase hex | no | the sealed [master key](#master-key), at most 970 characters: what ark writes with nine fractional digits in `created`, less when the master key compresses or the fraction is shorter |

The wrap key is argon2id (RFC 9106) of version `0x13`, with:

- the password as its bytes, unchanged: no Unicode normalisation and no trimming in the format.
  The CLI drops one trailing `\n` or `\r\n` of a password file or of the output of
  `--password-command`, see [Password](cli/index.md#password). The library refuses an empty
  password in `Init`, `Open`, and a password change: `ark.NoPassword()` is the repository without
  one.
- the salt as the bytes its hex decodes to
- `time` as the passes, `memory` in KiB, `threads` as the parallelism
- no secret and no associated data
- a tag of 32 bytes

With `none` the wrap key is 32 zero bytes. ark writes `time` 3, `memory` 65536, and `threads` 4.
These are the bounds of a reader, for good: `time` 16, `memory` 1 GiB and `threads` 255 at most,
`memory` at least 8 KiB per thread. A key file at them makes `Open` allocate 1 GiB and run for
tens of seconds. `ark key passwd` writes, for each of `time`, `memory` and `threads`, the larger of the
key file that opened the repository and these defaults.

### Master key

The JSON inside a key file's `key`. Every key file of a repository seals the same master key.

| Key | Type | Optional | Content |
|---|---|---|---|
| `data_key` | string, 64 lowercase hex | no | the key every other sealed object is sealed with |
| `id_key` | string, 64 lowercase hex | no | the HMAC key of chunk, node, index, and marker names |
| `chunker_seed` | string, 64 lowercase hex | no | the key of the chunk boundaries |
| `repository_id` | string, 64 lowercase hex | no | the config's `id` |
| `config_hash` | string, 64 lowercase hex | no | the SHA-256 of the config bytes |
| `created` | string, time | no | when the master key was made |

ark checks nothing more of `repository_id`: any non-empty string opens, also one that differs from
the config's `id`, and `config_hash` is what binds the key to the config.

A master key whose tag doesn't verify is `ErrWrongPassword`, and so is one whose tag verifies
over something a reader doesn't use as a master key:

- a format byte other than `0x02` or `0x03`
- a zstd frame or JSON that doesn't decode, or a key the reader has no field for
- a `data_key`, `id_key`, or `chunker_seed` that is missing or 64 zeros, or an empty
  `repository_id`

The error and its message are the same in every case. The wrap key comes from a password, and
whoever can store a key file can seal anything under a password they guess, or under several at
once, because the tag of XChaCha20-Poly1305 doesn't commit to its key. An error of its own for
what lies behind a tag that verified would tell them the password is among their guesses. So a
later build never changes the master key in place: it stores a later kind of key file, which a
reader tells by the plain header, see [How version 1 grows](#how-version-1-grows).

A master key a reader does use, with a `config_hash` that is empty or isn't the hash of the
config bytes, fails `Open` with `ErrCorruptConfig`.

### Manifest

`snapshots/<id>` is a sealed JSON object. `<id>` is the snapshot ID.

| Key | Type | Optional | Content |
|---|---|---|---|
| `version` | number, 0 to 4294967295 | no | 1 |
| `id` | string, 32 lowercase hex | no | the snapshot ID, the object's name |
| `parent_id` | string, 32 lowercase hex | yes | the snapshot the backup compared its files against |
| `created_at` | string, time | no | the snapshot time |
| `source_name` | string, stored form | no | the source name, see [Series](series.md) |
| `source_type` | string, stored form | no | the source type: `file`, `stream`, `docker-volume`, or the name a custom source gives |
| `labels` | object of strings, each value a string, stored form | yes | the labels, see [Labels](labels.md) |
| `excludes` | array of strings, stored form | yes | the exclude patterns of the source |
| `tags` | array of strings, stored form | yes | the tags |
| `host` | string, stored form | no | the host name |
| `comment` | string, stored form | yes | the comment |
| `root` | string, 64 lowercase hex | yes | the name of the [root node](format/tree-node.md#root-node), in a snapshot that stores the metadata of its root directory |
| `root_tree` | string, 64 lowercase hex | yes | the name of the node of the top-level entries, in a snapshot that stores no root directory |
| `stats` | object | no | the counters, see [Statistics](#statistics) |
| `writer` | string | yes | the build that stored the manifest |

- A reader takes the snapshot ID from the object's name, which the associated data binds. ark
  doesn't compare `id` with it and reports the name; a writer writes the same ID in both.
- A manifest has exactly one of `root` and `root_tree`. A writer sets `root` when the source
  reported its root directory, and `root_tree` when it reported none, as the source of a byte
  stream does. A reader refuses a manifest with both or with neither, see
  [What a reader refuses](#what-a-reader-refuses).
- ark checks `parent_id` and the value of `root` or `root_tree` for nothing more when it opens a
  manifest. A `root` or `root_tree` that isn't 64 lowercase hex fails the first read of the
  snapshot's entries, in ark with an error of none of the classes above. Another reader may report
  it as a damaged manifest.
- `writer` is `ark`, a space, and the version of the ark module in the build, as Go's build
  information gives it: `ark v1.1.0` for a release, `ark (devel)` for a build without one. ark
  sets it on every manifest it stores, and an import stores the importing build, not what the
  archive says. Another writer puts its own name and version there. A reader gives the string no
  meaning and refuses no manifest over it, also not one without the key. It isn't in the
  [stored form](#stored-form-of-a-string).

### Statistics

The `stats` object of a manifest. Sizes are in bytes. The deduplication and compression ratios
follow from the counters and aren't stored.

| Key | Type | Optional | Content |
|---|---|---|---|
| `total_files` | number, 0 to 9223372036854775807 | no | regular files in the snapshot, every further name of a hardlinked file included |
| `total_dirs` | number, 0 to 9223372036854775807 | no | directories in the snapshot, the root not counted |
| `skipped` | number, 0 to 9223372036854775807 | no | entries the source offered and the snapshot leaves out |
| `files_unchanged` | number, 0 to 9223372036854775807 | yes | files taken from the parent without being read |
| `warnings` | number, 0 to 9223372036854775807 | yes | entries the backup left out or stored as read because they changed while it read them, and entries it left out because the source couldn't read them, a hardlink to a left-out entry included, plus 1 when the backup found no parent because a manifest was refused or unreadable, or used none because the parent belongs to another source or its tree didn't load; absent means 0 |
| `total_size` | number, 0 to 9223372036854775807 | no | the content size of the regular files, a file under several names counted once |
| `stored_size` | number, 0 to 9223372036854775807 | no | the sealed size of the chunks this snapshot stored first |
| `new_chunks_raw_size` | number, 0 to 9223372036854775807 | no | the content size of those chunks |
| `chunks_total` | number, 0 to 9223372036854775807 | no | chunk references of all files |
| `chunks_new` | number, 0 to 9223372036854775807 | no | distinct chunks this snapshot stored first |
| `chunks_reused` | number, 0 to 9223372036854775807 | no | `chunks_total` minus `chunks_new` |
| `duration` | string | no | the run time in Go's duration syntax, for example `1m2.5s` |

The `duration` is what Go's `time.Duration.String` writes: `0s` for zero; below one second a
decimal number with the unit `ns`, `µs` (U+00B5), or `ms`, as `1.5ms`; from one second on hours,
minutes, and seconds with a decimal fraction, leading zero units left out, as `2.5s`, `1m2.5s`,
or `1h0m0s`. A duration that doesn't parse reads as 0 and fails nothing.

### Lock

`locks/<name>` is a sealed JSON object. `<name>` is 26 characters of the lowercase Crockford
base32 alphabet `0123456789abcdefghjkmnpqrstvwxyz`:

- 10 characters: the Unix time in milliseconds when the lock was taken, most significant
  digit first, padded with `0`
- 16 characters: 10 random bytes, 5 bits per character, most significant bit first

A writer draws the random bytes from a cryptographic source for every new lock. Names compare
as byte strings: the earlier name holds the earlier millisecond, and two locks taken in the same
millisecond order by their random part. A lock keeps its name when it's refreshed, so the name
says when it was taken and `time` when it was last written.

| Key | Type | Optional | Content |
|---|---|---|---|
| `time` | string, time | no | when the lock was taken or last refreshed |
| `exclusive` | boolean | no | true for an exclusive lock, false for a shared one |
| `hostname` | string, stored form | no | the host of the holder |
| `username` | string, stored form | no | the user of the holder, empty when unknown |
| `pid` | number, 0 to 4294967295 | no | the process ID of the holder |
| `uid` | number, 0 to 4294967295 | no | the user ID of the holder |
| `gid` | number, 0 to 4294967295 | no | the group ID of the holder |

`pid`, `uid`, and `gid` are the 32 bits of what the system reports. A holder on a system without
user or group IDs writes 4294967295, the value a [tree node](format/tree-node.md) stores for an
entry without an owner. No reader acts on the three: they tell a person who holds the lock. A
number beyond its range is refused like any other, see
[What a reader refuses](#what-a-reader-refuses).

When a lock is stale, and how locks are taken, refreshed, and released, is in
[Lock protocol](#lock-protocol).

### Features

`config/features` is a sealed JSON object. It's optional, and a repository without it requires
nothing. No build of version 1 writes it. A later release writes it when it changes what a whole
repository means: a name in `required` makes every earlier build refuse that repository, a name
in `required_to_write` leaves it to an earlier build to read, and a name in `required_to_remove`
leaves it to an earlier build to read and to add to.

| Key | Type | Optional | Content |
|---|---|---|---|
| `required` | array of strings | no | the features a build must know to open the repository |
| `required_to_write` | array of strings | yes | the features a build must know to write to the repository |
| `required_to_remove` | array of strings | yes | the features a build must know to remove from the repository |

- A name in `required` that the build doesn't know refuses the repository with
  `ErrUnsupportedFormat`. Version 1 knows no name, so any name refuses.
- A build that doesn't know a name in `required_to_write` stores, replaces, and removes no object
  but its own lock. It refuses every operation that does more with `ErrUnsupportedFormat`:
  backup, import, forget, prune, repair index, key passwd, and unlock, which removes the locks of
  others. It still runs restore, export, verify, check, ls, find, mount, snapshots, inspect, info,
  and a dry run of forget or prune, and it leaves the [lost-pack marker](#lost-pack-marker)
  unstored when one of them finds data lost. The column "Writes" under
  [Which lock an operation takes](#which-lock-an-operation-takes) lists every operation.
- A build that doesn't know a name in `required_to_remove` removes no snapshot, pack, index
  object, or lock of others. It refuses forget, by ID and by policy, prune, repair index, and
  unlock, `--force` included, with `ErrUnsupportedFormat`. It still runs every operation that
  only adds or replaces: backup, import, and key passwd, and every operation that
  `required_to_write` leaves running. It stores the lost-pack marker as usual, which only prune
  removes. The column "Writes" names these operations "removes". A lock it doesn't read, which a
  later build left behind, stops its backups too, until a build that knows the feature removes
  it with `ark unlock --force`.
- A name counts the same in every list: a build knows a feature or it doesn't. A name in
  `required` needs no entry in the other two, a name in `required_to_write` none in
  `required_to_remove`.
- The object has no other key, and no object of the format has a place for keys that a reader
  passes over: a reader refuses every key it has no field for, see
  [What a reader refuses](#what-a-reader-refuses). What an earlier build need not understand goes
  into a label under `ark/`, the extra field of a tree entry, or a namespace of its own.
  [How version 1 grows](#how-version-1-grows) says what an earlier build does with each.
- Removing the object lifts every requirement. A build of version 1 can't tell a repository
  that never had it from one that lost it, and an object in `config/` isn't protected from
  whoever can delete it. A build that turns on a name in `required` also stores its key files
  as a later kind that a build of version 1 passes over, so that removing `features` leaves the
  repository closed to an earlier build. It does that only for the password it holds. It must
  remove or rewrap every version 2 key file, those of other passwords too, since one it leaves
  opens the repository to a build of version 1 once `features` is gone. New key material that a
  later key file carries beside the master key of version 1 is derived from that master key with
  HKDF and stored nowhere else. This build's `key passwd` replaces the key file that opened the
  repository and no other, so material held in a later key file would go stale under the old
  password. A name in the other two lists has no such guard: it is
  a safety against a mistake, not against someone with write access to the storage.
- `Open` reads it with one `Get` after the master key is unsealed. It refuses over `required`
  only, since it can't know what the handle is used for.
- Every operation that takes a lock reads it again with one `Get`, once it holds the lock (see
  [Taking a lock](#taking-a-lock)), so a handle that stays open refuses a requirement stored
  after its `Open`. A writer that turns a feature on stores the object under the exclusive lock.
- Unlock takes no lock and reads it with one `Get` before it removes anything. Every other
  operation that takes no lock writes nothing and is checked at `Open` only.
- A tag that doesn't verify is `ErrCorruptConfig`.
- A reader reads at most 65536 bytes of the stored object, like the config and a key file, and
  refuses a larger one with `ErrUnsupportedFormat` before it checks the tag.
- `Init` refuses a backend that holds a `features` object with `ErrAlreadyInitialized`.

## Packs

A pack has three parts, in this order:

1. the sealed blobs, in arrival order
2. the sealed blob table
3. the length of the sealed table, 4 bytes little endian

**Blobs.** A blob is one chunk or one directory node, sealed on its own like a single object (see
[Sealed objects](#sealed-objects)). Its associated data is the format byte followed by
`chunks/<name>` for a chunk and `trees/<name>` for a directory node, where `<name>` is the blob's
hex name. No object is stored under `chunks` or `trees`. The associated data only binds a blob to
its codec, type and name, so the bytes of one blob, read where the index lists another, don't open.

**Table.** The table starts with the SHA-256 of the blob section, unkeyed, 32 bytes. One entry per
blob follows: its 32-byte name and its sealed length as 4 bytes little endian. Offsets follow from
the order. The table is sealed with the data key and, behind its format byte, the associated data
`datapacks/table` or `treepacks/table`, by the pack's namespace. That is the same for every pack
of a namespace, so the table opens from the tail of a pack alone: the last 4 bytes give its
length, the bytes before them are the table.

A reader that holds the whole pack hashes the blob section and refuses a table that carries
another hash. A reader that holds only the tail can't make that comparison. For such a reader, a
table moved in from another pack of the repository opens. It can't lead the reader to content
other than the blob a name stands for: a blob is bound to its own name and not to the table, so
each blob it lists that this pack doesn't also hold at that place fails to open.

**Names.** A pack is named by the hex SHA-256 of all its bytes. Chunk and node names are the hex
HMAC-SHA256 under the `id_key` of their plaintext: the content of a chunk, the bytes of a node,
before compression and sealing. The name of a pack isn't keyed.

**Size.** A pack closes once it holds at least 16 MiB of blobs, so it overshoots by at most one
blob. A blob of 16 MiB or more gets a pack of its own. The last pack of a run is as short as it
is. The size is the writer's choice: a reader takes a pack of any size within the limits below.

**Limits.** Offsets and lengths in the table and the index are 32 bits. The writer refuses a
sealed blob of 4 GiB or more. The blob section of a stored pack is therefore below 32 MiB, or one
blob below 4 GiB. A pack whose table lists 4 GiB or more doesn't parse. The sealed table and its
length come on top of the blob section.

**Reads.** Chunks go into `datapacks`, directory nodes into `treepacks`. A tree pack is fetched
whole when one of its nodes is first read, and serves the nodes beside it from memory. Chunks are
read by range.

### Check packs without ark

Because a pack is named by the hash of its bytes, `sha256sum` on the storage host checks every pack
against its name, without ark and without the key:

```bash
cd /srv/ark && find datapacks treepacks -type f -exec sha256sum {} + |
  awk '{ n=split($2,p,"/"); if ($1 != p[n]) print "damaged:", $2 }'
```

An index object, a manifest, or a lock is named differently and can't be checked this way.

`ark check --read-packs` runs the same comparison through ark, from any host that opens the
repository (see [Check](#check)).

## Index objects

There is one index per blob type: `dataindex` for chunks and `treeindex` for directory nodes.

The content of an index object, before it is sealed, is these parts in this order:

| Bytes | Content |
|---|---|
| 4 | the record count `r`, uint32 little endian |
| 4 | the pack count `p`, uint32 little endian |
| 32 × `p` | the pack names, the 32 bytes each hex name spells |
| 44 × `r` | the records |

A record is these 44 bytes:

| Bytes | Content |
|---|---|
| 32 | the blob name, the 32 bytes its hex spells |
| 4 | the number of its pack, from 0, in the pack names above, uint32 little endian |
| 4 | the offset of the sealed blob in the pack, uint32 little endian |
| 4 | the sealed length of the blob, uint32 little endian |

- A writer lists each pack once, in ascending byte order of the names. It sorts the records by
  blob name, then pack number, then offset, each in ascending order, and lists none twice. A
  reader relies on neither order.
- The content is sealed like any single object, with the data key and the associated data
  `dataindex/<name>` or `treeindex/<name>`.
- The name is the hex HMAC-SHA256 under the `id_key` of the content, the bytes in the tables
  above before compression and sealing, as for a chunk.
- Content that isn't exactly `8 + 32 × p + 44 × r` bytes long, or a record whose pack number is
  `p` or more, makes the object one that doesn't open, like a tag that doesn't verify. An object
  under a format byte the reader doesn't know fails the load with `ErrUnsupportedFormat`.

### When index objects are written

A backup writes index objects for the packs it stored:

- at a checkpoint: when a pack is stored while 50 000 blobs wait for an index entry, or 10 minutes
  have passed since the last checkpoint
- at its end

Further rules:

- A type of which a run stored no pack gets no index object. A backup that stores nothing new
  writes none.
- A backup never merges index objects.
- An object is closed once it lists at least 50 000 blobs. The last one of each write is as short
  as it is.
- ark never splits the blobs of one pack across two objects. A reader doesn't rely on it: it
  takes the records of every object it opens, so one pack may be listed by several, and a blob
  listed twice is taken from the pack with the smaller name.
- An object holds at most 67108823 bytes of content, the maximum less the 41 bytes of the seal,
  see [Maximum size](#maximum-size). With 40 bytes for the counts and one pack name, a pack that is
  listed in one object holds at most 1525199 blobs. ark's packs close at 16 MiB and hold about
  410000 at most, so none comes near it. A writer of another build with a larger pack splits its
  records across objects. ark's own prune and `repair index` refuse to store an object above the
  bound with an error, so the index of that type can't be written anew.

Prune writes the index of a type anew when a listed pack goes or is rewritten, when an index
object doesn't open, or when there are more objects than one per 50 000 blobs listed.

### How the index is loaded

ark loads an index when the first lookup of its type needs it. A repository is opened without
reading any index object, and an incremental backup with no changed file reads only the tree
index.

- A load ends with one listing of the pack namespace, taken after the index objects were read.
- A lookup passes over what the index lists in a pack that the listing lacks. Such a blob counts
  as missing, so a backup that reads its content stores it again.
- A listing that fails fails the load.
- Otherwise, a lookup returns the pack, offset, and length that the index lists, and reads that
  range. A range that runs past the end of the pack is damage to the blob: `ErrCorruptChunk` for a
  data pack, `ErrCorruptTree` for a tree pack.

### Blobs in two packs

Two writers may store the same new blob, so a blob can be listed for two packs. A read takes the
copy in the stored pack with the smaller name. Prune doesn't remove the second copy on its own. It
goes when prune deletes or rewrites the pack that holds it, see [Prune](#prune).

## Lost-pack marker

The marker tells every later backup that data went missing. It exists because a backup normally
trusts its parent and reads no data index.

### When the marker is stored

A load of the data index stores the marker when it finds a listed pack gone, or a data index
object that doesn't open.

- The object is `lostpacks/<name>`. The name is the hex HMAC-SHA256 under the `id_key` of the 9
  ASCII bytes `lostpacks`, so it differs between repositories.
- It's sealed like any single object, over empty content. Only its presence counts: a reader never
  reads it, so a marker of any size or one that doesn't open counts as present.
- A marker that is already stored is neither put again nor synchronized. The writer that put it
  synchronized it.
- Backup and import fail when they can't store it. Restore, export, verify, check, prune, and an
  index rebuild log the failure and go on.
- A prune dry run stores it too, and writes nothing else.
- No operation stores it in a repository that requires a feature to write that the build
  doesn't know, see [Features](#features). The ones that still run there go on without it.

### What a backup does with it

A backup that would take files unchanged from its parent proceeds as follows:

1. It asks for the marker with one request. A failed request counts as a marker.
2. Without a marker, it reads no data index.
3. With a marker, it loads the data index and reads again every file of which a chunk is in no
   stored pack.

The walk doesn't wait for the backup's own load of the data index. Two more rules cover what the
walk passed before the load finished:

- Once the load has finished and found the loss, the backup reads again every file that the walk
  reaches afterward and that has a chunk in no stored pack.
- A backup that took files unread and unchecked fails before it stores a snapshot when one of
  those files has a chunk in no stored pack and the backup didn't store that chunk again. The next
  backup reads them.

Unless its own load found the loss, such a backup asks for the marker a second time before it
stores its trees. When the marker is there, it loads the data index, or lists the data packs again
if it loaded the index before, and then looks those files up.

### When the marker is removed

Only prune removes the marker: under the exclusive lock, after the new index is durable, and once
every chunk that a snapshot references is listed in a stored pack.

An index rebuild never removes it. A snapshot may still reference a chunk whose records the
rebuild dropped.

## Order of writes

A backup and an import write in this order, and synchronize after each step:

1. packs
2. the index objects that list them
3. the manifest

A manifest therefore never refers to blobs without a durable index entry, and an index entry never
points at bytes that a power loss can still undo.

A long run does this in steps as it goes. An interrupted run loses at most the upload since its
last step. A pack that no index lists is left behind and removed by the next prune.

## Lock protocol

Operations that run at the same time coordinate through the objects in `locks/` (see
[Lock](#lock)). A writer of another implementation follows this protocol too, or a concurrent
prune deletes its packs. What a user sees of it, exit code 3 and `--lock-wait`, is in
[Concepts](concepts.md#locks).

### Timings

Durations are spelled as in [Statistics](#statistics).

| Name | Value | Meaning |
|---|---|---|
| settle delay | `200ms` | the pause between writing the own lock and listing again |
| refresh interval | `5m0s` | how often a holder writes its lock again |
| self-timeout | `22m30s` | how long a holder's lock may go without a write before the holder aborts |
| self-timeout check | `1s` | how often a holder compares its lock's age with the self-timeout |
| stale age | `30m0s` | the age of `time` from which any lock is stale |
| first backoff | `500ms` | the wait after the first rejected attempt, before jitter |
| longest backoff | `8s` | the bound of the doubled wait, before jitter |
| release timeout | `1m0s` | how long deleting the own lock may take |

### Which lock an operation takes

| Operation | Lock | Writes |
|---|---|---|
| backup, import, docker backup, profile backup | shared | yes |
| restore, export, docker restore | shared | no |
| check, verify | shared | no |
| ls, find | shared, one per snapshot walked | no |
| forget with `--dry-run` | shared | no |
| mount | shared, until it's unmounted | no |
| debug node | shared | no |
| forget | exclusive | removes |
| prune | exclusive | removes |
| prune with `--dry-run` | exclusive | no |
| repair index | exclusive | removes |
| key passwd | exclusive | yes |
| info with `--exact` | exclusive | no |

`init`, `snapshots`, `inspect`, `unlock`, `info` without `--exact`, `docker volumes`,
`docker host`, `profile list`, `profile show`, and `version` take no lock. `forget --prune` takes
the exclusive lock for the forget, releases it, and takes it again for the prune.

"Writes" says whether the operation stores, replaces, or removes an object other than its own
lock, which decides whether a feature in `required_to_write` stops it, and "removes" whether it
removes a snapshot, a pack, an index object, or a lock of others, which decides whether a feature
in `required_to_remove` stops it too, see [Features](#features). The lost-pack marker doesn't
count: an operation with "no" stores it when it finds data lost, and leaves it out where it may
not write. Of the operations without a lock, `init` writes and `unlock` removes.

Prune needs the exclusive lock because it deletes every pack that no index lists and every blob
that no snapshot references. A backup that runs has both: packs it has stored before the index
objects that list them (see [Order of writes](#order-of-writes)), and blobs, new ones and stored
ones it deduplicates against, that only its manifest references, and the manifest is written
last. Beside a prune, the backup would store a manifest that points at deleted blobs. Repair index
deletes the old index objects, including one a concurrent writer has just stored. Info with
`--exact` runs a prune dry run, which may store the lost-pack marker. Key passwd replaces the key
file. Forget needs it because it decides from the manifests it lists: two forgets with different
policies that list the same manifests can each remove what the other keeps, and leave a series
empty between them. A forget that only reports, `--dry-run`, deletes nothing and takes the shared
lock. What a forget leaves unreferenced is deleted by the next prune.

### Conflicts

- A shared lock conflicts with every exclusive lock that isn't stale.
- An exclusive lock conflicts with every lock that isn't stale.
- A lock never conflicts with itself, and a stale lock conflicts with nothing. Taking a lock
  never deletes a stale one; only `ark unlock` does.

### Taking a lock

1. List `locks/` and read every object, as [Reading locks](#reading-locks) says. Stop if one is
   refused. Back off if one conflicts with the class you want; nothing is written.
2. Name a new lock from the current time and write it, with `time` the same instant in UTC.
   A write that fails may still have stored the object: delete the name, then stop.
3. Wait the settle delay.
4. List and read again. Delete your lock and stop if one is refused. Delete your lock and back
   off if another one conflicts.
5. Read [`config/features`](#features), which may have been stored since the repository was
   opened. Delete your lock and stop if it requires a feature you don't know, doesn't open, or
   can't be read. A feature it requires only to write stops you only if the operation writes.
   An object that isn't there requires nothing.
6. Delete your lock and stop if the self-timeout has passed since the `time` it carries: others
   may already count it as stale.
7. You hold the lock. Refresh it until the operation ends, then release it.

Read what the operation decides from, the index above all, only once you hold the lock. An index
loaded before, also by an earlier operation of the same process, may list blobs that a prune has
deleted since, and a backup that deduplicates against them stores a manifest that points at
nothing.

Nothing breaks a tie. Two claimants that both pass step 1 and see each other in step 4 both back
off, whatever their classes; no name, time, or host wins. The second listing is what makes the
protocol safe: of two claimants, the one whose write landed later lists after the other's write,
so it sees the other's lock and backs off. No two conflicting locks are ever held at once, on a
backend that keeps what [What a backend must guarantee](#what-a-backend-must-guarantee) asks. Two
claimants can back off again on the next attempt, and the jitter spreads them apart.

### Backing off

Without a wait, the operation fails with `ErrRepoLocked` and names a conflicting lock. With a
wait, it tries again until the wait, counted from the first attempt, is used up. After attempt
`n`, counted from 0, it sleeps `d` plus a random duration below `d`, where `d` is the first
backoff times `2^n` or the longest backoff, whichever is smaller. It never sleeps past the end of
the wait. A rejection with no wait left fails with `ErrRepoLocked`.

### Refreshing

Every refresh interval, the holder writes its lock again under the same name, with `time` the
current instant in UTC and the other keys unchanged. A refresh that fails is tried again at the
next interval.

Every self-timeout check, the holder takes the age of its lock: the larger of the wall clock
time since the `time` last written, and the monotonic time since that write began. A write
counts once it has returned without an error; while a refresh hangs or after it failed, the age
runs on from the write before. The wall
clock counts the time a suspended host slept; the monotonic clock counts a write that hangs.
Once the age reaches the self-timeout, the holder aborts its operation and never writes the lock
again. It keeps checking while a refresh hangs, so a hung write can't keep the operation alive.

A check that runs on a timer sees a suspend only on its next tick, so the holder also takes the
age of its lock right before each index object, manifest, key file or lost-pack marker it writes
and each object it deletes. Past its self-timeout a holder writes none of those and deletes
nothing; it aborts instead. This check reads the holder's own clocks, never the lock object. Pack
writes go unchecked: a pack no index lists is what the next prune deletes. The check cannot stop
a request already in flight, so the rule holds only while each request finishes within the
margin below. A manifest write is checked again once it returns, and a backup or import whose
manifest landed past the self-timeout fails.

The self-timeout lies 7m30s below the stale age, so a holder stops writing before any other host
counts its lock as stale. The clocks of the hosts that share a repository must agree within that
margin.

### Stale locks

A lock is stale when its `time` is the stale age old or older, by the reader's clock. Nothing
else makes a lock stale, also not on the holder's own host. A lock that has no `time` key reads as
the year 1 (see [Spelling](#spelling)), so it's stale from the start: it conflicts with nothing,
and `ark unlock` removes it. A writer always writes `time`.

`hostname`, `username`, and `pid` name the holder for `ark unlock` and error messages. A reader
never asks whether that process still runs: a host name and a process ID don't identify a
process across PID namespaces, so a process of the same ID in another container may be the
running holder. A lock that a crashed operation left behind blocks conflicting operations until
it's stale or `ark unlock --force` removes it.

### Releasing

The holder deletes its lock object when the operation ends, also when it failed or was
cancelled. It stops refreshing first, since a refresh that returns after the delete stores the
lock again. A refresh in flight is waited for only until the self-timeout; should it return after
the delete, the holder deletes the lock again. ark gives the delete the release timeout. A lock whose delete fails stays until it's
stale, and blocks conflicting operations until then.

### Reading locks

Steps 1 and 4 read every object that the listing names. ark warns only in step 1, so it doesn't
warn about one object twice:

| Object | What a reader does |
|---|---|
| zero bytes long | ignores it: another writer's write in flight |
| gone between listing and reading, or gone once a read of it fails | ignores it: released since the listing |
| a tag that doesn't verify | passes over it and warns |
| a read that fails, for any other reason | stops with the read's error, also under a lock wait: the lock may be one that conflicts. In step 4, it deletes its own lock first |
| refused (see [What a reader refuses](#what-a-reader-refuses)), which includes JSON that doesn't decode under a tag that verifies | stops with `ErrUnsupportedFormat`, also under a lock wait and whatever its age: a holder of the key wrote it, and what it guards is unknown here. In step 4, it deletes its own lock first |

`ark unlock --force` removes every object the listing of `locks/` names without reading it, so the
passed-over, refused and unreadable ones go too, and every zero-byte object. It also removes locks that
running operations hold, so no operation of any build may run. `ark unlock` alone removes only
stale locks: it leaves a refused lock, which is never stale, and fails with that lock's
`ErrUnsupportedFormat`.

### What a backend must guarantee

Once a write returns, a listing that starts after it, on any host, names the object: a listing
reads its own and others' writes. A backend that needs a moment for that is safe as long as the
settle delay covers it. ark's local, SFTP, and in-memory backends list a finished write at once.

A write to a name that already exists, as a refresh is, replaces the object in one step: a
listing and a read see the old object or the new one, never a missing, empty, or partial one.
Otherwise a claimant can list `locks/` while a held lock is missing and take a conflicting one.
ark's local and in-memory backends replace in one step, and so does its SFTP backend on a server
that offers the `posix-rename@openssh.com` extension. On a server without it, the SFTP backend
renames the old object aside before it renames the new one into place, so a lock is missing for a
round trip at every refresh. Don't run a prune, repair index, or key passwd there while another
operation runs.

### What a later build may change

Nothing stored tells one build the timings of another, and a later release may work on a
repository beside a `v0.5.0` build. Such a release keeps five rules:

- The stale age only goes up. A `v0.5.0` holder goes on until its lock has gone 22m30s without a
  write, so no later build counts a lock as stale before its `time` is 30m0s old.
- The self-timeout only goes down. A `v0.5.0` build counts a lock as stale once its `time` is
  30m0s old, so a later holder aborts once its lock has gone 22m30s without a write, or sooner,
  as [Refreshing](#refreshing) says.
- The margin is never relaxed. Between two builds it is the stale age of the one less the
  self-timeout of the other, so the two rules above keep it at 7m30s or more in every pair,
  beside a `v0.5.0` build too. The smallest margin among the builds that share a repository sets
  what the clocks of the hosts may differ by.
- An operation's lock only gets stricter. One that takes the shared lock may take the exclusive
  lock in a later build, and one that takes none may take one, never the other way round: a
  `v0.5.0` operation relies on what the classes under
  [Which lock an operation takes](#which-lock-an-operation-takes) keep away from it. A new
  operation takes the lock that those reasons ask of what it writes and deletes.
- The settle delay only goes up. A `v0.5.0` build lists again 200ms after it wrote its lock, and
  that wait is what lets a lock another host wrote a moment before show in the listing. A later
  build that waits less can list before a lock of a `v0.5.0` build shows, and take a conflicting
  lock beside it.

A lock with a key that a `v0.5.0` build doesn't know loosens none of this for that build. It
stops the build for as long as the lock is there, see
[How version 1 grows](#how-version-1-grows).

## Prune

Prune runs under the exclusive lock.

### What counts as unused

Prune counts each referenced blob as live in one pack. Of several copies, the live one is in the
stored pack with the smallest share of unreferenced bytes; of several such packs, in the one with
the smallest name. Every other blob byte is unused: blobs that no snapshot references, and the
other copies.

### What is deleted and rewritten

- Packs without a live blob are deleted.
- Packs that no index lists are deleted.
- A tree pack that holds an unreferenced node is always rewritten.
- Data packs that hold an unreferenced blob are rewritten, those with the largest unused share
  first, until their unused bytes are at most 5% of the blob bytes left after the prune.

The unused bytes that a prune reports can be more than 5%, for two reasons:

- A pack whose only unused bytes are second copies is never rewritten, and its second copies
  don't count against the 5%.
- A pack that the index lists and that is gone is left for `Check` to report and counts nowhere.

### How a rewrite works

1. Prune copies the sealed bytes of the live blobs into new packs as they are, without sealing
   them again, but it opens each one first. It does the same with the copy that stays of a blob
   whose other copy goes with its pack. A blob that doesn't open ends the prune with nothing
   deleted.
2. It writes the new index.
3. It deletes the old index objects.
4. It deletes the old packs.

Prune synchronizes between the steps. It deletes nothing when a snapshot references a blob that
no index lists.

## Check

`Check` verifies every snapshot. It reads every chunk and directory node that a snapshot
references through the index, and compares the index with the packs that are stored.

| Finding | Reported as |
|---|---|
| a manifest whose tag doesn't verify | error |
| a referenced blob that is missing or doesn't open | error |
| a hardlink whose target names no regular file of its snapshot, so that no restore can resolve it | error |
| a pack that the index lists and that is gone, when it held a blob that no stored pack holds | error |
| a pack that the index lists and that is gone, when stored packs hold every blob it listed | warning |
| a pack whose own table lists a referenced blob elsewhere, or not at all | error |
| a pack in which a referenced blob didn't open and that can't be read whole for that comparison | warning |
| a pack that no index lists | warning |
| an index object that doesn't open | warning |
| a lock that doesn't open: one whose tag doesn't verify, or an old one of zero bytes | warning |
| an aside file outside `locks/`, on a backend that can list them | warning |
| a listing of the aside files that fails | warning |
| a pack that isn't named by the SHA-256 of its bytes, when the packs are read | error |
| a pack that can't be read for that comparison, when the packs are read | error |

- A pack in which a referenced blob didn't open is read whole, and its own table is compared with
  the index. If they disagree, the index is wrong and the pack may be intact.
- A hardlink is checked like a restore follows it (see [Tree node](format/tree-node.md#fields)).
  The check goes on with the rest of the snapshot.
- An aside file is one whose name starts with `.ark-old-` (see [Sharding](#sharding)). The warning
  names the path the file belongs at. An aside file in `locks/` is passed over: the refresh of
  another operation's lock leaves one for a moment. ark's directory and SFTP backends list aside
  files; the memory backend has none.
- A lock that doesn't open is passed over, as [Reading locks](#reading-locks) says, and
  `ark unlock --force` removes it. A lock of zero bytes counts as a write in flight, and draws no
  warning, until the time in its name is the stale age old; one whose name holds no time draws
  the warning at once.
- `Check` reports nothing and stops with `ErrUnsupportedFormat` when it meets a lock, a manifest,
  an index object, or a blob that a reader refuses: a build that doesn't read what is stored can't
  say whether it's sound.

`Check` opens no other pack table. On its own it doesn't find a changed table in a pack whose
referenced blobs all open, a changed blob that no snapshot references, or a pack that was cut
behind its last referenced blob or that grew.

**Reading the packs.** `ark check --read-packs`, in the library `WithCheckReadPacks`, finds these.
It's off by default.

- After the snapshots, `Check` lists `datapacks` and `treepacks` once more and reads every stored
  pack whole, also one that no index lists.
- It compares the SHA-256 of the bytes with the name of the pack, and nothing else: it opens no
  table and no blob.
- An object whose name isn't 64 lowercase hex digits fails without a read. The error says that
  it has no pack name.
- A pack that fails is read a second time before it's reported, because a read that came back
  short looks the same.
- A pack that was listed and is gone when it's read is passed over. The next check compares it
  with the index.
- A pack that can't be read for another reason, such as an I/O error, isn't damage. The check
  goes on and lists it apart from the errors, as not compared.
- A pack that the check already reported as not named by its hash, because a referenced blob in
  it didn't open, isn't read or reported a second time.
- This is on top of the reads above, so the bytes of a referenced blob are read twice.
- The comparison needs no key. `sha256sum` on the storage host finds the same packs (see
  [Check packs without ark](#check-packs-without-ark)).

## Repairing the index

The index can be rebuilt from the packs. `Repository.RebuildIndex` does it, and `ark repair index`
runs it:

1. It reads every pack whole.
2. It checks that the pack is named by the hash of its bytes.
3. It writes a new index from the tables.
4. It deletes the old index objects.

A pack whose table doesn't open or carries the hash of other blobs, or whose name isn't the hash
of its bytes, is named in the result and contributes nothing. For that pack, the new index keeps
what the old one listed, except for blobs that a pack which opens holds as well.

A rebuild needs the repository to itself, like prune, and it downloads every pack. The format
doesn't require that: a table opens from the tail of its pack (see [Packs](#packs)).

## How version 1 grows

A format version 2 would still read version 1 but store only into new repositories, so every
user who goes on backing up would move to one.
Version 1 therefore grows in place, and only by the moves below. Each is something a `v0.5.0`
build refuses with `ErrUnsupportedFormat`, never reads, or carries without giving it a meaning,
so an earlier build never misreads, repairs, or deletes what a later one stored.

A release doesn't make these moves on its own. It stores what an earlier release refuses only
once the user has turned on what needs it, and until then every release from `v0.5.0` on works on
the repository beside every other.

| Move | What an earlier build does |
|---|---|
| a key added to a JSON object other than the master key, or another `version` of a manifest | refuses that object, see [What a reader refuses](#what-a-reader-refuses): a manifest stops every operation that reads it, a lock every operation that takes a lock |
| a later kind of key file: a key, another `version`, another `kdf`. A later master key or another format byte on it comes as one of these, since a reader reports whatever a `key` seals as a wrong password | passes that key file over and opens the repository through one it reads; with none it reads, it refuses the repository |
| a format byte other than `0x02` and `0x03` on a sealed object other than the `key` of a key file | refuses that object once its tag verifies, and whatever reads it stops: a blob the snapshots that reference it, an index object every lookup of its type. On a blob it goes with `required_to_write`: the index holds no format byte, so a backup of version 1 finds the blob by its name, references it unread, and then can't restore its own snapshot |
| a type byte, a flag bit from bit 3 to bit 7, or a version byte in a tree node | refuses that node, see [Tree node](format/tree-node.md#how-the-format-grows): a snapshot that doesn't reach it still restores |
| a pair in the extra field of a tree entry | keeps it with the entry byte for byte, gives it no meaning, and shows it to nobody: a restore, an export, a listing, and a mount hand out the entry without it, see [Extra field](format/tree-node.md#extra-field) |
| a namespace beside the ones under [Layout](#layout), or an object under another name in `config/` or `lostpacks/` | never reads it, and forget, prune, repair index, and `key passwd` leave it alone; `ark info` counts the bytes of an object in `config/` or `lostpacks/` |
| a label under `ark/` | keeps it with the snapshot, shows it and filters on it like any label, and gives it no meaning. Any source and any import can store one, only a caller's own labels are refused: a later meaning must be safe to forge, so informational only, never a proof, a pin or a way to hide a snapshot |
| a reference to a blob in a namespace of its own, in a label, or in an extra pair | marks no blob alive: a prune of version 1 follows the manifests under `snapshots/` and the tree nodes they reach, and deletes what only the reference holds, with exit 0. A later build that stores one turns on a name in `required_to_remove` first |
| a name in `required` of [`features`](#features) | refuses the repository, at `Open` and at the next lock of a handle that is open |
| a name in `required_to_write` of `features` | reads the repository and stores, replaces, and removes nothing but its own lock |
| a name in `required_to_remove` of `features` | reads the repository, backs up and imports into it, and removes no snapshot, pack, index object, or lock of others |

- A blob that only a new namespace, a label or an extra pair references is unreferenced to a
  prune of version 1. `required_to_remove` is the class for it: a build that doesn't know the
  name runs no prune, forget, or repair index, and so deletes none. The build that stores such a
  reference stores the name first, and an earlier build that backs up beside it only adds.
- A JSON key is never free. No object has a place for keys that a reader passes over, so a key is
  added only where earlier builds have to stop. What they may ignore goes into the three places
  of the table that they never read or give no meaning: a namespace, where an object beside the
  config or the marker counts as one, a label under `ark/`, the extra field of a tree entry.
- The extra field is the one place for what a later build stores for a single entry. It holds
  only what a restore may leave out: an earlier build restores, exports, lists, and mounts the
  entry without it, adds none of its own, and loses it without a warning where it writes the entry
  anew: in an export and import, and in its next backup of the same file when it reads the file
  again, or the entry is no file. A regular file it takes unread from the parent snapshot keeps
  the field, like its chunk list. A directory source reads a file again after a `chmod`, a
  `chown` or a `setxattr`, which move its change time, and when it was modified less than 2
  seconds before the parent's `created_at`, or later, so the field survives a file only while the
  file is taken unread. What a restore must honour takes a flag bit of the tree node or a feature, which an earlier build refuses. An
  extended attribute is no such place: it belongs to the file, and every build sets it on the
  restored file and writes it into an export.
- A later format byte keeps the envelope of a [sealed object](#sealed-objects): one byte, the
  nonce, XChaCha20-Poly1305 under the same key, and the same associated data. Only then does the
  tag verify for an earlier build, which tells a later codec from damage by nothing else. `0x01`
  is never assigned again.
- Pack tables and index objects have no version field and no reserved byte. Another layout of
  either goes under a new format byte on the sealed table or object, or behind a feature.
- A later writer keeps its tree packs small. A build of version 1 fetches a tree pack whole when
  it reads the first node in it, so every directory a version 1 build lists or restores costs the
  size of the pack that holds its node.
- A later writer that stores a lock a build of version 1 decodes, a lock with no key of its own,
  does so only in a repository whose [`features`](#features) name a feature in
  `required_to_write`. A build of version 1 takes such a lock for one of its protocol, with its
  classes and its stale age, whatever it means to the build that wrote it.
- A feature is for a change to what the whole repository means, where refusing single objects
  isn't enough: `required` when an earlier build would misread what it restores,
  `required_to_write` when it would only write wrongly, `required_to_remove` when it would only
  remove wrongly, such as a snapshot a later build keeps from forget or a blob referenced where
  prune can't see it. A change to the envelope of a sealed object is one for `required`. The
  build that turns a feature on stores `features` under the exclusive lock, before the first
  object that depends on it.
- The config never changes: its bytes are written once and the master key seals their hash. A
  key added to it exists only in a repository created with it, which every earlier build refuses.

The following aren't moves. An earlier build wouldn't refuse them. It would take them for
something version 1 describes:

| Not a move | What an earlier build would do |
|---|---|
| another layout under a format byte that version 1 reads | reads it as this page says, or finds that it doesn't open. The blobs of an index object that doesn't open count as missing, and a prune or an index rebuild deletes the object. An index rebuild names a pack whose table doesn't open as damaged. |
| an object in `datapacks/` or `treepacks/` that no index lists, or one in `dataindex/` or `treeindex/` that isn't sealed under its name as an index object is | takes the first for a pack that no index lists, which the next prune deletes unread, and the second for an index object that doesn't open, which a prune or an index rebuild deletes |
| a lost-pack marker under another format byte, or with content | counts it as the marker of version 1: only its presence is read, and the next prune that finds every chunk in place removes it |
| an index object that names a pack in a namespace other than its own | takes the pack for one that is gone: a load of the data index stores the lost-pack marker, a lookup passes over the blobs of that pack, and a backup that reads their content stores them again; a prune or an index rebuild drops what the index says about the pack, see [How the index is loaded](#how-the-index-is-loaded) |

What binds builds that run at the same time is under
[What a later build may change](#what-a-later-build-may-change) of the lock protocol.
