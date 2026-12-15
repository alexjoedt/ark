// Package arks3 implements [ark.Backend] over the S3 protocol, with the
// minio-go client.
//
// A store must list an object as soon as its upload returned; an eventually
// consistent store is not supported.
//
// Credentials never live in a location string. [Config] takes a static key
// pair; without one, they come from the AWS environment variables
// (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_SESSION_TOKEN), then the AWS
// shared credentials file (AWS_SHARED_CREDENTIALS_FILE, AWS_PROFILE), then IAM
// (EC2 instance role, ECS task role, web identity). Anonymous access is
// refused. Failed requests are retried by minio-go itself.
package arks3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/s3utils"

	"github.com/alexjoedt/ark"
)

// Compile-time check that *Backend satisfies ark.Backend.
var _ ark.Backend = (*Backend)(nil)

// Config describes how to reach a bucket. Zero values fall back to the
// documented defaults.
type Config struct {
	// Endpoint is the host and optional port of the S3 service, such as
	// s3.amazonaws.com or 127.0.0.1:9000, without a scheme.
	Endpoint string
	// Bucket is the name of the bucket that holds the repository.
	Bucket string
	// Prefix is the key prefix of the repository inside the bucket, slash
	// separated segments without a leading or trailing slash. Empty puts the
	// repository at the bucket root. A segment ark.CheckName refuses is
	// refused.
	Prefix string
	// Region is the bucket's region. Empty lets the client ask the store.
	Region string
	// Insecure talks plain HTTP instead of HTTPS.
	Insecure bool
	// AccessKeyID and SecretAccessKey are a static key pair, with an
	// optional SessionToken. When both are empty, credentials come from the
	// chain described in the package doc.
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// Backend implements ark.Backend backed by an S3 bucket. All methods are safe
// for concurrent use.
type Backend struct {
	client    *minio.Client
	transport *http.Transport
	bucket    string
	prefix    string
	region    string
	// bucketFound records that the bucket answered once, see missing.
	bucketFound atomic.Bool
}

// New returns a Backend for the bucket cfg names. It resolves the credentials
// and sends no request to the store, so a missing bucket shows up at the first
// call; [Backend.CreateBucket] creates it.
func New(ctx context.Context, cfg Config) (*Backend, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("arks3: %w", err)
	}
	if err := checkConfig(cfg); err != nil {
		return nil, err
	}
	transport, err := minio.DefaultTransport(!cfg.Insecure)
	if err != nil {
		return nil, fmt.Errorf("arks3: transport: %w", err)
	}
	creds, err := resolveCredentials(ctx, cfg, transport)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}
	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:        creds,
		Secure:       !cfg.Insecure,
		Region:       cfg.Region,
		Transport:    transport,
		BucketLookup: minio.BucketLookupAuto,
	})
	if err != nil {
		transport.CloseIdleConnections()
		return nil, fmt.Errorf("arks3: endpoint %q: %w", cfg.Endpoint, err)
	}
	return &Backend{
		client:    client,
		transport: transport,
		bucket:    cfg.Bucket,
		prefix:    cfg.Prefix,
		region:    cfg.Region,
	}, nil
}

// checkConfig refuses a Config New cannot use, naming the field.
func checkConfig(cfg Config) error {
	if cfg.Endpoint == "" {
		return errors.New("arks3: Endpoint is empty")
	}
	if cfg.Bucket == "" {
		return errors.New("arks3: Bucket is empty")
	}
	if err := s3utils.CheckValidBucketName(cfg.Bucket); err != nil {
		return fmt.Errorf("arks3: Bucket: %w", err)
	}
	if err := checkPrefix(cfg.Prefix); err != nil {
		return fmt.Errorf("arks3: Prefix: %w", err)
	}
	if cfg.AccessKeyID == "" && (cfg.SecretAccessKey != "" || cfg.SessionToken != "") {
		return errors.New("arks3: AccessKeyID is empty while SecretAccessKey or SessionToken is set")
	}
	if cfg.AccessKeyID != "" && cfg.SecretAccessKey == "" {
		return errors.New("arks3: SecretAccessKey is empty while AccessKeyID is set")
	}
	return nil
}

// checkPrefix refuses a non-empty prefix checkSegments refuses.
func checkPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	return checkSegments(prefix)
}

// checkSegments refuses a key path with a segment ark.CheckName refuses: an
// empty one from a leading, trailing or double slash, ".", ".." or any other
// name with a leading dot, or one with a backslash.
func checkSegments(prefix string) error {
	for seg := range strings.SplitSeq(prefix, "/") {
		if err := ark.CheckName(seg); err != nil {
			return fmt.Errorf("segment: %w", err)
		}
	}
	return nil
}

