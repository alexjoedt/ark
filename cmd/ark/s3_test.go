package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/alexjoedt/ark/arkuri"
)

// envS3TestURI is the store the arks3 conformance run uses, in the form
// s3:http://host:port/bucket, with credentials in the AWS variables; the
// s3 tests skip without it.
const envS3TestURI = "ARK_S3_TEST_URI"

// s3Store returns the location of envS3TestURI without a trailing slash and
// a client on the same store, or skips the test.
func s3Store(t *testing.T) (string, *minio.Client) {
	t.Helper()
	location := strings.TrimSuffix(os.Getenv(envS3TestURI), "/")
	if location == "" {
		t.Skipf("%s is not set", envS3TestURI)
	}
	u, err := url.Parse(strings.TrimPrefix(location, "s3:"))
	if err != nil {
		t.Fatalf("parse %s: %v", envS3TestURI, err)
	}
	c, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewEnvAWS(), Secure: u.Scheme == "https"})
	if err != nil {
		t.Fatal(err)
	}
	return location, c
}

// TestS3Lifecycle runs the lifecycle against an s3 prefix, then reaches the
// same repository through a profile and refuses a second init on it.
func TestS3Lifecycle(t *testing.T) {
	location, _ := s3Store(t)
	bin := buildArk(t)
	repo := location + "/e2e-" + rand.Text()
	t.Cleanup(func() { deleteRepoAt(t, repo) })

	lifecycle(t, bin, repo)

	if code, _, stderr := runBin(t, bin, "-r", repo, "init"); code != 1 || !strings.Contains(stderr, "not empty") {
		t.Errorf("second init: exit %d, stderr %q, want 1 and not empty", code, stderr)
	}

	src := t.TempDir()
	writeTree(t, src, map[string]string{"p.txt": "through a profile", "sub/q.bin": randomBytes(t, 1<<20)})
	prof := filepath.Join(t.TempDir(), "s3.yaml")
	if err := os.WriteFile(prof, []byte("repo: "+repo+"\nbackup:\n  path: "+src+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runBin(t, bin, "-f", prof, "--json", "profile", "backup")
	var snap struct {
		ID string `json:"id"`
	}
	if code != 0 || json.Unmarshal([]byte(stdout), &snap) != nil || snap.ID == "" {
		t.Fatalf("profile backup: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	code, stdout, stderr = runBin(t, bin, "-r", repo, "--json", "snapshots")
	var list []json.RawMessage
	if code != 0 || json.Unmarshal([]byte(stdout), &list) != nil || len(list) != 2 {
		t.Errorf("snapshots after a profile backup: exit %d, %d snapshots, stderr %q", code, len(list), stderr)
	}
	dest := filepath.Join(t.TempDir(), "out")
	if code, _, stderr := runBin(t, bin, "-f", prof, "restore", snap.ID, dest); code != 0 {
		t.Fatalf("restore through a profile: exit %d, stderr %q", code, stderr)
	}
	compareTrees(t, "profile snapshot "+snap.ID, readTree(t, src), readTree(t, dest))
}

// TestS3MissingBucket checks that backup names a missing bucket and leaves it
// missing, and that init creates it.
func TestS3MissingBucket(t *testing.T) {
	location, client := s3Store(t)
	bin := buildArk(t)
	u, _ := url.Parse(strings.TrimPrefix(location, "s3:"))
	bucket := "ark-e2e-" + strings.ToLower(rand.Text())
	repo := "s3:" + u.Scheme + "://" + u.Host + "/" + bucket + "/repo"

	code, _, stderr := runBin(t, bin, "-r", repo, "backup", t.TempDir())
	if code != 1 || !strings.Contains(stderr, bucket) {
		t.Errorf("backup into a missing bucket: exit %d, stderr %q, want 1 naming %s", code, stderr, bucket)
	}
	if found, err := client.BucketExists(t.Context(), bucket); err != nil || found {
		t.Fatalf("bucket after backup: found %v, %v", found, err)
	}

	t.Cleanup(func() {
		deleteRepoAt(t, repo)
		if err := client.RemoveBucket(context.Background(), bucket); err != nil {
			t.Errorf("remove bucket %s: %v", bucket, err)
		}
	})
	if code, _, stderr := runBin(t, bin, "-r", repo, "init"); code != 0 {
		t.Fatalf("init: exit %d, stderr %q", code, stderr)
	}
	if code, _, stderr := runBin(t, bin, "-r", repo, "backup", t.TempDir()); code != 0 {
		t.Errorf("backup after init: exit %d, stderr %q", code, stderr)
	}
}

// TestS3WithoutCredentials needs no store: the credential chain fails before
// any request. Mount and docker read the location as not local.
func TestS3WithoutCredentials(t *testing.T) {
	for _, k := range []string{
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"AWS_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_PROFILE",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "missing"))
	// keeps the IAM provider off the instance metadata address
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", "http://127.0.0.1:1/")
	repo := "s3:http://127.0.0.1:1/bucket/repo"
	if _, ok := arkuri.LocalPath(repo); ok {
		t.Errorf("LocalPath(%s) is local", repo)
	}

	for _, args := range [][]string{{"init"}, {"snapshots"}} {
		code, stdout := runCapture(t, append([]string{"--json", "-r", repo}, args...)...)
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(stdout), &e); err != nil {
			t.Fatalf("%v: decode %q: %v", args, stdout, err)
		}
		if code != 1 || e.Error.Code != "error" || !strings.Contains(e.Error.Message, "AWS_ACCESS_KEY_ID") {
			t.Errorf("%v: exit %d, error %+v, want 1, error and the variables", args, code, e.Error)
		}
	}
}

// runBin runs bin with a password and returns its exit code and output.
func runBin(t *testing.T, bin string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), bin, args...)
	cmd.Env = append(os.Environ(), "ARK_INSECURE_NO_PASSWORD=", "ARK_PASSWORD=e2e-password")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	_ = cmd.Run()
	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

// deleteRepoAt deletes every object of the repository at location.
func deleteRepoAt(t *testing.T, location string) {
	t.Helper()
	u, err := url.Parse(location)
	if err != nil {
		t.Errorf("parse %s: %v", location, err)
		return
	}
	deleteRepo(t, u)
}
