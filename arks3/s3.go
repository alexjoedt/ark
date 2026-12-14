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
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/s3utils"

	"github.com/alexjoedt/ark"
)

// Compile-time check that *Backend satisfies ark.Backend.
var _ ark.Backend = (*Backend)(nil)

// errNotImplemented is returned by the object methods until they exist.
var errNotImplemented = errors.New("arks3: not implemented")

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
// IAM. An anonymous result is an error.
func resolveCredentials(ctx context.Context, cfg Config, rt http.RoundTripper) (*credentials.Credentials, error) {
	if cfg.AccessKeyID != "" {
		return credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, cfg.SessionToken), nil
	}
	creds := credentials.NewChainCredentials([]credentials.Provider{
		&credentials.EnvAWS{},
		&credentials.FileAWSCredentials{},
		// The instance metadata endpoint may drop packets off EC2; the timeout
		// keeps the chain from stalling there.
		&credentials.IAM{Client: &http.Client{Transport: rt, Timeout: iamTimeout}},
	})
	v, err := creds.GetWithContext(&credentials.CredContext{Client: &http.Client{Transport: rt}, Context: ctx})
	// The chain drops the errors of its providers, so a context that ended
	// during an IAM request looks like no credentials at all.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("arks3: credentials: %w", ctxErr)
	}
	if err != nil {
		return nil, fmt.Errorf("arks3: credentials: %w", err)
	}
	if v.SignerType == credentials.SignatureAnonymous {
		return nil, errors.New("arks3: no credentials found: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, " +
			"an AWS credentials file or an IAM role; anonymous access is not supported")
	}
	return creds, nil
}

// CreateBucket creates the bucket when it is missing, in the configured
// region, and returns nil when it exists. A key that may not check the bucket
// gets AccessDenied, which counts as found once the key may list the prefix:
// such a key usually may not create a bucket either. ark init calls it; no
// other call creates a bucket.
func (b *Backend) CreateBucket(ctx context.Context) error {
	found, err := b.client.BucketExists(ctx, b.bucket)
	if err != nil && minio.ToErrorResponse(err).Code == minio.AccessDenied {
		// A HEAD answer has no body, so a wrong key gets the same 403 as a
		// restricted one; a listing names the cause.
		err = b.listOne(ctx)
		found = err == nil
	}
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

// listOne lists at most one key under the prefix, which needs the permission
// List needs.
func (b *Backend) listOne(ctx context.Context) error {
	prefix := b.prefix
	if prefix != "" {
		prefix += "/"
	}
	for obj := range b.client.ListObjectsIter(ctx, b.bucket, minio.ListObjectsOptions{Prefix: prefix, MaxKeys: 1}) {
		return obj.Err
	}
	return ctx.Err()
}

// Put is not implemented yet.
func (b *Backend) Put(context.Context, ark.Handle, io.Reader) error { return errNotImplemented }

// Get is not implemented yet.
func (b *Backend) Get(context.Context, ark.Handle) (io.ReadCloser, error) {
	return nil, errNotImplemented
}

// GetRange is not implemented yet.
func (b *Backend) GetRange(context.Context, ark.Handle, int64, int64) ([]byte, error) {
	return nil, errNotImplemented
}

// Exists is not implemented yet.
func (b *Backend) Exists(context.Context, ark.Handle) (bool, error) { return false, errNotImplemented }

// Delete is not implemented yet.
func (b *Backend) Delete(context.Context, ark.Handle) error { return errNotImplemented }

// Sync does nothing: an S3 store makes an object durable before its upload
// returns. It returns an error only for a done ctx.
func (b *Backend) Sync(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("arks3: sync: %w", err)
	}
	return nil
}

// List is not implemented yet.
func (b *Backend) List(context.Context, ark.HandleType, func(ark.BlobInfo) error) error {
	return errNotImplemented
}

// Stat is not implemented yet.
func (b *Backend) Stat(context.Context, ark.Handle) (ark.BlobInfo, error) {
	return ark.BlobInfo{}, errNotImplemented
}

// Close drops the idle connections of the backend. It is safe to call more
// than once; calls after Close open new connections.
func (b *Backend) Close() error {
	b.transport.CloseIdleConnections()
	return nil
}
