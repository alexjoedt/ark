# 0054: A reader refuses junk it can name and states what it never checks

Status: accepted
Date: 2026-12-07

## Context

A version 1 reader accepted values the pages did not mention: junk `time`, `memory`, `threads` and
`salt` in a `kdf: none` key file, a config `id` that is no hex, a `repository_id` of any text, a
config `id` that differs from the master key's, a `0x02` object with an empty payload, a chunk
longer than `max` and a key file `key` of any length up to 32 KiB. Tightening a reader after the
freeze refuses repositories an earlier build was allowed to store, so each value is decided once.

## Decision

Refused with `ErrUnsupportedFormat`, naming the key, before any KDF run:

- A `time`, `memory`, `threads` or `salt` in a `kdf: none` key file, where a writer stores none.
- A config `id` that is not lowercase hex of the length `Init` writes.
- A key file `key` above 970 hex characters. That is the most a writer of version 1 stores: a
  master key that did not compress, with nine fractional digits in `created`. It stores fewer
  when the key compresses or the fraction is shorter. The master key has no free-text field, so
  nothing a user writes can push a key past the bound; an earlier draft of this ADR counted a
  `label` field, dropped 2026-12-07 because no build wrote or read it, and a master key that
  carries one is refused like any unknown key. There is no lower bound, a short key fails at
  unseal.

Kept, and stated on the format pages as unchecked:

- Any non-empty `repository_id` in a master key, and a config `id` that differs from it:
  `config_hash` binds them.
- A `0x02` object with an empty payload.
- A chunk longer than `max`, which binds the writer of this repository only.

## Consequences

The three refusals have rows in "What a reader refuses" and cases in
`TestFormatPageStatesEveryRefusal`; a key file that fails them is passed over like any refused
key file and costs no KDF run. The three kept values are the reader's permanent leniency: a later
writer may rely on each. The fixtures, the `kdf: none` one included, open unchanged.
