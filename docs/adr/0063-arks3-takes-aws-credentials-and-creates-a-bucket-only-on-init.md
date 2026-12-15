# 0063: arks3 takes AWS credentials and creates a bucket only on init

Status: accepted
Date: 2026-12-14

## Context

`arks3` is the S3 backend in a module of its own, built on minio-go as restic's is, so the cloud
SDK stays out of the root module. `arks3.New` and its `Config` are exported API from the first
tag. Four questions were open: what `Config` holds, where credentials come from, who creates a
missing bucket and who retries a failed request. restic builds a chain of static keys, the AWS and
MinIO environment, the AWS and MinIO client files and IAM, creates a missing bucket on every
open with create and wraps minio-go's ten retries in a retry loop of its own. The root package
retries no backend error. The user decided on 2026-12-14.

## Decision

- `Config{Endpoint, Bucket, Prefix, Region, Insecure, AccessKeyID, SecretAccessKey,
  SessionToken}`, flat as `arksftp.Config`, with no minio-go type in the exported API.
- A static key pair from `Config` when set; otherwise the first of the AWS environment variables,
  the AWS shared credentials file (`AWS_SHARED_CREDENTIALS_FILE`, `AWS_PROFILE`) and IAM (EC2
  instance role, ECS task role, web identity). An anonymous result is an error.
- `New` sends no request to the store: it does not check the bucket and never creates it.
  `ark init` creates a missing bucket through `(*arks3.Backend).CreateBucket(ctx)`, which it finds
  by a type assertion as it finds `Empty`. `AccessDenied` on the existence check counts as found when
  a listing of one key under the prefix succeeds, so a wrong key is reported. Any other command
  reports a missing bucket from its first request.
- Retries are minio-go's own; the context reaches every call. No retry wrapper, in `arks3` or in
  the root package.
- minio-go's default transport, no connection pool knob.

Rejected options:

- Not a minio-go `*credentials.Credentials` field in `Config`, because the module's API would then
  move with minio-go's.
- Not the MinIO environment variables, the mc client file, STS assume role or anonymous access,
  because each is a way to reach a store that the AWS chain covers already or a surface nobody
  asked for; a credential provider field can follow as an addition.
- Not a bucket created by `New` or by any command but init, because a typo in a location must not
  create a bucket, and region and policy of a bucket are the operator's.
- Not a package func that creates the bucket before the open, because init holds a backend
  anyway and a method needs no second set of arguments.
- Not a retry wrapper around any backend now, because no fault-injection run or report has shown a
  backup that failed for lack of one.

## Consequences

- A library caller with keys in hand sets the three key fields; everyone else configures the
  store the way the AWS CLI is configured.
- A restricted key that may not check the bucket still opens a repository in it.
- `minio.MaxRetry` is a package variable, so the retry count is the same for every backend in a
  process.
- `testdata/api/arks3.txt` pins `Config`, `New`, `Open`, `CheckLocation` and `CreateBucket`.
