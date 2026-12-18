# 0073: arksftp takes its key and its host keys from Config

Status: accepted
Date: 2026-12-18

## Context

`arksftp` found its credentials where OpenSSH keeps them: the ssh-agent, `IdentityFile`, the
default keys and `known_hosts` under `~/.ssh`, and the ssh_config files. `Config` held no secret;
its doc and the package doc said so. That fits the `ark` command, which runs as a person or a
service account with a home directory.

It does not fit a program that embeds `arksftp` and keeps its SSH credentials in a store of its
own, a database or a secrets manager. Such a program had to write the private key and a
`known_hosts` file to disk before every connect, and what it connected with still depended on
the account it ran as: a key in `~/.ssh`, an agent socket in the environment or a stanza in
`~/.ssh/config` changed the outcome without the program asking for any of it. It also had no way
to learn a server's host key before the first connect, to show it to a person for confirmation.
`arks3.Config` carries `SecretAccessKey` since
[0063](0063-arks3-takes-aws-credentials-and-creates-a-bucket-only-on-init.md), so a secret in a
backend's `Config` is not new to the library. The exported API is frozen since v1.1.0: additions only.

## Decision

- `Config.Identity []byte` is the private key itself, PEM-encoded in the formats `IdentityFile`
  reads. When set it is the only credential offered: no ssh-agent, no default key, no
  `IdentityFile` of ssh_config, no `ARK_SFTP_PASSWORD`. An encrypted key is an error that says to
  decrypt it first; `ARK_SFTP_KEY_PASSPHRASE` is not read for it.
- `Config.HostKeys []string` pins the host keys the server may present, each a public key in
  authorized_keys form. When set, the server has to present one of them, no `known_hosts` file
  is read, the host name plays no role and a host certificate is refused. The client asks for the
  algorithms of the pinned keys, so a server with several host keys presents a pinned one.
- `Config.IgnoreSSHConfig bool` leaves `~/.ssh/config` and `/etc/ssh/ssh_config` unread. It is a
  switch of its own, implied by neither field above.
- Setting the file form and the memory form of one credential is an error before any connection:
  `Identity` with `IdentityFile`, and `HostKeys` with `KnownHostsFile` or `InsecureIgnoreHostKey`.
- `FetchHostKey(ctx context.Context, cfg Config) (string, error)` connects, completes the key exchange
  and returns the key the server presents, in the form `HostKeys` takes. It ends the handshake
  before authentication, asks for plain keys only, Ed25519 first, and honours the context,
  `Config.Timeout` and `IgnoreSSHConfig` as `New` does.
- `Fingerprint(hostKey string) (string, error)` renders such a key as `SHA256:...`, the form
  `ssh-keygen -l` and the errors of the package print.
- `arkuri.SFTPConfig(location string) (arksftp.Config, error)` exports the step from an `sftp://`
  location to the `Config` that `arkuri.Open` connects with, with the same refusals.
- The zero value of every new field keeps the behaviour of before. The package doc and the
  `Config` doc now say that `Identity` is the one secret `Config` can hold. A URI still carries
  no secret.

Rejected options:

- Not an `ssh.Signer`, an `ssh.PublicKey` or an `ssh.HostKeyCallback` in `Config`, because the
  exported API would then follow `golang.org/x/crypto` and not the Go compatibility rules alone.
  Bytes and strings are also what a store holds.
- Not the in-memory key as one more link of the chain, because a server would then be offered
  keys the caller never chose, and a login could succeed through a key the program does not know
  it has. The same holds for a `known_hosts` file beside pinned keys.
- Not a precedence between the file form and the memory form, because whichever one loses is a
  credential the caller set and believes to be in use.
- Not a passphrase field or `ARK_SFTP_KEY_PASSPHRASE` for an encrypted in-memory key, because a
  caller that holds the key in memory holds its passphrase too and can decrypt it, and an
  environment variable would be a second, ambient place for a secret it keeps elsewhere.
- Not `known_hosts` lines in `HostKeys`, because their host patterns, hashed names and markers
  would have to be matched against a name that an embedder may change; a line with a host name
  before the key is refused instead of read without it.
- Not host certificates with pinned keys, because a certificate is trusted through its authority
  and a validity period, which a list of keys cannot express. `KnownHostsFile` with an
  `@cert-authority` line still covers them.
- Not `IgnoreSSHConfig` implied by `Identity` or `HostKeys`, because a caller may want its own
  key together with the `HostName` and `Port` of a stanza.
- Not an in-memory password and no helper that generates a key, because neither is needed to
  connect with a stored key; both can be added later without breaking this.
- Not a query parameter for any of it, because a location is logged and shown, and
  [0070](0070-a-rest-location-is-rest-and-an-http-url.md) keeps secrets out of it.

## Consequences

- A program can connect with nothing on disk and nothing from its environment: the key, the host
  keys and the address all come from `Config`, pinned by
  `TestNewConnectsWithCredentialsFromMemoryAlone` and
  `TestAuthWithAnIdentityFromMemoryOffersNothingElse`.
- `Config` can now hold a secret. A program that logs or prints a `Config` with `Identity` set
  prints the key; nothing in `arksftp` does, and its errors name the field, never its bytes
  (`TestAuthReportsAnUnusableIdentityFromMemory`).
- A pinned key vouches for itself, not for a name. A server that is rebuilt with a new host key
  is refused until the caller pins the new key (`TestHandshakeVerifiesThePinnedHostKey`), and a
  server that shows only a certificate is refused (`TestPinnedHostKeysTakeNoHostCertificate`).
- `FetchHostKey` gives trust on first use and nothing better: the key is as trustworthy as the
  network it came over. It sends no credential (`TestFetchHostKeyNeverAuthenticates`), so calling it
  before a person confirmed anything exposes nothing.
- An empty `Identity` or `HostKeys` means not set and falls back to the ambient sources, as the
  zero value must. A caller that reads them from a store checks that the store returned
  something.
- The user name still defaults to the current OS user and the port to 22; an embedder sets both,
  or takes them from the location through `arkuri.SFTPConfig`.
