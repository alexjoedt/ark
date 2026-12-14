package arks3_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arks3"
	"github.com/alexjoedt/ark/arktest"
)

// storeLocation returns the location EnvTestURI names, without a trailing
// slash, or skips the test.
func storeLocation(t *testing.T) string {
	t.Helper()
	location := os.Getenv(EnvTestURI)
	if location == "" {
		t.Skip(EnvTestURI + " not set")
	}
	return strings.TrimSuffix(location, "/")
}

// randomName returns a name no earlier run used.
func randomName() string {
	var raw [6]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// openFresh opens location with a fresh prefix below it, creates the bucket
// when missing and removes what the test left under the prefix. It returns the
// backend and its location.
func openFresh(t *testing.T, location string) (*arks3.Backend, string) {
	t.Helper()
	location += "/" + randomName()
	be, err := arks3.Open(t.Context(), location)
	if err != nil {
		t.Fatal(err)
	}
	b := be.(*arks3.Backend)
	if err := b.CreateBucket(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeAll(t, location) })
	return b, location
}

// admin returns a plain client for the store of location, with its bucket and
// the key prefix of location ending in a slash.
func admin(t *testing.T, location string) (client *minio.Client, bucket, prefix string) {
	t.Helper()
	u, err := url.Parse(strings.TrimPrefix(location, "s3:"))
	if err != nil {
		t.Fatal(err)
	}
	client, err = minio.New(u.Host, &minio.Options{Creds: credentials.NewEnvAWS(), Secure: u.Scheme == "https"})
	if err != nil {
		t.Fatal(err)
	}
	bucket, prefix, _ = strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	return client, bucket, prefix + "/"
}

// removeAll deletes every key under the prefix of location.
func removeAll(t *testing.T, location string) {
	client, bucket, prefix := admin(t, location)
	ctx := context.Background()
	for obj := range client.ListObjectsIter(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			t.Errorf("list %s: %v", prefix, obj.Err)
			return
		}
		if err := client.RemoveObject(ctx, bucket, obj.Key, minio.RemoveObjectOptions{}); err != nil {
			t.Errorf("remove %s: %v", obj.Key, err)
		}
	}
}

func TestConformance(t *testing.T) {
	location := storeLocation(t)
	arktest.RunBackendTests(t, func(t *testing.T) ark.Backend {
		b, _ := openFresh(t, location)
		return b
	})
}

