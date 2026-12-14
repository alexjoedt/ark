package arks3_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/alexjoedt/ark/arks3"
)

// staticConfig is a valid Config with a static key pair for an endpoint
// nothing listens on: New sends no request, so it never notices.
func staticConfig() arks3.Config {
	return arks3.Config{
		Endpoint:        "127.0.0.1:1",
		Bucket:          "bucket",
		Insecure:        true,
		AccessKeyID:     "id",
		SecretAccessKey: "secret",
	}
}

// noCredentials leaves the credential chain nothing to find: no AWS variable,
// no credentials file and an IAM endpoint that refuses the connection.
func noCredentials(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY",
		"AWS_SESSION_TOKEN", "AWS_PROFILE", "AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE",
	} {
		t.Setenv(name, "")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", "http://127.0.0.1:1/credentials")
}

func TestNewRefusesConfig(t *testing.T) {
	t.Parallel()
	tests := []struct {
		field string
		edit  func(*arks3.Config)
	}{
		{"Endpoint", func(c *arks3.Config) { c.Endpoint = "" }},
		{"Endpoint", func(c *arks3.Config) { c.Endpoint = "https://host" }},
		{"Bucket", func(c *arks3.Config) { c.Bucket = "" }},
		{"Bucket", func(c *arks3.Config) { c.Bucket = "ab" }},
		{"Prefix", func(c *arks3.Config) { c.Prefix = "/a" }},
		{"Prefix", func(c *arks3.Config) { c.Prefix = "a/" }},
		{"Prefix", func(c *arks3.Config) { c.Prefix = "a//b" }},
		{"Prefix", func(c *arks3.Config) { c.Prefix = "." }},
		{"Prefix", func(c *arks3.Config) { c.Prefix = "a/.." }},
		{"Prefix", func(c *arks3.Config) { c.Prefix = ".hidden" }},
		{"Prefix", func(c *arks3.Config) { c.Prefix = `a\b` }},
		{"SecretAccessKey", func(c *arks3.Config) { c.SecretAccessKey = "" }},
		{"AccessKeyID", func(c *arks3.Config) { c.AccessKeyID = "" }},
		{"AccessKeyID", func(c *arks3.Config) { c.AccessKeyID, c.SecretAccessKey, c.SessionToken = "", "", "token" }},
	}
	for _, tc := range tests {
		cfg := staticConfig()
		tc.edit(&cfg)
		b, err := arks3.New(t.Context(), cfg)
		if err == nil {
			_ = b.Close()
			t.Errorf("%+v: accepted", cfg)
			continue
		}
		if !strings.Contains(err.Error(), tc.field) {
			t.Errorf("%+v: error does not name %s: %v", cfg, tc.field, err)
		}
	}
}

func TestNewAcceptsConfig(t *testing.T) {
	t.Parallel()
	for _, prefix := range []string{"", "repo", "a/b/c"} {
		cfg := staticConfig()
		cfg.Prefix = prefix
		b, err := arks3.New(t.Context(), cfg)
		if err != nil {
			t.Errorf("prefix %q: %v", prefix, err)
			continue
		}
		if err := b.Close(); err != nil {
			t.Error(err)
		}
		if err := b.Close(); err != nil {
			t.Errorf("second Close: %v", err)
		}
	}
}

func TestNewRefusesAnonymousCredentials(t *testing.T) {
	noCredentials(t)
	cfg := staticConfig()
	cfg.AccessKeyID, cfg.SecretAccessKey = "", ""
	_, err := arks3.New(t.Context(), cfg)
	if err == nil || !strings.Contains(err.Error(), "no credentials") {
		t.Fatalf("got %v, want a no credentials error", err)
	}
	if _, err := arks3.Open(t.Context(), "s3:http://127.0.0.1:1/bucket"); err == nil {
		t.Fatal("Open accepted anonymous credentials")
	}
}

func TestNewTakesCredentialsFromTheEnvironment(t *testing.T) {
	noCredentials(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	b, err := arks3.Open(t.Context(), "s3:http://127.0.0.1:1/bucket/repo")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDoneContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := arks3.New(ctx, staticConfig()); !errors.Is(err, context.Canceled) {
		t.Errorf("New: got %v, want context.Canceled", err)
	}
	if _, err := arks3.Open(ctx, "s3:http://127.0.0.1:1/bucket"); !errors.Is(err, context.Canceled) {
		t.Errorf("Open: got %v, want context.Canceled", err)
	}
}

// bucketServer answers the bucket check with status and every other request
// with 200, and records the methods it saw.
func bucketServer(t *testing.T, status int) (arks3.Config, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.Method == http.MethodHead {
			w.WriteHeader(status)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := staticConfig()
	cfg.Endpoint = strings.TrimPrefix(srv.URL, "http://")
	cfg.Region = "us-east-1"
	return cfg, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

func TestCreateBucket(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		want   []string
	}{
		{"missing", http.StatusNotFound, []string{"HEAD /bucket/", "PUT /bucket/"}},
		{"found", http.StatusOK, []string{"HEAD /bucket/"}},
		{"access denied counts as found", http.StatusForbidden, []string{"HEAD /bucket/"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, seen := bucketServer(t, tc.status)
			b, err := arks3.New(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if got := seen(); len(got) != 0 {
				t.Fatalf("New sent %v", got)
			}
			if err := b.CreateBucket(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := seen(); !slices.Equal(got, tc.want) {
				t.Fatalf("requests %v, want %v", got, tc.want)
			}
		})
	}
}