// iamTimeout bounds each request of the IAM credential provider.
const iamTimeout = 5 * time.Second

// resolveCredentials returns the static key pair of cfg, or else the first
// non-anonymous result of the AWS environment, the shared credentials file and
// IAM. An anonymous result is an error, at open and at every later refresh.
func resolveCredentials(ctx context.Context, cfg Config, rt http.RoundTripper) (*credentials.Credentials, error) {
	if cfg.AccessKeyID != "" {
		return credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, cfg.SessionToken), nil
	}
	chain := &credentials.Chain{Providers: []credentials.Provider{
		&credentials.EnvAWS{},
		&credentials.FileAWSCredentials{},
		// The instance metadata endpoint may drop packets off EC2; the timeout
		// keeps the chain from stalling there.
		&credentials.IAM{Client: &http.Client{Transport: rt, Timeout: iamTimeout}},
	}}
	creds := credentials.New(&signedChain{Chain: chain, pause: refreshPause})
	_, err := creds.GetWithContext(&credentials.CredContext{Client: &http.Client{Transport: rt}, Context: ctx})
	// The chain drops the errors of its providers, so a context that ended
	// during an IAM request looks like no credentials at all.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("arks3: credentials: %w", ctxErr)
	}
	if err != nil {
		return nil, err
	}
	return creds, nil
}

var errNoCredentials = errors.New("arks3: no credentials found: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, " +
	"an AWS credentials file or an IAM role; anonymous access is not supported")

// refreshAttempts is how often a refresh asks the chain before it fails, and
// refreshPause the wait between two of them.
const (
	refreshAttempts = 3
	refreshPause    = 500 * time.Millisecond
)

var errRefresh = fmt.Errorf(
	"arks3: credentials refresh failed: no provider gave credentials in %d tries", refreshAttempts)

// signedChain refuses the anonymous value the minio-go chain falls back to
// when every provider fails. minio-go refreshes expired credentials through
// it and would otherwise send the following requests unsigned.
type signedChain struct {
	*credentials.Chain
	pause time.Duration
	// found records that the chain gave credentials once, so a later
	// anonymous value is a failed refresh. minio-go calls the chain under its
	// own lock.
	found bool
}

func (c *signedChain) RetrieveWithCredContext(cc *credentials.CredContext) (credentials.Value, error) {
	return c.retrieve(func() (credentials.Value, error) { return c.Chain.RetrieveWithCredContext(cc) })
}

func (c *signedChain) Retrieve() (credentials.Value, error) {
	return c.retrieve(c.Chain.Retrieve)
}

// retrieve asks the chain once at open and up to refreshAttempts times at a
// refresh: the chain drops the errors of its providers, so one failed
// metadata or STS request looks anonymous, and minio-go does not retry the
// request that needed the credentials.
func (c *signedChain) retrieve(get func() (credentials.Value, error)) (credentials.Value, error) {
	attempts := 1
	if c.found {
		attempts = refreshAttempts
	}
	for i := range attempts {
		if i > 0 {
			time.Sleep(c.pause)
		}
		v, err := get()
		if err != nil {
			return v, err
		}
		if v.SignerType != credentials.SignatureAnonymous {
			c.found = true
			return v, nil
		}
	}
	if c.found {
		return credentials.Value{}, errRefresh
	}
	return credentials.Value{}, errNoCredentials
}

// CreateBucket creates the bucket when it is missing, in the configured
// region, and returns nil when it exists. A key that may not check the bucket
// gets AccessDenied, which counts as found once the key may list the prefix:
// such a key usually may not create a bucket either. ark init calls it; no
// other call creates a bucket.
func (b *Backend) CreateBucket(ctx context.Context) error {
	found, err := b.bucketExists(ctx)
	if err != nil {
		return fmt.Errorf("arks3: check bucket %q: %w", b.bucket, err)
	}
	if found {
		return nil
	}
	err = b.client.MakeBucket(ctx, b.bucket, minio.MakeBucketOptions{Region: b.region})
	if err == nil {
		return nil
	}
	// Another creator may have won the race since the check.
	switch minio.ToErrorResponse(err).Code {
	case minio.BucketAlreadyOwnedByYou:
		return nil
	case minio.BucketAlreadyExists:
		// MinIO answers its owner so too; on AWS the bucket is another
		// account's, and the listing fails.
		if b.listOne(ctx) == nil {
			return nil
		}
	}
	return fmt.Errorf("arks3: create bucket %q: %w", b.bucket, err)
}