func TestEmpty(t *testing.T) {
	b, _ := openFresh(t, storeLocation(t))
	ctx := t.Context()
	if empty, err := b.Empty(ctx); err != nil || !empty {
		t.Fatalf("Empty on a fresh prefix = %v, %v, want true, nil", empty, err)
	}
	h := ark.Handle{Type: ark.ConfigFile, Name: "config"}
	if err := b.Put(ctx, h, strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if empty, err := b.Empty(ctx); err != nil || empty {
		t.Fatalf("Empty after a Put = %v, %v, want false, nil", empty, err)
	}
}

// TestListSeesAPutAtOnce checks the assumption of the lock protocol: a List
// issued right after a Put returns the new name.
func TestListSeesAPutAtOnce(t *testing.T) {
	b, _ := openFresh(t, storeLocation(t))
	ctx := t.Context()
	for i := range 100 {
		name := fmt.Sprintf("lock-%03d", i)
		if err := b.Put(ctx, ark.Handle{Type: ark.LockFile, Name: name}, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
		found := false
		if err := b.List(ctx, ark.LockFile, func(info ark.BlobInfo) error {
			found = found || info.Name == name
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Fatalf("run %d: List right after the Put of %s misses it", i, name)
		}
	}
}

func TestListPassesOverForeignKeys(t *testing.T) {
	b, location := openFresh(t, storeLocation(t))
	ctx := t.Context()
	h := ark.Handle{Type: ark.SnapshotFile, Name: "kept"}
	if err := b.Put(ctx, h, strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	client, bucket, prefix := admin(t, location)
	ns := prefix + "snapshots/"
	for _, key := range []string{ns + ".hidden", ns + "dir/nested", ns + `back\slash`} {
		if _, err := client.PutObject(
			ctx,
			bucket,
			key,
			strings.NewReader("y"),
			1,
			minio.PutObjectOptions{},
		); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	if err := b.List(ctx, ark.SnapshotFile, func(info ark.BlobInfo) error {
		names = append(names, info.Name)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != "kept" {
		t.Errorf("List = %q, want only kept", names)
	}
}

func TestMissingBucketIsNoMissingObject(t *testing.T) {
	location := storeLocation(t)
	u, err := url.Parse(strings.TrimPrefix(location, "s3:"))
	if err != nil {
		t.Fatal(err)
	}
	bucket := "ark-missing-" + randomName()
	be, err := arks3.Open(t.Context(), "s3:"+u.Scheme+"://"+u.Host+"/"+bucket+"/repo")
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	b := be.(*arks3.Backend)
	ctx := t.Context()
	h := ark.Handle{Type: ark.KeyFile, Name: "k"}
	check := func(method string, err error) {
		t.Helper()
		if err == nil || errors.Is(err, ark.ErrObjectNotFound) || !strings.Contains(err.Error(), bucket) {
			t.Errorf("%s on a missing bucket = %v, want an error naming %s", method, err, bucket)
		}
	}
	_, err = b.Get(ctx, h)
	check("Get", err)
	_, err = b.GetRange(ctx, h, 0, 1)
	check("GetRange", err)
	_, err = b.GetRange(ctx, h, 0, 0)
	check("GetRange of zero length", err)
	_, err = b.Stat(ctx, h)
	check("Stat", err)
	_, err = b.Exists(ctx, h)
	check("Exists", err)
	check("Delete", b.Delete(ctx, h))
	check("Put", b.Put(ctx, h, strings.NewReader("x")))
	check("List", b.List(ctx, ark.KeyFile, func(ark.BlobInfo) error { return nil }))
	_, err = b.Empty(ctx)
	check("Empty", err)
}

// TestPutCutOffMidUpload ends the context while the store receives the body,
// through a proxy that cancels after the first MiB it forwards.
func TestPutCutOffMidUpload(t *testing.T) {
	location := storeLocation(t)
	u, err := url.Parse(strings.TrimPrefix(location, "s3:"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var once sync.Once
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: u.Scheme, Host: u.Host})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.ContentLength > 1<<20 {
			r.Body = &cancelAfter{ReadCloser: r.Body, n: 1 << 20, cancel: func() { once.Do(cancel) }}
		}
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()

	direct, fresh := openFresh(t, location)
	h := ark.Handle{Type: ark.DataPackFile, Name: "pack"}
	old := []byte("the old object")
	if err := direct.Put(t.Context(), h, bytes.NewReader(old)); err != nil {
		t.Fatal(err)
	}
	_, bucket, prefix := admin(t, fresh)
	be, err := arks3.Open(t.Context(), "s3:"+srv.URL+"/"+bucket+"/"+prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()

	err = be.Put(ctx, h, bytes.NewReader(bytes.Repeat([]byte("n"), 16<<20)))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Put cut off mid-upload = %v, want context.Canceled", err)
	}
	rc, err := direct.Get(t.Context(), h)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, old) {
		t.Errorf("after a cut-off Put, Get = %d bytes, want the old object", len(got))
	}
	var names []string
	if err := direct.List(t.Context(), ark.DataPackFile, func(info ark.BlobInfo) error {
		names = append(names, info.Name)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 {
		t.Errorf("List after a cut-off Put = %q, want only pack", names)
	}
}

// cancelAfter calls cancel once n bytes have been read through it.
type cancelAfter struct {
	io.ReadCloser
	n      int64
	cancel func()
}

func (c *cancelAfter) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n -= int64(n)
	if c.n <= 0 {
		c.cancel()
	}
	return n, err
}
