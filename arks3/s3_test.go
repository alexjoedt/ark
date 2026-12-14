package arks3_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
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

// reply is a status and an XML body; a zero status means 200.
type reply struct {
	status int
	body   string
}

const (
	emptyListing = `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` +
		`<Name>bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`
	signatureError = `<Error><Code>SignatureDoesNotMatch</Code><Message>bad signature</Message></Error>`
	accessError    = `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`
)

func s3Error(code string) string {
	return "<Error><Code>" + code + "</Code><Message>" + code + "</Message></Error>"
}

// bucketServer answers each request with the reply for its method and path,
// else for its method, and records the requests it saw.
func bucketServer(t *testing.T, replies map[string]reply) (arks3.Config, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		rep, ok := replies[r.Method+" "+r.URL.Path]
		if !ok {
			rep = replies[r.Method]
		}
		w.Header().Set("Content-Type", "application/xml")
		if rep.status != 0 {
			w.WriteHeader(rep.status)
		}
		_, _ = w.Write([]byte(rep.body))
	}))
	t.Cleanup(srv.Close)
	cfg := staticConfig()
	cfg.Endpoint = strings.TrimPrefix(srv.URL, "http://")
	cfg.Region = "us-east-1"
	cfg.Prefix = "repo"
	return cfg, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

func TestCreateBucket(t *testing.T) {
	t.Parallel()
	denied := reply{status: http.StatusForbidden}
	missing := reply{status: http.StatusNotFound}
	tests := []struct {
		name    string
		replies map[string]reply
		want    []string
		wantErr string
	}{
		{"missing", map[string]reply{"HEAD": missing}, []string{"HEAD /bucket/", "PUT /bucket/"}, ""},
		{"found", map[string]reply{}, []string{"HEAD /bucket/"}, ""},
		{
			"access denied with a listing counts as found",
			map[string]reply{"HEAD": denied, "GET": {body: emptyListing}},
			[]string{"HEAD /bucket/", "GET /bucket/"}, "",
		},
		{
			"access denied with a refused listing",
			map[string]reply{"HEAD": denied, "GET": {status: http.StatusForbidden, body: signatureError}},
			[]string{"HEAD /bucket/", "GET /bucket/"}, "bad signature",
		},
		{
			"created meanwhile by the owner",
			map[string]reply{
				"HEAD": missing,
				"PUT":  {status: http.StatusConflict, body: s3Error("BucketAlreadyOwnedByYou")},
			},
			[]string{"HEAD /bucket/", "PUT /bucket/"},
			"",
		},
		{
			"created meanwhile on MinIO",
			map[string]reply{
				"HEAD": missing, "PUT": {status: http.StatusConflict, body: s3Error("BucketAlreadyExists")},
				"GET": {body: emptyListing},
			},
			[]string{"HEAD /bucket/", "PUT /bucket/", "GET /bucket/"}, "",
		},
		{
			"owned by another account",
			map[string]reply{
				"HEAD": missing, "PUT": {status: http.StatusConflict, body: s3Error("BucketAlreadyExists")},
				"GET": {status: http.StatusForbidden, body: accessError},
			},
			[]string{"HEAD /bucket/", "PUT /bucket/", "GET /bucket/"}, "BucketAlreadyExists",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, seen := bucketServer(t, tc.replies)
			b, err := arks3.New(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if got := seen(); len(got) != 0 {
				t.Fatalf("New sent %v", got)
			}
			err = b.CreateBucket(t.Context())
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatal(err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("got %v, want an error naming %s", err, tc.wantErr)
			}
			if got := seen(); !slices.Equal(got, tc.want) {
				t.Fatalf("requests %v, want %v", got, tc.want)
			}
		})
	}
}

// TestCredentialLookupIsBounded checks that an IAM endpoint that never answers,
// or the default one off EC2, does not stall New.
func TestCredentialLookupIsBounded(t *testing.T) {
	const bound = 15 * time.Second
	hang := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(hang.Close)
	for _, tc := range []struct{ name, uri string }{
		{"hanging endpoint", hang.URL + "/credentials"},
		{"default endpoint", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			noCredentials(t)
			t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", tc.uri)
			cfg := staticConfig()
			cfg.AccessKeyID, cfg.SecretAccessKey = "", ""
			start := time.Now()
			b, err := arks3.New(t.Context(), cfg)
			if err == nil {
				_ = b.Close()
			}
			if d := time.Since(start); d > bound {
				t.Fatalf("New took %v, %v", d, err)
			}
		})
	}
}

