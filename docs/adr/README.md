# Architecture decision records

An ADR records one architecture, format, API or protocol decision of ark: what was open, what was
chosen, what it costs. The code shows the what; the ADR keeps the why, including the options that
were rejected.

An ADR is written for every decision that settles such a question, in the same commit that
implements it. Files are `NNNN-<slug>.md`, numbered in the order the decisions were taken. The
shape is the MADR short form, see [template.md](template.md): Context, Decision, Consequences, a
status and a date. Tests and files are cited as backticked names, never as links. A decision that
is replaced keeps its file; the new ADR is added and the old status becomes `superseded by NNNN`,
or `partly superseded by NNNN` when the new ADR replaces only a part of it and names that part.

`adr_doc_test.go` in the root module keeps this index and the files in step.

| Number | Title | Status | Date |
|---|---|---|---|
| 0001 | [Kill harness as a Go test with re-exec](0001-kill-harness-as-go-test-with-reexec.md) | accepted | 2026-11-05 |
| 0002 | [Benchmark against restic](0002-benchmark-against-restic.md) | accepted | 2026-11-07 |
| 0003 | [Unchanged-file detection](0003-unchanged-file-detection.md) | accepted | 2026-11-07 |
| 0004 | [v0 line and release tagging](0004-v0-line-and-release-tagging.md) | accepted | 2026-11-07 |
| 0005 | [Sync barrier instead of per-object fsync](0005-sync-barrier-instead-of-per-object-fsync.md) | partly superseded by 0012 | 2026-11-08 |
| 0006 | [Threat model boundaries](0006-threat-model-boundaries.md) | partly superseded by 0016, 0035 | 2026-11-08 |
| 0007 | [Embedding hooks on Open](0007-embedding-hooks-on-open.md) | accepted | 2026-11-08 |
| 0008 | [Path matcher package](0008-path-matcher-package.md) | accepted | 2026-11-11 |
| 0009 | [Exclude patterns on the snapshot](0009-exclude-patterns-on-the-snapshot.md) | accepted | 2026-11-11 |
| 0010 | [Pack object layout and blob binding](0010-pack-object-layout-and-blob-binding.md) | partly superseded by 0033 | 2026-11-11 |
| 0011 | [Pack index format and loading](0011-pack-index-format-and-loading.md) | partly superseded by 0014 | 2026-11-11 |
| 0012 | [Crash and concurrent-writer model for packs](0012-crash-and-writer-model-for-packs.md) | partly superseded by 0014 | 2026-11-11 |
| 0013 | [Prune repacks by a repository-wide unused budget](0013-prune-repacks-by-an-unused-budget.md) | accepted | 2026-11-11 |
| 0014 | [Index records of packs that are not stored are passed over](0014-index-records-of-packs-that-are-not-stored.md) | partly superseded by 0015 | 2026-11-12 |
| 0015 | [A marker makes unchanged backups see a lost data pack](0015-lost-pack-marker-for-unchanged-backups.md) | accepted | 2026-11-13 |
| 0016 | [Drop the web UI](0016-drop-the-web-ui.md) | accepted | 2026-11-14 |
| 0017 | [A counting scan beside the store](0017-counting-scan-beside-the-store.md) | accepted | 2026-11-14 |
| 0018 | [Profile files and the arkprofile package](0018-profile-files-and-the-arkprofile-package.md) | partly superseded by 0030 | 2026-11-15 |
| 0019 | [Find and the arkfind package](0019-find-and-the-arkfind-package.md) | accepted | 2026-11-15 |
| 0020 | [Read session with an io/fs view per snapshot](0020-read-session-with-an-io-fs-view.md) | accepted | 2026-11-15 |
| 0021 | [One series key: source type, source name and host](0021-one-series-key-type-source-host.md) | accepted | 2026-11-16 |
| 0022 | [Snapshot labels](0022-snapshot-labels.md) | partly superseded by 0035 | 2026-11-16 |
| 0023 | [A VitePress docs site with Node only in docs/](0023-vitepress-docs-site.md) | accepted | 2026-11-16 |
| 0024 | [Forget periods count in the local time of the forget run](0024-forget-periods-in-the-local-time-of-the-forget-run.md) | partly superseded by 0027 | 2026-11-17 |
| 0025 | [A typed keep count with a named unlimited value](0025-typed-keep-count-with-unlimited.md) | accepted | 2026-11-17 |
| 0026 | [Forget keeps the oldest snapshot while a rule has count left](0026-forget-keeps-the-oldest-snapshot-while-a-rule-has-count-left.md) | accepted | 2026-11-17 |
| 0027 | [Keep-within takes restic's calendar durations](0027-keep-within-takes-calendar-durations.md) | partly superseded by 0028 | 2026-11-17 |
| 0028 | [Forget keeps future-dated snapshots out of its rules](0028-forget-keeps-future-snapshots-out-of-its-rules.md) | accepted | 2026-11-18 |
| 0029 | [Volume profiles without the Docker SDK](0029-volume-profiles-without-the-docker-sdk.md) | accepted | 2026-11-19 |
| 0030 | [ark profile backup runs the backup a profile names](0030-profile-backup-runs-the-backup-a-profile-names.md) | accepted | 2026-11-20 |
| 0031 | [No pool for chunk buffers](0031-no-pool-for-chunk-buffers.md) | accepted | 2026-11-21 |
| 0032 | [A raw codec and an authenticated format byte](0032-raw-codec-and-authenticated-format-byte.md) | accepted | 2026-11-21 |
| 0033 | [A pack table that opens from the tail of its pack](0033-pack-table-opens-from-a-tail-read.md) | accepted | 2026-11-21 |
| 0034 | [What a build does not know it refuses, per object](0034-unknown-input-is-refused-not-skipped.md) | accepted | 2026-11-21 |
| 0035 | [Version 1 drops the legacy of earlier builds](0035-version-1-drops-the-legacy-of-earlier-builds.md) | accepted | 2026-11-21 |
| 0036 | [Manifest names stay random](0036-manifest-names-stay-random.md) | accepted | 2026-11-21 |
| 0037 | [The tree node is a binary object with one encoding](0037-binary-tree-node.md) | accepted | 2026-11-21 |
| 0038 | [Narrow the chunker, salt and stale lock rules before the freeze](0038-narrow-the-chunker-salt-and-stale-lock-rules.md) | accepted | 2026-11-22 |
| 0039 | [Forget takes the exclusive lock](0039-forget-takes-the-exclusive-lock.md) | accepted | 2026-11-22 |
| 0040 | [One object name check for every backend](0040-one-object-name-check-for-every-backend.md) | accepted | 2026-11-23 |
| 0041 | [Prune removes temporary files through an optional backend interface](0041-prune-removes-temporary-files.md) | accepted | 2026-11-23 |
| 0042 | [A source signals a changed entry with ErrEntryChanged](0042-a-source-signals-a-changed-entry.md) | accepted | 2026-11-24 |
| 0043 | [A docker host is never ssh](0043-a-docker-host-is-never-ssh.md) | accepted | 2026-12-04 |
| 0044 | [A root node stores the root directory](0044-a-root-node-stores-the-root-directory.md) | accepted | 2026-12-06 |
| 0045 | [An object that authenticates and does not decode is unsupported](0045-an-object-that-authenticates-and-does-not-decode-is-unsupported.md) | accepted | 2026-12-06 |
| 0046 | [Manifest and lock strings have a stored form](0046-manifest-and-lock-strings-have-a-stored-form.md) | accepted | 2026-12-06 |
| 0047 | [Open reads every key file and caps the KDF runs](0047-open-reads-every-key-file-and-caps-the-kdf-runs.md) | accepted | 2026-12-06 |
| 0048 | [A feature can be required only to write, and a manifest names its writer](0048-a-feature-can-be-required-only-to-write.md) | accepted | 2026-12-06 |
| 0049 | [The key file version tells the repository of an earlier build apart](0049-the-key-file-version-tells-an-earlier-build-apart.md) | accepted | 2026-12-06 |
| 0050 | [Check reads the packs whole only when asked](0050-check-reads-the-packs-whole-only-when-asked.md) | accepted | 2026-12-06 |
| 0051 | [Every later format version reads version 1](0051-every-later-format-reads-version-one.md) | accepted | 2026-12-07 |
| 0052 | [Every single object has a maximum](0052-every-single-object-has-a-maximum.md) | accepted | 2026-12-07 |
| 0053 | [A backup goes on beside a manifest it refuses](0053-a-backup-goes-on-beside-a-manifest-it-refuses.md) | accepted | 2026-12-07 |
| 0054 | [A reader refuses junk it can name and states what it never checks](0054-a-reader-refuses-junk-it-can-name-and-states-what-it-never-checks.md) | accepted | 2026-12-07 |
| 0055 | [A key that seals no master key fails like a wrong password](0055-a-key-that-seals-no-master-key-fails-like-a-wrong-password.md) | accepted | 2026-12-07 |
| 0056 | [Policy forget passes over a snapshot without its tree](0056-policy-forget-passes-over-a-snapshot-without-its-tree.md) | accepted | 2026-12-07 |
| 0057 | [Every reader takes zstd windows up to 8 MiB](0057-every-reader-takes-zstd-windows-up-to-8-mib.md) | accepted | 2026-12-08 |
| 0058 | [A source reports an unreadable entry in band](0058-a-source-reports-an-unreadable-entry-in-band.md) | accepted | 2026-12-10 |
| 0059 | [A sink reports metadata it could not set](0059-a-sink-reports-metadata-it-could-not-set.md) | accepted | 2026-12-11 |
| 0060 | [arkdocker has option types of its own](0060-arkdocker-has-option-types-of-its-own.md) | accepted | 2026-12-13 |
| 0061 | [A missing object is no missing snapshot](0061-a-missing-object-is-no-missing-snapshot.md) | accepted | 2026-12-13 |
| 0062 | [Close stops the calls in progress](0062-close-stops-the-calls-in-progress.md) | accepted | 2026-12-13 |
| 0063 | [arks3 takes AWS credentials and creates a bucket only on init](0063-arks3-takes-aws-credentials-and-creates-a-bucket-only-on-init.md) | accepted | 2026-12-14 |
| 0064 | [arks3 buffers an object and uploads it with one PUT](0064-arks3-buffers-an-object-and-uploads-it-with-one-put.md) | accepted | 2026-12-14 |
| 0065 | [arkuri opens other schemes through a registry](0065-arkuri-opens-other-schemes-through-a-registry.md) | accepted | 2026-12-14 |
| 0066 | [An s3 location is s3: and an HTTP URL](0066-an-s3-location-is-s3-and-an-http-url.md) | accepted | 2026-12-14 |
| 0067 | [arkrest is a module of its own at v0](0067-arkrest-is-a-module-at-v0.md) | accepted | 2026-12-15 |
| 0068 | [The REST protocol trusts only marked answers](0068-the-rest-protocol-trusts-only-marked-answers.md) | accepted | 2026-12-16 |
| 0069 | [The arkrest client buffers objects and uses the caller's HTTP client](0069-the-arkrest-client-buffers-and-uses-the-callers-http-client.md) | accepted | 2026-12-16 |
| 0070 | [A rest location is rest: and an HTTP URL](0070-a-rest-location-is-rest-and-an-http-url.md) | accepted | 2026-12-17 |
| 0071 | [The arkrest client repeats temporary failures with fixed numbers](0071-the-arkrest-client-repeats-temporary-failures.md) | accepted | 2026-12-17 |
| 0072 | [ark serve serves one local directory behind one token](0072-ark-serve-serves-one-local-directory.md) | accepted | 2026-12-17 |
| 0073 | [arksftp takes its key and its host keys from Config](0073-arksftp-takes-its-key-and-its-host-keys-from-config.md) | accepted | 2026-12-18 |
