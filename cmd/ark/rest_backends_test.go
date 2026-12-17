package main

import (
	"crypto/rand"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"

	ark "github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkrest"
	"github.com/alexjoedt/ark/arktest"
	"github.com/alexjoedt/ark/arkuri"
)

// restOver runs the backend suite for the arkrest client against a handler
// that serves the repository at open(t). The tests live here: arkrest
// requires only ark, and this module requires arksftp and arks3.
func restOver(t *testing.T, open func(t *testing.T) string) {
	arktest.RunBackendTests(t, func(t *testing.T) ark.Backend {
		served, err := arkuri.Open(t.Context(), open(t))
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(arkrest.Handler(served))
		client, err := arkrest.New(arkrest.Config{BaseURL: srv.URL + "/"})
		if err != nil {
			t.Fatal(err)
		}
		// The client closes first, the server next, the backend last, and the
		// removal of its objects after that.
		t.Cleanup(func() { _ = served.Close() })
		t.Cleanup(srv.Close)
		t.Cleanup(func() { _ = client.Close() })
		return client
	})
}

// TestRestOverSFTP runs the arkrest client against its handler over arksftp
// on the server ARK_SFTP_TEST_URI names.
func TestRestOverSFTP(t *testing.T) {
	restOver(t, func(t *testing.T) string { return sftpTestRepo(t, "rest-") })
}

// TestRestOverS3 runs the arkrest client against its handler over arks3 on
// the store ARK_S3_TEST_URI names.
func TestRestOverS3(t *testing.T) {
	location, client := s3Store(t)
	u, err := url.Parse(strings.TrimPrefix(location, "s3:"))
	if err != nil {
		t.Fatal(err)
	}
	bucket, _, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	if found, err := client.BucketExists(t.Context(), bucket); err != nil {
		t.Fatal(err)
	} else if !found {
		if err := client.MakeBucket(t.Context(), bucket, minio.MakeBucketOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	restOver(t, func(t *testing.T) string {
		repo := location + "/rest-" + rand.Text()
		t.Cleanup(func() { deleteRepoAt(t, repo) })
		return repo
	})
}
