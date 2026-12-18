# Backends

A backend is where a repository lives. It stores opaque, encrypted objects and knows nothing about
snapshots or files. This page shows the backends that come with ark and how to write one for
storage that ark doesn't cover, such as the API of a NAS.

## Built-in backends

Create a backend and hand it to `ark.Init` and `ark.Open`:

```go
// arklocal.New opens an existing directory; create a new one first
if err := os.MkdirAll("/srv/ark", 0o700); err != nil {
	return err
}
b, err := arklocal.New("/srv/ark")

b, err := arksftp.New(ctx, arksftp.Config{Host: "nas", User: "backup", Path: "/srv/ark"})

b, err := arks3.New(ctx, arks3.Config{Endpoint: "s3.example.com", Bucket: "backups", Prefix: "ark"})

b, err := arkrest.New(arkrest.Config{BaseURL: "https://backup.example.com/web1", Token: token})

b := arkmem.New()
```

| Package | Stores objects in | Notes |
|---|---|---|
| `arklocal` | an existing local directory | writes through a temporary file and a rename, so no reader sees a partial object |
| `arksftp` | a directory over SFTP | checks the host key against `known_hosts` by default, or against keys you pin; see [SFTP credentials from your own store](#sftp-credentials-from-your-own-store) |
| `arks3` | a bucket over the S3 protocol | its own module, `github.com/alexjoedt/ark/arks3`; see [S3](#s3) |
| `arkrest` | any other backend, served over HTTP by `ark serve` or a program of yours | its own module, `github.com/alexjoedt/ark/arkrest`; see [REST](#rest) |
| `arkmem` | memory | for tests; its objects are gone on `Close` |

## Open a backend from a string

`arkuri.Open` picks the backend from a location string, the same strings the CLI accepts for
`--repo`:

```go
b, err := arkuri.Open(ctx, "sftp://backup@nas/srv/ark") // or "/srv/ark", "local:///srv/ark"
```

- In an `sftp://` URI, user and port are optional, and the path after the host is absolute on the
  server.
- Options that aren't secret are query parameters: `known_hosts`, `identity`, and `insecure`.
- The scp form `sftp:host:/path` is rejected.

`arkuri` sits in the core module and doesn't know `arks3` and `arkrest`. Register their schemes
once, before the first `arkuri.Open`, and `s3:` and `rest:` locations open as they do in the CLI:

```go
arkuri.Register("s3", arkuri.Scheme{Check: arks3.CheckLocation, Open: arks3.Open})
arkuri.Register("rest", arkuri.Scheme{Check: arkrest.CheckLocation, Open: arkrest.Open})

b, err := arkuri.Open(ctx, "s3:https://s3.example.com/backups/ark")
```

[Locations](../cli/index.md#locations) lists the forms.

## SFTP authentication

`arksftp` reads `~/.ssh/config`, so a `Host` alias works. It tries these in order:

1. the keys of a running ssh-agent
2. the `IdentityFile`, or without one the default keys in `~/.ssh`
3. the password in `ARK_SFTP_PASSWORD`

`ARK_SFTP_KEY_PASSPHRASE` unlocks an encrypted key file. The password and the passphrase never go
into `arksftp.Config` or a URI.

## SFTP credentials from your own store

A program that keeps its SSH credentials in a database or a secrets manager passes them in
`arksftp.Config`, so it writes no key file and no `known_hosts`, and it connects the same way
under every account and in every container:

```go
cfg, err := arkuri.SFTPConfig("sftp://backup@nas:2222/srv/ark") // or fill in Host, User and Path
if err != nil {
	return err
}
cfg.Identity = privateKeyPEM                        // []byte, the content of a key file
cfg.HostKeys = []string{"ssh-ed25519 AAAAC3Nza..."} // the host keys you trust
cfg.IgnoreSSHConfig = true
b, err := arksftp.New(ctx, cfg)
```

| Field | Takes | Replaces |
|---|---|---|
| `arksftp.Config.Identity` | the private key, PEM-encoded like a key file and not encrypted | the ssh-agent, the `IdentityFile`, the default keys in `~/.ssh`, and `ARK_SFTP_PASSWORD` |
| `arksftp.Config.HostKeys` | the server's host keys, each as `ssh-ed25519 AAAA...` | `known_hosts` |
| `arksftp.Config.IgnoreSSHConfig` | `true` | `~/.ssh/config` and `/etc/ssh/ssh_config` |

Each field replaces its sources and never falls back to them:

- With `Identity` set, the server is offered that key and nothing else. An encrypted key is an
  error: decrypt it first, `ARK_SFTP_KEY_PASSPHRASE` unlocks a key file only.
- With `HostKeys` set, the server must present one of them. The host name plays no role, so the
  keys stay valid when the server moves to another name or address. A host certificate isn't
  accepted.
- `Identity` together with `IdentityFile` is an error, and so is `HostKeys` together with
  `KnownHostsFile` or `InsecureIgnoreHostKey`.
- The three fields are independent. `IgnoreSSHConfig` isn't implied by the other two: without it,
  a `Host` stanza still supplies `HostName`, `Port`, and `User`.

`arkuri.SFTPConfig` turns an `sftp://` location into the `arksftp.Config` that `arkuri.Open`
connects with, and refuses what `arkuri.Open` refuses. Store the location next to the secrets and
add them to the result.

### Pin a host key

`arksftp.FetchHostKey` connects, completes the key exchange, and returns the host key the server
presents in the form `HostKeys` takes. It never authenticates and reads only `Host`, `Port`,
`Timeout`, and `IgnoreSSHConfig`:

```go
hostKey, err := arksftp.FetchHostKey(ctx, arksftp.Config{Host: "nas", Port: 2222, IgnoreSSHConfig: true})
if err != nil {
	return err
}
fingerprint, err := arksftp.Fingerprint(hostKey) // "SHA256:..." as ssh-keygen -l prints it
```

The key is only as trustworthy as the network it came over. Show the fingerprint to a person and
store the key once they confirmed it against what the server's operator publishes. When the server
has several host keys, `arksftp.FetchHostKey` returns the Ed25519 key, without one the ECDSA key, then
the RSA key.

## SFTP durability

`arksftp` needs the `fsync@openssh.com` extension to flush files and directories on the server.
OpenSSH has it. A server without it has no durability barrier: `Sync` returns nil, and a power loss
on the server can drop objects that `Put` returned. `arksftp.New` logs a warning once when the
extension is missing.

## SFTP directory modes

`arksftp` creates every directory of the repository with mode `0700`, so other users on the server
cannot list or read the key files. Files keep the mode the server's umask gives them. A repository
created by an earlier version has directories under the server's default mode, usually `0755`.
Restrict it once on the server:

```sh
chmod -R go-rwx /srv/ark
```

A server that refuses to set the mode makes `arksftp` log a warning once and keep the default.

The mode is owner-only, also for a repository shared through a group: under a base directory with
mode `2770`, new directories still get `0700`, so other members of the group cannot open them. The
`chmod` line above drops group access too.

## SFTP on a link that stops answering

Every `arksftp` call returns when its context ends, also when the server no longer answers. The
request it waited on stays behind until the server answers it or the connection closes, so a
cancelled `Delete` may still remove its object and a cancelled `Put` may leave a temporary
`.ark-tmp-` object, which no listing shows and the next prune removes.

The backend pings the server every 15 seconds. It closes the connection after three intervals in
a row with a ping unanswered and nothing else arriving from the server. A ping that fails because
the connection is gone closes it at once. Every call fails from then on with an error that says
the connection is lost and why; `errors.Is(err, arksftp.ErrConnectionLost)` recognises it. A call
that fails in the moment the connection breaks, before the backend gives it up, can carry the plain
transport error instead. A cancelled context, a missing object and a refused name never match.
`Close` then returns no error. `arksftp` does not reconnect: call `arksftp.New` again.

`(*arksftp.Backend).Lost()` returns a channel that is closed once the backend gave its connection
up, also while no call runs, and stays open after a plain `Close`. A program that keeps a backend
open for weeks, or serves it through `arkrest.Handler` (its wire protocol is the
[REST protocol](../rest-protocol.md)) and so never sees the error of a call,
waits on it and opens a new backend:

```go
select {
case <-b.Lost():
    b, err = arksftp.New(ctx, cfg)
case <-ctx.Done():
}
```

[Replace a lost SFTP backend](#replace-a-lost-sftp-backend) shows the whole loop for a served one.

## S3

`arks3` stores a repository in a bucket of any store that speaks the S3 protocol, through the
minio-go client. It lives in its own module, so the core module doesn't pull in the S3 client:

```bash
go get github.com/alexjoedt/ark/arks3
```

`arks3.New` takes an `arks3.Config`:

| Field | Meaning |
|---|---|
| `Endpoint` | host and optional port of the store, without a scheme, such as `s3.example.com` or `127.0.0.1:9000` |
| `Bucket` | the bucket that holds the repository |
| `Prefix` | the key prefix of the repository inside the bucket, such as `ark` or `hosts/web1`; empty puts it at the bucket root |
| `Region` | the region of the bucket; empty lets the client ask the store |
| `Insecure` | plain HTTP instead of HTTPS |
| `AccessKeyID`, `SecretAccessKey`, `SessionToken` | a static key pair; empty takes the credential chain below |

The repository's objects sit under `<prefix>/<namespace>/<name>`, such as `ark/keys/<name>`.
A prefix segment that is empty, starts with a dot, or holds a `\` is refused.

`arks3.New` resolves the credentials and sends no request, so a missing bucket shows up at the first
call. `CreateBucket` on the returned `*arks3.Backend` creates it, in `Region` or else `us-east-1`,
and does nothing when it exists. `ark init` calls it; no other call creates a bucket.

`Put` reads the whole object into memory and uploads it with one request that carries its length
and checksum. The store commits all of it or nothing, so `arks3` leaves no partial object and
doesn't implement `ark.Leftovers`. Failed requests are retried by minio-go.

### S3 credentials

Credentials never go into a location. With no static key pair in `arks3.Config`, `arks3` takes the
first of these that holds one:

1. the environment: `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, with an optional
   `AWS_SESSION_TOKEN`
2. the AWS shared credentials file, `~/.aws/credentials` or `AWS_SHARED_CREDENTIALS_FILE`, under the
   profile `AWS_PROFILE` or `default`
3. IAM: an EC2 instance role, an ECS task role, or a web identity token

Anonymous access is refused: without credentials, `arks3.New` and `arks3.Open` fail.

### S3 region and bucket lookup

`arks3.Open` takes the region from `AWS_REGION`, then `AWS_DEFAULT_REGION`. With neither set, the
client asks the store for the bucket's region. A region set to the wrong value fails every request
on a store that checks it, such as AWS S3.

The client addresses the bucket in the host name, `backups.s3.amazonaws.com`, for AWS S3, Google
Cloud Storage, and Aliyun OSS, and in the path, `s3.example.com/backups`, for every other host and
for a bucket name with a dot over HTTPS. There's no setting to change this.

### S3 consistency

The lock protocol of ark relies on the store listing an object as soon as its upload returned. A
store that shows a new object in a listing only later, an eventually consistent store, isn't
supported: two processes can then both take an exclusive lock. AWS S3 and the tested stores below
list a new object at once.

### Tested S3 stores

CI runs the backend conformance suite and the CLI tests against these stores on every push:

| Store | Version |
|---|---|
| Silo (`pgsty/silo`) | `RELEASE.2026-12-07T07-00-00Z` |
| RustFS (`rustfs/rustfs`) | `1.0.7` |

Other stores that speak the S3 protocol, AWS S3 included, aren't tested. A store that lists a new
object at once and answers ranged reads as S3 does works the same way.

These are out of scope for `arks3`:

- Other cloud APIs: Google Cloud Storage, Azure Blob Storage, and Backblaze B2 are reached through
  their S3 endpoint, where they have one, not through their own API.
- Object lock, append-only mode, versioning, storage classes, and Glacier restore: `arks3` sets no
  option for any of them. A bucket that has versioning on keeps the old versions of what ark
  deletes, and they cost space until a lifecycle rule removes them.
- A local cache of the index and the trees to save requests.
- Eventually consistent stores, see [S3 consistency](#s3-consistency).

## REST

`arkrest` puts HTTP between a program that backs up and the storage. It holds both ends:
`arkrest.New` returns a backend that sends every call to a server, and `arkrest.Handler` is that
server, an `http.Handler` over any backend. Hosts then reach the repository without the SSH key or
the S3 key pair of the storage. It lives in its own module, at v0, and needs nothing beyond ark and
the standard library:

```bash
go get github.com/alexjoedt/ark/arkrest
```

For a local directory, [`ark serve`](../cli/commands.md#serve) is a ready server. For SFTP, S3, or
a backend of your own, for several repositories, or for authentication of your own, mount the
handler in a program as shown below. The complete program, with the server and the client, is
[`examples/restproxy`](https://github.com/alexjoedt/ark/tree/main/examples/restproxy). What goes
over the wire is in the [REST protocol](../rest-protocol.md).

### The client

```go
b, err := arkrest.New(arkrest.Config{BaseURL: "https://backup.example.com/web1", Token: token})
if err != nil {
	return err
}
repo, err := ark.Open(ctx, b, pw)
```

| Field | Meaning |
|---|---|
| `BaseURL` | the URL the handler is mounted at, without the `/v1` of its routes |
| `Token` | goes with every request as a bearer token; empty sends none |
| `Client` | an `*http.Client` of yours, for a client certificate, a private CA, or a proxy; nil takes one of the backend's own |

- `arkrest.New` sends no request, so a wrong URL or token shows up at the first call.
- `arkrest.Open` takes a `rest:` location instead and the token from `ARK_REST_TOKEN`.
- An answer 401 or 403 gives an error that wraps `arkrest.ErrRefused`. It wraps `fs.ErrPermission`
  too when the handler itself refuses the operation, which no handler does today.
- An answer that isn't from a handler, such as the 404 of a proxy, is an error too and never counts
  as a missing object.
- The client follows no redirect, so a redirect never takes the token to another host.
- Without a `Client` of yours, the proxy variables of the environment apply. The proxy in
  `HTTP_PROXY` sees the token of every request to an `http://` URL. An `https://` URL goes through
  the proxy as an encrypted tunnel.
- A broken connection, a 429, and a 5xx except 501 are repeated, up to ten times with about
  75 seconds of waiting, so a server can restart during a backup. Until the server has answered
  once, the client gives up after about 8 seconds.
- `Put` holds the object in memory until the server has stored it.

### Mount the handler

The handler serves one repository and does no authentication. Whoever reaches it can read, replace,
and delete every object, so put your own check in front of it. This server mounts one handler per
repository, each below its own path and behind its own token, so that a host reaches its own
repository and no other:

```go
// requireToken passes on only what carries the token. Any check does in its
// place, such as a client certificate or a session: the handler has none.
func requireToken(token string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(sent))
		if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			// net/http reads a short body before it answers, so a stranger
			// could hold the connection with one that never comes.
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Second))
			http.Error(w, "missing or wrong token", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// mount serves repo below /name/ to whoever has the token.
func mount(mux *http.ServeMux, name, token string, repo http.Handler) {
	mux.Handle("/"+name+"/", requireToken(token, http.StripPrefix("/"+name, repo)))
}
```

With a backend that has no connection to lose, `repo` is the handler itself:

```go
web1 := arkrest.Handler(b, arkrest.WithLogger(slog.Default()))
mount(mux, "web1", token, web1)
```

- Refuse to start with an empty token.
- Strip the prefix without a trailing slash, as above. The handler's routes start at `/v1`.
- Keep one handler per backend for all requests. It remembers a failed `Sync`, so that a client
  that lost the answer and asks again doesn't get a success.
- Pass a logger. The client never sees the error text of the served backend, only the log has it.
- Set `ReadHeaderTimeout` on the `http.Server`, but no `ReadTimeout` and no `WriteTimeout`: a pack
  on a slow line takes minutes, and a `Sync` is silent until it's done.
- Set `IdleTimeout` as well, to more than 90 seconds, such as 2 minutes. Without it, anyone can hold
  connections open for good, even after a 401. The client drops its own idle ones after 90 seconds.
- The handler doesn't close the backend. Close it after `Shutdown` of the server has returned.

### Replace a lost SFTP backend

`arksftp` doesn't reconnect, so a server that runs for weeks has to open a new backend when one is
lost. `Lost` tells when. This type is the `repo` that the server above mounts. It swaps the handler
together with the backend:

```go
// connection is a backend that tells when it gave its connection up, such as
// *arksftp.Backend.
type connection interface {
	ark.Backend
	Lost() <-chan struct{}
}

// repository serves one repository and opens its backend again after a loss.
type repository struct {
	open func(ctx context.Context) (connection, error)
	// handler serves the current backend, nil while there is none.
	handler atomic.Pointer[http.Handler]
}

// ServeHTTP answers 503 while there is no backend. The client takes that for a
// temporary failure and sends the request again.
func (r *repository) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	h := r.handler.Load()
	if h == nil {
		http.Error(w, "the storage is not reachable", http.StatusServiceUnavailable)
		return
	}
	(*h).ServeHTTP(w, req)
}

// run keeps a backend open until ctx is done.
func (r *repository) run(ctx context.Context) {
	for ctx.Err() == nil {
		b, err := r.open(ctx)
		if err != nil {
			slog.Error("open the storage", "error", err)
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
			}
			continue
		}
		// One handler per backend and not one per request: it remembers a
		// failed Sync for a client that lost the answer and asks again.
		h := arkrest.Handler(b, arkrest.WithLogger(slog.Default()))
		r.handler.Store(&h)
		select {
		case <-b.Lost():
			slog.Warn("the connection to the storage is lost, opening a new one")
		case <-ctx.Done():
		}
		r.handler.Store(nil)
		if err := b.Close(); err != nil {
			slog.Warn("close the storage", "error", err)
		}
	}
}
```

After the SFTP server went away, up to 15 seconds can pass until a ping finds out and `Lost`
closes. Requests fail with 500 until then, and the client repeats them as it does after a 503.
When the server only stopped answering, `Lost` closes after about a minute, and until then a
request waits for its answer.

## Write your own backend

Anything that can store, read, list, and delete named blobs can hold a repository. Implement
`ark.Backend`, which has nine methods:

```go
type Backend interface {
	Put(ctx context.Context, h Handle, r io.Reader) error
	Get(ctx context.Context, h Handle) (io.ReadCloser, error)
	GetRange(ctx context.Context, h Handle, offset, length int64) ([]byte, error)
	Exists(ctx context.Context, h Handle) (bool, error)
	Delete(ctx context.Context, h Handle) error
	Sync(ctx context.Context) error
	List(ctx context.Context, t HandleType, fn func(BlobInfo) error) error
	Stat(ctx context.Context, h Handle) (BlobInfo, error)
	Close() error
}
```

An `ark.Handle` names one object by its type and its name. The example below keeps each object
under the key `<namespace>/<name>`, the layout an object store uses:

```go
// key maps a handle to its key. The namespace comes from Type.String() and not
// from a switch on the constants, so a handle type that a later version of ark
// adds needs no change here. ark.CheckName refuses a name that is no object
// name, such as one with a "/" that would reach into another key.
func key(h ark.Handle) (string, error) {
	ns := h.Type.String()
	if ns == ark.UnknownNamespace {
		return "", fmt.Errorf("kv: unknown handle type %d", h.Type)
	}
	if err := ark.CheckName(h.Name); err != nil {
		return "", fmt.Errorf("kv: %s: %w", ns, err)
	}
	return ns + "/" + h.Name, nil
}

// Put replaces the object in one step: a reader sees the old object or the
// new one, never a part of it.
func (b *kvBackend) Put(ctx context.Context, h ark.Handle, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	k, err := key(h)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("kv: read %s: %w", k, err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[k] = data
	return nil
}

// GetRange returns exactly length bytes from offset. A range that ends past
// the object is an error wrapping [io.ErrUnexpectedEOF], never a short result.
func (b *kvBackend) GetRange(ctx context.Context, h ark.Handle, offset, length int64) ([]byte, error) {
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("kv: invalid range %d+%d of %s", offset, length, h.Name)
	}
	data, err := b.load(ctx, h)
	if err != nil {
		return nil, err
	}
	if offset > int64(len(data)) || length > int64(len(data))-offset {
		return nil, fmt.Errorf("kv: range %d+%d of %s (%d bytes): %w",
			offset, length, h.Name, len(data), io.ErrUnexpectedEOF)
	}
	return bytes.Clone(data[offset : offset+length]), nil
}
```

The complete backend, with all nine methods and a program that uses it, is
[`examples/custombackend`](https://github.com/alexjoedt/ark/tree/main/examples/custombackend).

### The contract

The core relies on these rules. The documentation of
[`ark.Backend`](https://pkg.go.dev/github.com/alexjoedt/ark#Backend) states them in full.

| Method | Rule |
|---|---|
| all | safe for concurrent use |
| all with a handle | refuse a name that `ark.CheckName` refuses (empty, starting with `.`, or holding `/` or `\`) with an error that wraps `ark.ErrInvalidName` |
| all with a context | return an error that wraps `ctx.Err()` when called with a done context |
| `Put` | atomic: a reader never sees a partial object; an existing object is replaced; `r` isn't read after `Put` returns |
| `Get`, `Stat` | a missing object returns an error that wraps `ark.ErrObjectNotFound` |
| `GetRange` | returns exactly `length` bytes without reading the bytes before `offset`; a range past the end wraps `io.ErrUnexpectedEOF`; a missing object wraps `ark.ErrObjectNotFound`; a negative offset or length is an error |
| `Delete` | removing a missing object isn't an error |
| `Sync` | when it returns, a power loss can't undo any `Put` or `Delete` that returned before the call |
| `List` | calls `fn` once per object of the type and never with a name `ark.CheckName` refuses, such as a temporary file or a `.DS_Store`; stops and returns the error when `fn` returns one |

Three more points:

- **Namespaces.** Map `Handle.Type` to a directory or key prefix by its `String()` value. Don't
  switch on the constants, because later versions may add types. An unknown type has the namespace
  `ark.UnknownNamespace`; a backend may reject it.
- **Sharding.** A backend that stores objects as files shards `ark.DataPackFile` and
  `ark.TreePackFile` one level deep by the first two characters of the name, and nothing else.
- **Concurrency.** One call has at most `ark.WithConcurrency` + 2 operations in flight, with
  `ark.WithConcurrency` twice the CPU count by default. The stage that moves data takes
  `ark.WithConcurrency` of them: the chunk stores of a backup or import, which also upload the
  packs and write the index, or the pack reads of a restore, export or `Reader`. One more is the
  walk and the index loads beside it, and one the lock refresh. Calls that run at the same time
  add up, and so do reads of one `Reader` from several goroutines. A remote backend can size its
  connection pool from that number.

`Put` doesn't have to make the object durable. `Sync` does that. A store that makes every write
durable on its own returns nil from `Sync` without doing anything.

### Leftover files

A backend that writes each object to a temporary file and renames it into place can leave that
file behind when a write is cut off. Implement the optional `ark.Leftovers` interface to have ark
clean up after it:

```go
type Leftovers interface {
	RemoveTemp(ctx context.Context) error
	ListAside(ctx context.Context, fn func(path string) error) error
}
```

- `RemoveTemp` deletes every temporary file, whose name starts with `.ark-tmp-`, in every
  namespace and shard directory except `locks`. `Prune` calls it while it holds the exclusive
  lock, so no `Put` is in flight outside `locks`, where other processes still write their locks;
  a dry run doesn't call it. Log and keep a file you may not remove, so another user's leftover in
  a shared repository doesn't fail every prune.
- `ListAside` calls `fn` with the path of every aside file, relative to the repository root, such
  as `keys/.ark-old-<name>`. A `Put` that can't rename over an object renames the old one aside
  first, so a failed write can leave it behind holding the only copy of the object. `Check`
  reports each one; nothing removes or restores them.

`arklocal` and `arksftp` implement it, and `arksftp` also removes the empty `.ark-tmp-`
directories a cut-off directory creation leaves. `ark.Instrument` passes both calls through, and
does nothing for a backend without them. A backend
that writes in one step, such as `arks3`, leaves nothing behind and doesn't implement it.

### Test it

`arktest.RunBackendTests` runs the suite that the built-in backends pass. Give it a function that
returns an empty backend:

```go
func TestConformance(t *testing.T) {
	arktest.RunBackendTests(t, func(*testing.T) ark.Backend {
		return newKVBackend()
	})
}
```

Every subtest checks one clause of the contract, so a failure names the rule that broke.

### Measure it

`ark.Instrument` wraps any backend and counts calls, errors, durations, and bytes per method. See
[Progress and logging](observing.md#backend-statistics).

## Next steps

- [Sources and sinks](sources-and-sinks.md) covers the other two extension points.
- [Repository format](../format.md) describes the objects a backend stores.