// bucketExists reports whether the bucket exists. AccessDenied counts as found
// once the key may list the prefix.
func (b *Backend) bucketExists(ctx context.Context) (bool, error) {
	found, err := b.client.BucketExists(ctx, b.bucket)
	if err != nil && minio.ToErrorResponse(err).Code == minio.AccessDenied {
		// A HEAD answer has no body, so a wrong key gets the same 403 as a
		// restricted one; a listing names the cause.
		err = b.listOne(ctx)
		found = err == nil
	}
	return found, err
}

// listOne lists at most one key under the prefix, which needs the permission
// List needs.
func (b *Backend) listOne(ctx context.Context) error {
	_, err := b.anyKey(ctx)
	return err
}

// anyKey reports whether a listing of at most one key under the prefix finds
// one.
func (b *Backend) anyKey(ctx context.Context) (bool, error) {
	prefix := b.prefix
	if prefix != "" {
		prefix += "/"
	}
	for obj := range b.client.ListObjectsIter(ctx, b.bucket, minio.ListObjectsOptions{Prefix: prefix, MaxKeys: 1}) {
		return obj.Err == nil, obj.Err
	}
	return false, ctx.Err()
}

// Empty reports whether the bucket holds no key under the prefix. [ark.Init]
// writes into a location that holds unrelated objects; a caller that must not
// do so asks Empty first. A missing bucket is an error, not empty.
func (b *Backend) Empty(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("arks3: %w", err)
	}
	found, err := b.anyKey(ctx)
	if err != nil {
		return false, b.wrap(ctx, "list", b.prefix, err)
	}
	return !found, nil
}

// key returns the object key of h, or an error wrapping ark.ErrInvalidName.
func (b *Backend) key(h ark.Handle) (string, error) {
	if err := ark.CheckName(h.Name); err != nil {
		return "", fmt.Errorf("arks3: %w", err)
	}
	return b.namespace(h.Type) + h.Name, nil
}

// namespace returns the key prefix of the objects of type t, ending in a
// slash.
func (b *Backend) namespace(t ark.HandleType) string {
	if b.prefix == "" {
		return t.String() + "/"
	}
	return b.prefix + "/" + t.String() + "/"
}

// wrap names the operation, key and bucket in err and makes it match a ctx
// that ended during the call, which minio-go does not always report.
func (b *Backend) wrap(ctx context.Context, op, key string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		err = fmt.Errorf("%w: %w", ctxErr, err)
	}
	return fmt.Errorf("arks3: %s %s in bucket %q: %w", op, key, b.bucket, err)
}

// missing reports whether err says the key does not exist, as an error for
// [Backend.wrap] or nil when it does not. A HEAD answer has no body, so a
// store without an error code header answers a missing bucket with the same
// 404 as a missing key; the bucket is checked the first time.
func (b *Backend) missing(ctx context.Context, op, key string, err error) error {
	resp := minio.ToErrorResponse(err)
	if resp.Code != minio.NoSuchKey && (resp.StatusCode != http.StatusNotFound || resp.Code == minio.NoSuchBucket) {
		return b.wrap(ctx, op, key, err)
	}
	if !b.bucketFound.Load() {
		found, bErr := b.bucketExists(ctx)
		switch {
		case bErr != nil:
			return b.wrap(ctx, op, key, bErr)
		case !found:
			return b.wrap(ctx, op, key, minio.ErrorResponse{
				StatusCode: http.StatusNotFound,
				Code:       minio.NoSuchBucket,
				Message:    "The specified bucket does not exist",
				BucketName: b.bucket,
			})
		}
		b.bucketFound.Store(true)
	}
	return fmt.Errorf("arks3: %s %s: %w", op, key, ark.ErrObjectNotFound)
}

// Put reads r to its end and stores it with one PUT that carries the length
// and Content-MD5, so the store commits the whole object or nothing. The
// object is held in memory while it uploads.
func (b *Backend) Put(ctx context.Context, h ark.Handle, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("arks3: put: %w", err)
	}
	key, err := b.key(h)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("arks3: put %s: read source: %w", key, err)
	}
	_, err = b.client.PutObject(ctx, b.bucket, key, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{
		SendContentMd5:   true,
		DisableMultipart: true,
		ContentType:      "application/octet-stream",
	})
	if err != nil {
		return b.wrap(ctx, "put", key, err)
	}
	return nil
}

// Get returns the body of the object under h. The request is sent before Get
// returns, so a missing object fails here and not at the first read.
func (b *Backend) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("arks3: get: %w", err)
	}
	key, err := b.key(h)
	if err != nil {
		return nil, err
	}
	rc, _, _, err := minio.Core{Client: b.client}.GetObject(ctx, b.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, b.missing(ctx, "get", key, err)
	}
	return rc, nil
}

