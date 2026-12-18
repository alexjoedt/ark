# Security

This page is the threat model of an ark repository, at rest and in transit: what ark protects,
against whom, and what it knowingly doesn't protect.

Every guarantee and every accepted risk ends with the name of the test that pins it. The tests
carry the detail. `TestSecurityDocCitesDefinedTests` fails when a cited test doesn't exist, or
when a guarantee or risk cites none.

## In short

For a repository that was created with a password:

- **Reading the storage reveals no content.** Someone who can read every object learns no file
  contents, no file names, and no snapshot metadata.
- **Changing the storage can't forge a restore.** A modified, swapped, or moved object fails to
  open. A restore returns the bytes that were backed up, or an error.
- **The storage can still delete and roll back.** Someone who can write to the storage can remove
  data, and can put the repository back into an older state without being detected.
- **Sizes and timing show.** The number and size of the stored objects reveal roughly how much
  data a backup added and when.
- **The client is trusted.** A machine that holds the password can read, forge, and delete
  everything.

The sections below state each of these precisely.

## Assets

- File contents, and the metadata trees record for them: paths, file and directory names, symlink
  targets, xattrs, sizes, modes, owners and times.
- Snapshot metadata: host, tags, labels, comment, source name, creation time and statistics.
- The password and the master key it unlocks.
- The integrity of a restore: the bytes that come back are the bytes that were backed up.

## Attacker model

In scope are three attackers, alone or together:

- A passive reader of the backend: reads every object, listing, name and size, as often as they like.
- An active writer on the backend: modifies, truncates, swaps, moves, deletes and puts back old
  objects, and copies objects in from another repository, also one opened with the same password.
- A network attacker between the client and an sftp server, an S3 store, or a `rest:` server.

The guarantees hold for a repository created with a password. Data sent over sftp is already
sealed, so a network attacker on that path gains no more than an attacker on the backend: with the
host key verified, a passive reader of the traffic; with `insecure=1`, or as the server, an active
writer, every accepted risk included.

For an `s3:` repository, the backend is the bucket. Whoever holds the bucket, which is the store's
operator, its administrators, and every access key with a policy on the bucket or the prefix, is
the passive reader with read access and the active writer with write access. The same holds for a
network attacker on `s3:http://`, and on `s3:https://` for one with a certificate the client
trusts. The store also sees what ark asks of it: the access key ID, the client's address, and
every key, size, and byte range read, with its time. The secret key stays with the client.

For a `rest:` repository, the backend is the server and the storage behind it. Whoever runs either
is the passive reader and the active writer. So is every holder of the token, since the token is the
only thing `ark serve` asks for and it knows no read-only one, every accepted risk included; with
`--insecure-no-auth`, so is everybody who reaches the address:
`TestServeTokenAloneDeletesTheRepository`. The same holds for a network attacker on `rest:http://`,
who reads the token there, and on `rest:https://` for one with a certificate the client trusts. The
server also sees what ark asks of it: the token, the client's address, and every object name, size,
and byte range read, with its time. The password stays with the client, and the server needs none,
so it can't read a file name or any content: `TestPlainHTTPShowsTheTokenAndNoPlaintext`. A program
that mounts `arkrest.Handler` brings its own authentication, and the holder of what that accepts
takes the place of the token holder.

## Format

- Chunks, trees, the table of every pack, index objects, manifests, locks, the lost-pack marker
  and the `features` object are sealed under the data key as
  `format byte | 24-byte nonce | XChaCha20-Poly1305(payload)` with the associated data
  `format byte | <namespace>/<name>`, for the table of a pack the fixed name `table`. Under format
  byte `0x02` the payload is the zstd frame of the content. Under `0x03` it is the content as it
  is, which the writer picks when the zstd frame would not be smaller. An object that
  authenticates under any other format byte is refused with `ErrUnsupportedFormat`, and one whose
  format byte was changed, to the other or to any byte, does not open:
  `TestUnknownFormatByteIsRejected`, `TestWriterStoresABlobRawWhenZstdIsNotSmaller`. A key file's
  `key` field is sealed the same way.
- Chunks and trees are stored inside pack objects: each one sealed on its own as above, followed
  by a sealed table of their names and lengths that carries the SHA-256 of the bytes before
  it. A pack is named by the SHA-256 of its bytes, which are ciphertext throughout. The layout
  of packs and index objects is in [Repository format](format.md).
