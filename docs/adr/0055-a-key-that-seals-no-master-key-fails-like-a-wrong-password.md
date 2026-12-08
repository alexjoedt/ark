# 0055: A key that seals no master key fails like a wrong password

Status: accepted
Date: 2026-12-07

## Context

XChaCha20-Poly1305 does not commit to its key: one ciphertext can carry a tag that verifies under
several keys. For every object but one that does not matter, because the data key is 32 random
bytes nobody can list candidates for. The exception is the `key` of a key file. Its wrap key comes
from a password through argon2id, and the parameters, the salt and the sealed bytes are whatever
the writer of the storage put there. Whoever can store a key file can therefore build one whose
tag verifies under each of a set of guessed passwords, and learn from a failed `Open` whether the
password is in the set: a partitioning oracle.

The bounds, from `keys.go`:

- A `key` is at most 970 hex characters, 485 bytes sealed, of which 444 are ciphertext: 27 full
  Poly1305 blocks and a tail. That leaves room for at most 28 keys under one tag, about 26 with the
  known techniques.
- `Open` runs argon2id for at most 20 key files, so one `Open` answers at most 560 guesses. It
  tries only key files named 32 lowercase hex characters, the name a writer gives and the one the
  associated data carries; a name of any other kind is passed over unread, so a key file cannot
  make the name longer or odder and the bound is the 1000 objects.
- A `key` decompresses to at most 1024 bytes and a first frame that declares more is refused
  before any decoding and any other stops being decoded once it passes that, a block at most past
  it. A planted frame still costs the decoder an allocation of its declared window, at most 8 MiB:
  measured in process, 2 to 3 ms and an allocation of that size, against 0.1 ms and 10 KiB on a
  wrong guess. Beside argon2id and the process start that is invisible at the CLI.
- The parameters are the attacker's, down to time 1 and 8 KiB, so the KDF costs them microseconds
  per guess. What slows the oracle is how often the user opens the repository.

The preconditions, all at once: the attacker writes to the storage; the genuine key file is
removed or pushed behind 20 planted ones, so every probe is a run that fails in front of the user;
the attacker sees the client's error or exit code, since the storage sees the same requests either
way; and the password falls to a few thousand guesses. Whoever can read the storage needs none of
this: the genuine key file verifies guesses offline, without limit.

The first key file that opens and is bound to the config wins, and the genuine file need not be
out of reach for that. A planted key file that seals a master key a reader uses under the right
guess, listed before the genuine one, opens the repository, and the user then writes under the
attacker's data key, which the attacker holds. The config is plain, so its hash is no secret
and the binding does not stop it. It needs the guess to be right, one per planted file. And 20
planted key files named like a writer's, listed before the genuine one, use up the 20 runs, so the
right password fails: a lockout until someone with access to the storage removes them.

The oracle was real, though. A tag that failed was `ErrWrongPassword`, exit 6. A tag that verified
over bytes that were no master key was `ErrUnsupportedFormat`, exit 1, with the key file named.
Any byte added to a key file is cheap only before the first release.

## Decision

The tag stays without a commitment, and `Open` gives one answer for every key that does not open.
Whatever a `key` seals that a reader does not use as a master key is `ErrWrongPassword` with the
message of a failed tag: an unknown format byte, a frame or JSON that does not decode, a key the
reader has no field for, a missing or zero `data_key`, `id_key` or `chunker_seed`, an empty
`repository_id`. The plain header keeps `ErrUnsupportedFormat`: it is judged before any unseal and
needs no password, so it tells nobody anything.

- Not a commitment in the key file, an HMAC of the wrap key that a reader checks before the
  unseal, because it changes a constant and not the property. A planted key file still answers one
  guess per file, so the same risk stays on the page with 20 guesses per `Open` in place of 560,
  and both vanish against the offline guessing the genuine key file gives any reader of the
  storage. With one answer for every failure the 560 need the timing of the client, not its
  error.
- Not a commitment on every sealed object, because no attacker can list candidates for a random
  data key, and it costs 32 bytes on each blob.
- Not `ErrUnsupportedFormat` for an unknown format byte or an unknown key behind a tag that
  verified, as every other sealed object has it. The format byte is the writer's, so a key file
  built for many guesses under a byte no build knows would keep the whole oracle. A later build
  that changes the master key says so in the header instead: another `version`, another `kdf`, or a
  key, which a reader passes over without a password.

## Consequences

A key file that was built for a set of guesses fails like any wrong password, in the error, the
message and the exit code: `TestPlantedKeyFileFailsLikeAWrongPassword` and
`TestKeyThatSealsNoMasterKeyIsAWrongPassword` on what a `key` can seal, and
`TestPlantedKeyFileExitsLikeAWrongPassword` for the command line, on the stored key file under
`testdata/planted-key`.

What stays, and is listed under the accepted risks of `docs/SECURITY.md`:

- A key file that seals a master key a reader does use, under one guess, still answers that
  guess: `Open` succeeds or fails on the config binding. That is one guess per key file and 20 per
  `Open`, what a commitment would have left too. When the guess is the user's password it wins
  over the genuine key file if it is listed first, and the user writes under the attacker's keys.
- 20 key files named like a writer's, listed before the genuine one, lock out the right password.
- The time `Open` takes differs by microseconds between a tag that verifies and one that does not,
  and by a few milliseconds for a planted key frame with a large window. Timing on the client is
  out of scope.

A commitment can not be required later. Every later format version reads version 1 (0051), so a
reader takes a key file without one for good, and a planted key file would simply leave it out. It
could only come as a later kind of key file together with a refusal of this one that the user
turns on.

The master key no longer grows in place. A user who opens a repository whose only key file seals
a later master key under the header of this one reads "wrong password", so no later build stores
that: `docs/format.md` lists the master key and the format byte of a `key` as the exceptions of
"How version 1 grows". A damaged key file reads the same way, and the message names it as a cause.
