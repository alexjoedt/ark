# 0046: Manifest and lock strings have a stored form

Status: accepted
Date: 2026-12-06

## Context

A manifest and a lock are JSON, and JSON holds only UTF-8. Their strings come from a file system,
a host or a flag and are any run of bytes. `encoding/json` wrote U+FFFD for every byte that is
not valid UTF-8. So the directories `d\xe9` and `d\xe8` got one `source_name` and formed one
series, and `ark forget --keep-last 1` removed the only snapshot of one of them. Host, tags,
comment, excludes, the `ark/path` label and the host and user of a lock lost bytes the same way.

After the freeze the JSON shape cannot change, so the rule had to be set before it.

## Decision

The writer escapes. A string that is not valid UTF-8, or that begins with `hex:`, is stored as
`hex:` followed by the lowercase hex of its bytes. Every other string is stored as it is. A
reader takes the bytes back and refuses a `hex:` string no writer stores (odd length, upper case,
no hex, bytes that need no escape) as an object that does not decode, `ErrUnsupportedFormat`
(ADR 0045).

- The rule covers `source_name`, `source_type`, `host`, `comment`, each string of `tags` and
  `excludes` and each value of `labels` in a manifest, and `hostname` and `username` in a lock.
  `source_type` is in it because it is part of the series key and a custom source names it.
- A label key stays refused when it is not valid UTF-8, the key of a source included: a key has
  no stored form. A label value a caller sets is still validated as UTF-8 by `ValidateLabels`.
- The rule sits where a manifest and a lock are marshalled and unmarshalled, the archive
  metadata of an export and an import included. In memory a string is the caller's bytes, so the
  series key, the filters and the parent lookup compare bytes and did not change.
- `ark --json` prints the stored form, through the exported `StoredString`. A flag takes the bytes
  as they are and never reads `hex:`. A derived source name and a given one follow one rule.
- Not refusing such a string, because `arkfs` records the `ark/path` label itself: `--source`
  would not help a directory whose path is not UTF-8.
- Not an escape per byte, such as `\xNN`, because it is injective only when every string
  doubles the escape character, so strings that are valid UTF-8 would be stored changed too.
- Not hex or base64 for every string and no binary manifest, because that changes the shape of
  the manifest for every reader and every `--json` output.

## Consequences

Two strings never share a stored form, and no writer of version 1 stores U+FFFD in place of a
byte. A string that begins with `hex:` is stored at twice its length, which only that string pays.

A consumer of `--json` that wants the bytes of a `hex:` string decodes the hex. The stored form
is no input: `--source hex:64e9` names a source called `hex:64e9`.

A manifest or a lock that a build before this rule wrote with a string beginning with `hex:` no
longer decodes, unless the rest happens to be the lowercase hex of bytes that need the form.

`TestStoredStringIsDistinctAndReadsBack`, `TestManifestStringsAreStoredWithoutLoss`,
`TestLockStringsAreStoredWithoutLoss` and `TestNonCanonicalHexStringIsUnsupported` in
`storedstring_internal_test.go` pin the rule, `TestOddSourceNamesAreTwoSeries` in
`cmd/ark/storedstring_linux_test.go` the command line. `docs/format.md` states it under "Stored
form of a string".