- Chunk, tree and index names are the hex HMAC-SHA256 of their plaintext under the repository's ID
  key, the lost-pack marker's that of its namespace name, manifests and locks are sealed under
  chosen names: snapshot IDs are 128 random bits in 32 lowercase hex characters, lock names a
  millisecond timestamp plus 80 random bits. A manifest that opens under a name of any other form
  is refused with `ErrUnsupportedFormat`, and an import of an archive whose ID has another form
  names the copy by the first 128 bits of the SHA-256 of that ID:
  `TestChunksAndTreesAreSealedUnderKeyedNames`, `TestSnapshotIDsCarryNoTimestamp`,
  `TestSnapshotUnderAnotherNameIsRefused`, `TestImportNamesAForeignIDByItsHash`.
- The master key holds the data key, the ID key, the chunker seed (which keys the chunk boundaries),
  the repository ID and `config_hash`, the SHA-256 of the config bytes Init stored.
- A key file seals the master key under a wrap key derived with argon2id from the password and a
  16-byte random salt: time 3, memory 64 MiB, 4 threads. Its plaintext is version, kdf, the three
  parameters, salt and the sealed key, with no hostname or username, unlike restic's key files:
  `TestInitWritesOneKeyFile`, `TestEveryFlippedKeyFileByteFailsOpen`.
- Open refuses a key file asking for more than time 16, 255 threads or 1 GiB of memory, or for less
  than 8 KiB of memory per thread, reads at most 64 KiB of a
  key file, the config or the features object, reads at most 1000 key files and runs argon2id for at
  most 20 of them, so a forged key file cannot make it allocate or spin without bound. It tries only
  key files named 32 lowercase hex characters and decompresses a `key` to at most 1024 bytes. A key
  file it does not read costs no run, so such files cannot use up the 20:
  `TestOpenRejectsUnknownKeyFiles`, `TestOpenRunsTheKDFForAtMostTwentyKeyFiles`,
  `TestOpenReadsAtMostAThousandKeyFiles`, `TestOpenPassesOverKeyFilesItDoesNotRead`,
  `TestOversizedKeyFileConfigAndFeaturesAreRefusedWithoutAllocating`,
  `TestOpenTriesOnlyKeyFilesNamedLikeAWriterNamesThem`, `TestKeyOfALargeFrameFailsLikeAWrongPassword`.
  These bounds are permanent. A key file at them costs one run of 1 GiB and tens of seconds, and
  20 such files a delay of minutes. They are a lockout too: 20 key files that a reader tries,
  listed before the genuine one, use up the 20 runs, and the right password fails until someone
  with access to the storage removes them (ADR 0047, 0055).
- `key passwd` writes, per parameter, the larger of the key file that opened the repository and the
  defaults: `TestChangePasswordKeepsRaisedKDFParameters`.
- No planted object makes a reader allocate without bound: it reads at most 64 KiB of a lock, 1 MiB
  of a manifest and 64 MiB of an index object, refuses one stored larger before it checks the tag
  and one that decompresses larger once the decoder passes the maximum, and never reads the
  lost-pack marker, only asks whether it exists. A forget by id removes a manifest past its
  maximum, stored or decompressed.
  A writer stores none larger, and a backup or an import refuses a manifest too large before it
  stores a file:
  `TestOversizedSingleObjectsAreRefusedReadingAtMostTheMaximum`, `TestLostPackMarkerIsNeverRead`,
  `TestForgetRemovesAnOversizedManifest`, `TestWriterKeepsLocksAndManifestsUnderTheirMaximum`,
  `TestIndexWriterStaysUnderTheMaximum`, `TestBackupOfAnOversizedManifestFailsBeforeItReadsAFile`,
  `TestImportOfAnOversizedManifestFailsBeforeItStoresAFile`.
- The config is plain JSON (version, id, created_at, chunker), authenticated through
  `config_hash`: `TestConfigHoldsOnlyItsPlaintextFields`, `TestTamperedConfigIsRejected`.

## Guarantees at rest

- Without the password no object name, body, listing or stat reveals file contents, paths, names,
  symlink targets, xattrs, exclude patterns or snapshot metadata, packs and index objects included:
  `TestBackendHoldsNoPlaintext`.
