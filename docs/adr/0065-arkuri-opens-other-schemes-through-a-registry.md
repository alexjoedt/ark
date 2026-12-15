# 0065: arkuri opens other schemes through a registry

Status: accepted
Date: 2026-12-14

## Context

`--repo`, `ARK_REPOSITORY` and a profile's `repo` all pass through `arkuri`, which sits in the
root module and imports `arklocal` and `arksftp`. `arks3` lives in a module of its own so that
minio-go stays out of the root `go.mod`; `arkuri` cannot import it. `arkprofile` validates
`repo` through `arkuri.Check`, so a scheme that only `cmd/ark` knew would fail in a profile. The
exported API is frozen since v1.1.0: additions only. The user decided on 2026-12-14.

## Decision

- `arkuri.Register(name string, s arkuri.Scheme)` with
  `type Scheme struct { Check func(location string) error; Open func(ctx context.Context, location string) (ark.Backend, error) }`.
  A struct of funcs, so a field can be added later.
- A location that starts with a registered name and a colon goes whole to that scheme: `Check`
  and `Open` route to its funcs, an error from its `Check` matches `arkuri.ErrInvalidLocation`,
  and `LocalPath` is false for it. Any other text before the first colon keeps the refusal of
  the scp form; an unregistered scheme reports an unsupported scheme and lists the known forms.
- `Register` panics on an empty name, a nil func, a second registration of a name and on the
  built-in `local` or `sftp`, as `database/sql.Register` does.
- `arks3` does not import `arkuri`. It exports `CheckLocation` and `Open`, and the program
  registers them in one line, `cmd/ark` in `main`.

Rejected options:

- Not an `arkuri.Option`, because `Check`, `arkprofile.Decode` and `Profile.Open` would each need
  it passed through: four additions instead of one.
- Not native parsing of `s3:` in `arkuri` with only the opener registered, because the form
  belongs to the backend that reads it.
- Not an interface, because an interface can never grow a method without breaking implementers.
- Not an error from `Register`, because every misuse is a programming error found at start.
- Not `arks3.Register()` or registration in an `init`, because that links `arklocal`, `arksftp`
  and ssh into every program that uses `arks3` alone, and hides the registration from the reader.

## Consequences

- The registry is global to the process: a test that registers a scheme does so once per test
  binary.
- A program that never registers `s3` refuses `s3:` locations with an unsupported-scheme error.
- A registered scheme's `Check` must not echo the location in its error, which may carry a secret.
