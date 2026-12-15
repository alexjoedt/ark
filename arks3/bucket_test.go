package arks3_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/alexjoedt/ark/arks3"
)

// EnvTestURI names a store for the tests that need one, in the form
// s3:http://host:port/bucket/prefix, with credentials in the AWS variables.
// Unset, those tests skip.
const EnvTestURI = "ARK_S3_TEST_URI"

func TestCreateBucketOnStore(t *testing.T) {
	location := os.Getenv(EnvTestURI)
	if location == "" {
		t.Skip(EnvTestURI + " not set")
	}
	u, err := url.Parse(strings.TrimPrefix(location, "s3:"))
	if err != nil {
		t.Fatal(err)
	}
	var raw [6]byte
	_, _ = rand.Read(raw[:])
	bucket := "ark-test-" + hex.EncodeToString(raw[:])

	admin, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewEnvAWS(), Secure: u.Scheme == "https"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.RemoveBucket(context.Background(), bucket); err != nil {
			t.Errorf("remove bucket %s: %v", bucket, err)
		}
	})

	be, err := arks3.Open(t.Context(), "s3:"+u.Scheme+"://"+u.Host+"/"+bucket+"/repo")
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	b := be.(*arks3.Backend)
	for range 2 {
		if err := b.CreateBucket(t.Context()); err != nil {
			t.Fatal(err)
		}
		found, err := admin.BucketExists(t.Context(), bucket)
		if err != nil || !found {
			t.Fatalf("bucket %s after CreateBucket: found %v, %v", bucket, found, err)
		}
	}
}