- Object names are keyed: the same files in two repositories share no name in any namespace, and no
  chunk is named by the SHA-256 of its content: `TestSameFilesInTwoRepositoriesShareNoNames`,
  `TestChunksAndTreesAreSealedUnderKeyedNames`.
- The snapshot IDs ark writes carry no timestamp; prefix resolution still works:
  `TestSnapshotIDsCarryNoTimestamp`.
- A wrong password fails with `ErrWrongPassword` after reading only the config and the key files:
  `TestOpenChecksThePassword`, `TestWrongPasswordReadsOnlyConfigAndKeys`.
- Every key file, chunk, tree and snapshot that is flipped in its format byte, nonce, ciphertext or
  tag, truncated, swapped, moved, copied from another namespace or replaced by the same-name object
  of another repository is rejected, a chunk or tree in the place its pack holds it: Open, Restore
  and Verify fail with the namespace's sentinel, Check lists it under errors, no restore returns
  different bytes and no Verify reports OK: `TestTamperedObjectsAreRejected`.
- An index object under the same mutations is skipped, so the chunks or trees it lists count as
  missing: Restore and Verify fail with `ErrMissingChunk` or `ErrMissingTree`, or report the
  chunk missing, Check lists it under errors, and prune deletes nothing while a snapshot references a blob no index lists:
  `TestTamperedObjectsAreRejected`, `TestPruneAbortsWhenTheIndexHidesALiveBlob`.
- The blob table of a pack under the same mutations is refused, also when the pack is stored
  under the name its changed bytes hash to: RebuildIndex names the pack unreadable and takes no
  entry from it, so a rebuilt index never points a name at other bytes. A changed table does not
  open. The table of another pack of the repository opens, since all tables of a namespace are
  sealed under one name, and is refused by the hash of the blobs it carries, which RebuildIndex
  compares with the pack it read: `TestTamperedObjectsAreRejected`,
  `TestPackTableBehindOtherBlobsIsRefusedByItsSum`. A table read from the tail of a pack alone
  lacks that comparison. It leads to no content other than the blob a name stands for: each blob
  it lists that the pack does not also hold at that place fails to open under its name:
  `TestPackTableOfAnotherPackOpensFromATailReadAndNoOtherBlobDoes`.
- A pack that is gone while the index lists it is an error of Check whether or not a snapshot
  references it, as is a pack whose own table disagrees with the index. A backup passes over what
  the index lists in a pack that is gone and stores again what it reads. Once an index load has
  seen the lost data pack or a data index object that does not open, a marker makes every later
  backup read again a file it would take unchanged from its parent with a chunk no stored pack
  holds, and only a prune that finds every referenced chunk in a stored pack removes it. A backup
  whose own load finds the loss reads such a file the walk reaches after that load and fails
  rather than commit one it took unread before it; one whose own load found no loss asks for the
  marker again before it commits and, when it is there, looks up the packs again. Until a load has
  seen it, such a file keeps the parent's references to the lost chunks:
  `TestScenarioCheckCoversEverySnapshot`, `TestCheckReportsAPackThatDisagreesWithTheIndex`,
  `TestBackupStoresAgainWhatALostPackHeld`,
  `TestUnchangedFileIsReadAgainOnceALoadFoundALostPack`, `TestOnlyPruneDropsTheMarker`,
  `TestBackupThatFindsTheLossCommitsNoUnreadFileOfIt`, `TestBackupThatFindsTheLossReadsWhatItCan`,
  `TestBackupAsksForTheMarkerAgainBeforeItCommits`,
  `TestBackupChecksWhatItTookOnceTheMarkerComesAfterItsLoad`.
- A lock under the same mutations is treated as absent, Check lists it under warnings, and only a
  forced unlock deletes it: `TestTamperedObjectsAreRejected`,
  `TestTamperedLockIsIgnoredUntilForced`.
- What a build does not know is refused with `ErrUnsupportedFormat`, never skipped and never
  reported as corrupt: a sealed object under an unknown format byte, a tree entry of an unknown
  file type, and a config, key file, manifest or lock with a JSON key the build does not know
  or whose JSON does not decode.
  Restore, Verify, Check, Export, a Reader and prune stop at such a chunk, tree entry or
  manifest, and no operation starts while such a lock is stored. Only a holder of the key can
  store one of these, the key file header aside, which is plaintext:
  `TestUnknownFormatByteIsRejected`, `TestUnknownFileTypeFailsEveryReader`,
  `TestManifestIsDecodedStrictly`, `TestLockWithAnUnknownKeyStopsTheOperation`,
  `TestOpenRefusesUnknownKeys`, `TestLockThatDoesNotDecodeStopsTheOperation`,
  `TestManifestThatDoesNotDecodeIsUnsupported`.