// GetRange reads length bytes at offset with one ranged GET. A store answers
// a start past the end with 416 and an end past it with a short 206; both are
// [io.ErrUnexpectedEOF].
func (b *Backend) GetRange(ctx context.Context, h ark.Handle, offset, length int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("arks3: get range: %w", err)
	}
	key, err := b.key(h)
	if err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("arks3: get range %s: invalid range offset %d length %d", key, offset, length)
	}
	if length == 0 || offset > math.MaxInt64-length {
		// No GET can ask for these; the size settles them.
		info, err := b.Stat(ctx, h)
		if err != nil {
			return nil, err
		}
		if offset > info.Size || length > info.Size-offset {
			return nil, fmt.Errorf("arks3: get range %s: offset %d length %d past size %d: %w",
				key, offset, length, info.Size, io.ErrUnexpectedEOF)
		}
		return []byte{}, nil
	}
	opts := minio.GetObjectOptions{}
	if err := opts.SetRange(offset, offset+length-1); err != nil {
		return nil, fmt.Errorf("arks3: get range %s: %w", key, err)
	}
	rc, info, _, err := minio.Core{Client: b.client}.GetObject(ctx, b.bucket, key, opts)
	if err != nil {
		if minio.ToErrorResponse(err).StatusCode == http.StatusRequestedRangeNotSatisfiable {
			return nil, fmt.Errorf("arks3: get range %s: offset %d past the end: %w", key, offset, io.ErrUnexpectedEOF)
		}
		return nil, b.missing(ctx, "get range", key, err)
	}
	defer rc.Close()
	switch {
	case info.Size < length:
		return nil, fmt.Errorf("arks3: get range %s: offset %d length %d: store sent %d bytes: %w",
			key, offset, length, info.Size, io.ErrUnexpectedEOF)
	case info.Size > length:
		return nil, fmt.Errorf("arks3: get range %s: store sent %d bytes for a range of %d", key, info.Size, length)
	}
	buf := make([]byte, length)
	if n, err := io.ReadFull(rc, buf); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			// The store promised length bytes, so a short body is a cut
			// connection, not a range past the end.
			err = fmt.Errorf("body ended after %d of %d bytes", n, length)
		}
		return nil, b.wrap(ctx, "get range", key, err)
	}
	return buf, nil
}

// Exists reports whether an object is stored under h.
func (b *Backend) Exists(ctx context.Context, h ark.Handle) (bool, error) {
	_, err := b.Stat(ctx, h)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, ark.ErrObjectNotFound):
		return false, nil
	default:
		return false, err
	}
}

// Delete removes the object under h. S3 answers a missing key with success.
func (b *Backend) Delete(ctx context.Context, h ark.Handle) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("arks3: delete: %w", err)
	}
	key, err := b.key(h)
	if err != nil {
		return err
	}
	if err := b.client.RemoveObject(ctx, b.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return b.wrap(ctx, "delete", key, err)
	}
	return nil
}

// Sync does nothing: an S3 store makes an object durable before its upload
// returns. It returns an error only for a done ctx.
func (b *Backend) Sync(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("arks3: sync: %w", err)
	}
	return nil
}

// List calls fn for each key directly under the namespace of t, passing over
// a name ark.CheckName refuses.
func (b *Backend) List(ctx context.Context, t ark.HandleType, fn func(ark.BlobInfo) error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("arks3: list: %w", err)
	}
	ns := b.namespace(t)
	for obj := range b.client.ListObjectsIter(ctx, b.bucket, minio.ListObjectsOptions{Prefix: ns}) {
		if obj.Err != nil {
			return b.wrap(ctx, "list", ns, obj.Err)
		}
		name := strings.TrimPrefix(obj.Key, ns)
		if ark.CheckName(name) != nil {
			continue
		}
		if err := fn(ark.BlobInfo{Name: name, Size: obj.Size}); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("arks3: list %s: %w", ns, err)
	}
	return nil
}

// Stat returns the name and size of the object under h.
func (b *Backend) Stat(ctx context.Context, h ark.Handle) (ark.BlobInfo, error) {
	if err := ctx.Err(); err != nil {
		return ark.BlobInfo{}, fmt.Errorf("arks3: stat: %w", err)
	}
	key, err := b.key(h)
	if err != nil {
		return ark.BlobInfo{}, err
	}
	info, err := b.client.StatObject(ctx, b.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return ark.BlobInfo{}, b.missing(ctx, "stat", key, err)
	}
	return ark.BlobInfo{Name: h.Name, Size: info.Size}, nil
}

// Close drops the idle connections of the backend. It is safe to call more
// than once; calls after Close open new connections.
func (b *Backend) Close() error {
	b.transport.CloseIdleConnections()
	return nil
}