// TestStatOfAMissingKeyChecksTheBucketOnce serves a HEAD 404 without a body or
// error code header, as AWS does for a missing key and for a missing bucket.
func TestStatOfAMissingKeyChecksTheBucketOnce(t *testing.T) {
	t.Parallel()
	for _, bucketFound := range []bool{true, false} {
		var mu sync.Mutex
		var seen []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen = append(seen, r.Method+" "+r.URL.Path)
			mu.Unlock()
			if r.URL.Path != "/bucket/" || !bucketFound {
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		cfg := staticConfig()
		cfg.Endpoint = strings.TrimPrefix(srv.URL, "http://")
		cfg.Region = "us-east-1"
		cfg.Prefix = "repo"
		b, err := arks3.New(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		h := ark.Handle{Type: ark.KeyFile, Name: "k"}
		for range 2 {
			_, err = b.Stat(t.Context(), h)
			if errors.Is(err, ark.ErrObjectNotFound) != bucketFound ||
				!bucketFound && !strings.Contains(err.Error(), `"bucket"`) {
				t.Errorf("bucket found %v: Stat = %v", bucketFound, err)
			}
		}
		want := []string{"HEAD /bucket/repo/keys/k", "HEAD /bucket/", "HEAD /bucket/repo/keys/k"}
		if !bucketFound {
			want = append(want, "HEAD /bucket/")
		}
		if !slices.Equal(seen, want) {
			t.Errorf("bucket found %v: requests %q, want %q", bucketFound, seen, want)
		}
		_ = b.Close()
		srv.Close()
	}
}

// TestMissingKeyWithADeniedBucketCheck serves a key that may list the prefix
// but not check the bucket, as a policy with an s3:prefix condition does.
func TestMissingKeyWithADeniedBucketCheck(t *testing.T) {
	t.Parallel()
	cfg, seen := bucketServer(t, map[string]reply{
		"HEAD /bucket/": {status: http.StatusForbidden},
		"HEAD":          {status: http.StatusNotFound},
		"GET":           {body: emptyListing},
	})
	b, err := arks3.New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	h := ark.Handle{Type: ark.KeyFile, Name: "k"}
	if _, err := b.Stat(t.Context(), h); !errors.Is(err, ark.ErrObjectNotFound) {
		t.Fatalf("Stat = %v, want ErrObjectNotFound", err)
	}
	if ok, err := b.Exists(t.Context(), h); ok || err != nil {
		t.Fatalf("Exists = %v, %v", ok, err)
	}
	want := []string{"HEAD /bucket/repo/keys/k", "HEAD /bucket/", "GET /bucket/", "HEAD /bucket/repo/keys/k"}
	if got := seen(); !slices.Equal(got, want) {
		t.Fatalf("requests %q, want %q", got, want)
	}
}

// TestGetRangeCutShort serves a 206 whose body ends before its Content-Length,
// as a dropped connection does; that is no range past the end.
func TestGetRangeCutShort(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "8")
		w.Header().Set("Content-Range", "bytes 0-7/16")
		w.Header().Set("Last-Modified", "Mon, 14 Dec 2026 10:00:00 GMT")
		w.Header().Set("ETag", `"e"`)
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("abcd"))
	}))
	t.Cleanup(srv.Close)
	cfg := staticConfig()
	cfg.Endpoint = strings.TrimPrefix(srv.URL, "http://")
	cfg.Region = "us-east-1"
	b, err := arks3.New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	_, err = b.GetRange(t.Context(), ark.Handle{Type: ark.DataPackFile, Name: "p"}, 0, 8)
	if err == nil || errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("GetRange = %v, want an error that is not io.ErrUnexpectedEOF", err)
	}
}

// TestHTTPSRefusesAnUntrustedCertificate serves TLS with a certificate no
// system root signs: the call fails before a request reaches the store.
func TestHTTPSRefusesAnUntrustedCertificate(t *testing.T) {
	t.Parallel()
	var reached sync.Mutex
	hits := 0
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		reached.Lock()
		hits++
		reached.Unlock()
	}))
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	srv.StartTLS()
	defer srv.Close()
	cfg := staticConfig()
	cfg.Endpoint = strings.TrimPrefix(srv.URL, "https://")
	cfg.Insecure = false
	cfg.Region = "us-east-1"
	b, err := arks3.New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err = b.Stat(ctx, ark.Handle{Type: ark.KeyFile, Name: "k"})
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("Stat = %v, want a certificate error", err)
	}
	reached.Lock()
	defer reached.Unlock()
	if hits != 0 {
		t.Fatalf("%d requests reached the store", hits)
	}
}

// TestPlainHTTPSendsTheKeyIDButNeverTheSecret opens an s3:http:// location and
// records what crosses the wire: the access key ID and the session token do,
// the secret key does not, since every request is signed with it.
func TestPlainHTTPSendsTheKeyIDButNeverTheSecret(t *testing.T) {
	noCredentials(t)
	const keyID, secret, token = "arkkeyid", "arksecretvalue", "arksessiontoken"
	t.Setenv("AWS_ACCESS_KEY_ID", keyID)
	t.Setenv("AWS_SECRET_ACCESS_KEY", secret)
	t.Setenv("AWS_SESSION_TOKEN", token)
	t.Setenv("AWS_REGION", "us-east-1")
	var mu sync.Mutex
	var wire []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		wire = append(wire, r.URL.String(), string(body))
		for name, values := range r.Header {
			wire = append(wire, name+": "+strings.Join(values, ","))
		}
		mu.Unlock()
	}))
	defer srv.Close()
	b, err := arks3.Open(t.Context(), "s3:"+srv.URL+"/bucket/repo")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	h := ark.Handle{Type: ark.KeyFile, Name: "k"}
	if err := b.Put(t.Context(), h, strings.NewReader("sealed")); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(wire, "\n")
	if !strings.Contains(all, "Credential="+keyID+"/") || !strings.Contains(all, token) {
		t.Errorf("no request carried the access key ID and the session token:\n%s", all)
	}
	if strings.Contains(all, secret) {
		t.Errorf("the secret key crossed the wire:\n%s", all)
	}
}