- What a key file seals is the exception: a `key` whose tag verifies over anything but a master
  key the build uses fails like a wrong password, with the same error, message and exit code, so
  a failed Open tells whoever stored the key file nothing about the password:
  `TestKeyThatSealsNoMasterKeyIsAWrongPassword`, `TestPlantedKeyFileFailsLikeAWrongPassword`.
- A key file with any byte changed, or one from another repository, does not open:
  `TestEveryFlippedKeyFileByteFailsOpen`, `TestKeyFileDoesNotOpenElsewhere`.
- A config that is flipped, truncated, reformatted or replaced by another repository's fails Open
  with `ErrCorruptConfig`, also after ChangePassword, and so does a master key without
  `config_hash`: `TestTamperedConfigIsRejected`, `TestOpenRejectsAMasterKeyWithoutConfigHash`.
- A replayed snapshot manifest restores exactly the bytes its snapshot held, never newer ones;
  after a prune it fails with `ErrMissingTree` on its root tree: `TestReplayedManifestRestoresOnlyItsOwnBytes`.
- An old config put back beside the current key files fails Open with `ErrCorruptConfig`:
  `TestReplayedConfigOpensOnlyWithItsKeyFile`.

## Guarantees in transit

- sftp verifies the server's host key against known_hosts: an unknown host and a changed key are
  rejected: `TestHostKeysRejectsAnUnknownHost`, `TestHostKeysRejectsAChangedKey`,
  `TestHandshakeVerifiesTheServerHostKey`.
- `insecure=1` accepts any host key and logs a warning once: `TestHostKeysInsecureWarnsOnce`.
- A program that pins host keys in `arksftp.Config.HostKeys` connects only to a server that
  presents one of them, whatever `known_hosts` holds, and a private key it passes in
  `arksftp.Config.Identity` is the only credential the server is offered:
  `TestHandshakeVerifiesThePinnedHostKey`, `TestAuthWithAnIdentityFromMemoryOffersNothingElse`.
- Fetching a host key to pin never authenticates: `TestFetchHostKeyNeverAuthenticates`.
- A password never travels in a URI: arkuri rejects `user:pass@` with an error naming
  `ARK_SFTP_PASSWORD`, and no parse error echoes the URI: `TestOpenRejects`, `TestOpenNeverEchoesAPassword`.
- An `s3:` location takes no credential: `arks3.CheckLocation`, which checks `--repo` and a
  profile's `repo` alike, refuses a user or password, and its error doesn't echo the location:
  `TestParseLocation`.
- `s3:https://` checks the store's certificate against the system's roots, and a certificate they
  don't vouch for fails the call before a request is sent: `TestHTTPSRefusesAnUntrustedCertificate`.
- `arks3` never sends an anonymous request: without a key pair from the environment, the AWS
  credentials file, or IAM, opening the repository fails: `TestNewRefusesAnonymousCredentials`.
  When expired credentials find no replacement, the next call fails instead of going out
  unsigned: `TestSignedChainRefusesAnAnonymousRefresh`.
- `ark serve` starts only with a token or with `--insecure-no-auth`: `TestServeRefusals`. With a
  token, no request without it reaches the repository, whatever its method, and a client without it
  can't hold a connection open by announcing a body: `TestRequireToken`,
  `TestRequireTokenCutsABodyThatNeverComes`.
- `rest:https://` checks the server's certificate against the system's roots, and one they don't
  vouch for fails the call before the token or a request is sent:
  `TestUntrustedServerCertificateGetsNoToken`.
- `arkrest` follows no redirect, so none takes the token to another host, and no error of the client
  names the token: `TestClientToken`. The log of `ark serve` holds neither its token nor a wrong one
  it was sent: `TestServeOutput`.
- A `rest:` location takes no credential: a user or password in it is refused with an error that
  doesn't echo the location: `TestParseLocation`.
