# 0066: An s3 location is s3: and an HTTP URL

Status: accepted
Date: 2026-12-14

## Context

The location string is CLI and profile contract and cannot change once released. restic
accepts `s3:https://host/bucket/prefix` and the short form `s3:host/bucket/prefix`. sftp
carries its options as query parameters. minio-go picks path-style or virtual-host-style
bucket addressing on its own (`BucketLookupAuto`), path-style for every endpoint but Amazon,
Google and Aliyun. The user decided on 2026-12-14.

## Decision

- One form: `s3:https://host[:port]/bucket[/prefix]`, and `s3:http://` for plain HTTP to any
  host; the scheme is the explicit choice.
- The prefix may be empty, which puts the repository at the bucket root. One trailing slash is
  tolerated; an empty segment (`//`), `.` and `..` are refused, never cleaned.
- No query parameter: any `?` or `#` is refused. The region comes from `AWS_REGION`, then
  `AWS_DEFAULT_REGION`; when both are empty minio-go asks the bucket.
- No bucket lookup setting; minio-go's automatic choice stands.
- A user, password or other credential in the location is refused.
- `arks3.CheckLocation` parses the form; `arkuri` routes on the scheme name only
  ([0065](0065-arkuri-opens-other-schemes-through-a-registry.md)).

Rejected options:

- Not restic's short form `s3:host/bucket`, so that one spelling names a location and the
  transport is always written.
- Not a URL form `s3://host/bucket?insecure=1` in the style of `sftp://`, because it reads like
  AWS's `s3://bucket/key`, which means something else.
- Not a mandatory prefix, and not `path.Clean` on the prefix as restic does, because a cleaned
  prefix can name another place than the one written.
- Not `?region=`, because the AWS environment already carries the region.
- Not plain HTTP to loopback only behind an extra switch, because `s3:http://` already states
  the choice; the security docs say what the wire then shows.

## Consequences

- A store that needs a region other than its default needs `AWS_REGION` set for the run.
- Adding a query parameter later is an addition: today every `?` is refused.
