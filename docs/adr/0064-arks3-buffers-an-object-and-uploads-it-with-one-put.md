# 0064: arks3 buffers an object and uploads it with one PUT

Status: accepted
Date: 2026-12-14

## Context

`ark.Backend.Put` takes an `io.Reader` without a length, and a Put that fails or is cut off must
leave the old object or none. minio-go's `PutObject` with an unknown size streams a multipart
upload in 16 MiB parts; an aborted multipart upload can leave parts that are invisible in a
listing and still cost storage. Packs are 16 to 20 MiB, index objects at most 64 MiB, and the
caller assembles a pack in memory before its Put. restic knows the length of every object and
sends one PUT with `Content-MD5`. The user decided on 2026-12-14.

## Decision

- `(*arks3.Backend).Put` reads the reader to its end into memory, then sends one PUT with the
  length and `Content-MD5`, multipart off. The store commits the whole object or nothing.
- A source that fails stops the Put before any request is sent.
- `arks3` sets no size cap of its own; the root package bounds every object it writes.
- `ark.Backend` stays as it is.

Rejected options:

- Not an optional sized-Put interface in the root package for now, because it is an exported
  addition every backend author sees, for a second copy of at most a few objects of tens of MiB.
  It can follow as an addition.
- Not multipart streaming with an abort on every failure path, because a crash still leaves
  parts behind, which needs a bucket lifecycle rule on the operator's side.
- No pooled buffer before a profile shows the allocation matters.

## Consequences

- A Put holds a second copy of the object in memory while it uploads: with four pack uploads and
  one index write at once, about 150 MiB at the worst.
- A single PUT is limited to 5 GiB by S3, far above any object ark writes.
- `arks3/conformance_test.go` cuts a Put off mid-upload through a proxy and checks that the old
  object stays and no other object is listed.