- Profile hooks don't see `ARK_REST_TOKEN`, like the passwords: `TestHooksDoNotSeeSecrets`.
- No command takes a password as a flag, so it never lands in argv; the inputs are `ARK_PASSWORD`,
  `--password-file` or `ARK_PASSWORD_FILE`, `--password-command` or `ARK_PASSWORD_COMMAND`, a
  profile's `password-file` or `password-env`, and the prompt; `ark key passwd` takes the new one
  from `ARK_NEW_PASSWORD`, `--new-password-file` or its prompt: `TestNoPasswordFlag`.
- The password never appears in the library's or the CLI's logs, debug level included, during
  Init, Open, a failed Open and ChangePassword: `TestPasswordNeverInTheLogs`.

## Accepted risks

ark keeps no freshness anchor, so a writer on the backend can roll the repository back to an older
state. A rollback never restores bytes a snapshot did not hold, but it is not detected.

- Forgotten snapshots come back when their manifests are put back, until a prune has removed their
  data: `TestReplayedManifestRestoresOnlyItsOwnBytes`.
- ChangePassword does not revoke the old password: the old key file, put back, opens the
  repository under it again: `TestReplayedKeyFileOpensUnderTheOldPassword`.
- An old config put back together with its old key file opens: `TestReplayedConfigOpensOnlyWithItsKeyFile`.
- A replayed lock blocks writers until it is stale: `TestReplayedLockIsHonouredUntilItIsStale`.
- The index objects of a pruned backup, put back, list packs that are gone. A load of the index
  lists the packs that are stored and passes over what is listed in any other, so a later backup
  of the same data stores it again and its snapshot restores. The replay is not detected as one:
  Check names the packs it lists as not stored, as a warning once a stored pack holds what they
  listed, until a prune or a rebuild of the index drops the entries:
  `TestReplayedIndexObjectIsPassedOver`.
- Object sizes and counts per namespace show: the size of every pack and index object, and with the
  index sizes the number of chunks and trees. The length of a pack's sealed table gives the number
  of blobs the pack holds, also at rest. A sealed chunk is 41 bytes plus its zstd frame under
  format byte `0x02`, or plus its plain length under `0x03`, and a pack is its sealed chunks plus a
  sealed table, so the stored bytes show, while the boundaries between the blobs of a pack do not
  at rest, they sit in the sealed table. A host that sees the range reads of a restore or a backup
  sees the offset and length of every blob it is asked for, which are those boundaries. The
  chunk lengths come from a gear table keyed by the chunker seed. Attacks on keyed
  content-defined chunking that recover such a table from the lengths of chosen files, and then
  fingerprint files by their chunk lengths, are published; this page cites none and ark has not been
  tested against them. A host that can have files of its choosing backed up and sees the blob
  lengths should be assumed able to try. A stored
  lost-pack marker shows that an index load found a data pack missing or a data index object that
  does not open: `TestListingRevealsCountsAndSizes`.
- The format byte is plaintext. For a single object, a key file's `key` field, and the first blob
  and the table of a pack it shows whether the content compressed, and an object stored raw is its
  exact plain length plus 41 bytes. The format bytes of the other blobs of a pack sit at offsets
  only the sealed table gives: `TestWriterStoresABlobRawWhenZstdIsNotSmaller`.
- The number of packs shows the size of what a backup added: a pack closes once its blobs reach
  16 MiB, so the number of full packs and the size of the run's last, short one give it:
  `TestPackWriterClosesPacksAtTheTargetSize`.
- The argon2id parameters and the config are plaintext: `TestInitWritesOneKeyFile`,
  `TestConfigHoldsOnlyItsPlaintextFields`.
- A key file may ask for up to 1 GiB of argon2id memory, which Open allocates at once. Release builds
  are amd64 and arm64 only. A 32-bit build from source keeps the cap and can run out of memory on a
  forged key file instead of failing with an error: `TestOpenRejectsUnknownKeyFiles`.
- XChaCha20-Poly1305 does not commit to its key, and ark adds no commitment. Whoever can store key
  files can build one whose tag verifies under up to 28 guessed passwords, 560 per Open with the
  20 argon2id runs. Open answers it like a wrong password, so the guesses show only in the time
  Open takes, which is out of scope: microseconds, or a few milliseconds when the planted key
  frame declares a large window, which makes the decoder allocate up to 8 MiB before the 1024-byte
  cap stops the decoding a block past it. A planted key file that seals a usable master key under
  one guess still answers that guess, 20 per Open. Each probe is a run that fails in front of the
  user while the genuine key file is out of reach, and the first key file that opens wins: a
  planted one under the right guess, listed before the genuine one, makes the user write under keys
  the attacker holds. A reader of the storage guesses offline on the genuine key file without any
  of this: `TestPlantedKeyFileFailsLikeAWrongPassword`.
- A planted key file without a password opens only if the user switches to `--insecure-no-password`
  after `ErrNotPasswordProtected`, whose message says to do so only if the user created the
  repository that way or removed its password: `TestNotPasswordProtectedErrorWarnsAboutPlantedKeyFiles`.
- Removing `config/features` lifts every requirement, since a build of version 1 can't tell a
  repository that never had it from one that lost it. Whoever can delete objects can already delete
  the data: `TestOpenAndBackupBesideARemovedFeaturesObject`.
- Lock names carry the millisecond they were created: `TestLockNamesCarryTheirTime`.
- `ARK_PASSWORD` and `ARK_NEW_PASSWORD` are visible to every process of the same user;
  `--password-file` and `--new-password-file` are the safer inputs: `TestNoPasswordFlag`.
- `s3:http://` talks plain HTTP to any host, as the location says, with no extra switch. A
  listener on the path sees the access key ID, the bucket, every key and size, and the sealed
  bodies, and can answer as the store. The secret key itself never crosses the wire, since each
  request is only signed with it, and a session token travels in plain text:
  `TestPlainHTTPSendsTheKeyIDButNeverTheSecret`.
- `rest:http://` sends the token in plain text with every request, and `ark serve` speaks plain HTTP
  unless it has a certificate. A listener on the path sees the token, every object name and size, and
  the sealed bodies, but neither the password nor any content:
  `TestPlainHTTPShowsTheTokenAndNoPlaintext`. `ark serve` warns at the start when it would take a
  token over plain HTTP beyond loopback: `TestServeWarnsAboutATokenOverPlainHTTP`.
- With `HTTP_PROXY` set, every request to a `rest:http://` location goes to that proxy, unless
  `NO_PROXY` names the host. The proxy sees the token and can use it like any other listener. For
  `rest:https://`, the proxy in `HTTPS_PROXY` learns only the host and the port:
  `TestRestTokenBehindAProxy`.
- The token alone is enough to delete the repository. Its holder needs no password to read, replace,
  and delete every object, the config and the key files included, and to put a repository of their own in its
  place: `TestServeTokenAloneDeletesTheRepository`.

## Out of scope

- A compromised client holding the password: it can read, forge and delete everything. ark has
  no append-only mode against it. The same goes for a client that holds only the token of a `rest:`
  repository, which can delete everything: `ark serve` has one token with every right, no users, and
  no quota. Keep a second copy of the repository where no client can write.
- Side channels on the client host: memory, swap, core dumps and timing. Key material is not zeroed
  in memory and core dumps are not disabled.
- A leaked master key: ChangePassword re-seals the same key, a leaked repository needs a new one.
  ark has no key rotation.
- Availability: a writer on the backend can delete objects; Check, Verify and Restore report what is
  missing, nothing prevents it.
- Repositories created with `NoPassword` or `--insecure-no-password`: the master key is stored
  unprotected, so anyone who reads the backend can read and forge them.
- Metadata the storage host keeps on its own, such as modification times: they show when each pack
  and index object was written, and with it when backups ran and how long they took. An S3 store
  also keeps request logs and, with versioning on, the old versions of what ark deleted.
- What an access key may do on the store: ark uses the key it finds and doesn't check its policy.
  A key that may delete can remove the repository; ark sets no object lock.

## Supported versions

From `v1.1.0` on, security fixes go to the newest 1.x release only. Older releases, including every
`v0.x` build and the retracted `v1.0.0` and `v1.0.1`, get none; upgrade to the newest release.

## Reporting a vulnerability

Report it privately through GitHub Private Vulnerability Reporting: the repository's Security tab,
"Report a vulnerability" (https://github.com/alexjoedt/ark/security/advisories/new). Do not open a
public issue. There is no promised response time.

## Dependency scanning

The CI step `Vulnerability check` in `.github/workflows/go.yml` runs govulncheck against every
go.work module (root, arkdocker, arkrest, arks3, cmd/ark, examples) and fails on a finding in reachable
code; `task vuln` runs the same loop locally. gosec runs as part of golangci-lint.
