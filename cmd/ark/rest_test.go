package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkrest"
)

const restToken = "rest-test-token"

// restServer serves an arkrest handler over a new directory and answers 401
// to a request without the bearer token. It returns the rest: location.
func restServer(t *testing.T) string {
	t.Helper()
	b, err := arklocal.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := arkrest.Handler(b)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+restToken {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return "rest:" + srv.URL
}

// TestRestLifecycle runs the lifecycle against a handler through --repo, then
// reaches the same repository through ARK_REPOSITORY and a profile, and
// refuses a second init.
func TestRestLifecycle(t *testing.T) {
	repo := restServer(t)
	bin := buildArk(t)
	t.Setenv("ARK_REST_TOKEN", restToken)

	lifecycle(t, bin, repo)

	if code, _, stderr := runBin(t, bin, "-r", repo, "init"); code != 1 || !strings.Contains(stderr, "not empty") {
		t.Errorf("second init: exit %d, stderr %q, want 1 and not empty", code, stderr)
	}

	t.Setenv("ARK_REPOSITORY", repo)
	code, stdout, stderr := runBin(t, bin, "--json", "snapshots")
	var list []json.RawMessage
	if code != 0 || json.Unmarshal([]byte(stdout), &list) != nil || len(list) != 1 {
		t.Errorf("snapshots through ARK_REPOSITORY: exit %d, %d snapshots, stderr %q", code, len(list), stderr)
	}
	t.Setenv("ARK_REPOSITORY", "")

	src := t.TempDir()
	writeTree(t, src, map[string]string{"p.txt": "through a profile", "sub/q.bin": randomBytes(t, 1<<20)})
	prof := filepath.Join(t.TempDir(), "rest.yaml")
	if err := os.WriteFile(prof, []byte("repo: "+repo+"\nbackup:\n  path: "+src+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runBin(t, bin, "-f", prof, "--json", "profile", "backup")
	var snap struct {
		ID string `json:"id"`
	}
	if code != 0 || json.Unmarshal([]byte(stdout), &snap) != nil || snap.ID == "" {
		t.Fatalf("profile backup: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	dest := filepath.Join(t.TempDir(), "out")
	if code, _, stderr := runBin(t, bin, "-f", prof, "restore", snap.ID, dest); code != 0 {
		t.Fatalf("restore through a profile: exit %d, stderr %q", code, stderr)
	}
	compareTrees(t, "profile snapshot "+snap.ID, readTree(t, src), readTree(t, dest))
}

// TestRestInitRefusesAServedDirectoryWithFiles checks that init does not write
// into a directory the handler serves when it holds something.
func TestRestInitRefusesAServedDirectoryWithFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "other.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := arklocal.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(arkrest.Handler(b))
	t.Cleanup(srv.Close)

	code, _, stderr := runBin(t, buildArk(t), "-r", "rest:"+srv.URL, "init")
	if code != 1 || !strings.Contains(stderr, "not empty") {
		t.Errorf("init: exit %d, stderr %q, want 1 and not empty", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "config")); err == nil {
		t.Error("init wrote into the directory")
	}
}

// TestRestRefusedToken checks that a refused or missing token ends in one line
// that names the refusal and ARK_REST_TOKEN.
func TestRestRefusedToken(t *testing.T) {
	repo := restServer(t)
	bin := buildArk(t)
	t.Setenv("ARK_REST_TOKEN", "")
	for _, args := range [][]string{{"init"}, {"snapshots"}, {"check"}} {
		code, _, stderr := runBin(t, bin, append([]string{"-r", repo}, args...)...)
		line := strings.TrimSpace(stderr)
		if code != 1 || strings.Contains(line, "\n") ||
			!strings.Contains(line, "access refused") || !strings.Contains(line, "ARK_REST_TOKEN") {
			t.Errorf("%v: exit %d, stderr %q, want 1 and one line naming the refusal", args, code, stderr)
		}
	}
}

// TestRestRefusedOperation checks that a refusal by the handler itself, which
// took the token, does not send the user to ARK_REST_TOKEN.
func TestRestRefusedOperation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Ark-Rest", "1")
		w.Header().Set("Ark-Rest-Error", "refused")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	t.Setenv("ARK_REST_TOKEN", restToken)
	code, _, stderr := runBin(t, buildArk(t), "-r", "rest:"+srv.URL, "snapshots")
	if code != 1 || !strings.Contains(stderr, "does not allow this operation") ||
		strings.Contains(stderr, "ARK_REST_TOKEN") {
		t.Errorf("exit %d, stderr %q, want 1 and a refused operation without ARK_REST_TOKEN", code, stderr)
	}
}

// syncBuffer is a [bytes.Buffer] for several goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestRestTokenBehindAProxy checks what the proxy of the environment sees: the
// token of a rest:http:// request, and a tunnel without it for rest:https://.
func TestRestTokenBehindAProxy(t *testing.T) {
	var served atomic.Int64 // requests with the token at the server behind the tunnel
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+restToken {
			served.Add(1)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer target.Close()

	var seen syncBuffer // all the proxy reads
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		head, _ := httputil.DumpRequest(r, false)
		_, _ = seen.Write(head)
		if r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		up, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", target.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer up.Close()
		down, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer down.Close()
		_, _ = io.WriteString(down, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(down, up) }()
		_, _ = io.Copy(up, io.TeeReader(down, &seen))
	}))
	defer proxy.Close()

	// The certificate of httptest is valid for example.com.
	cert := filepath.Join(t.TempDir(), "cert.pem")
	block := &pem.Block{Type: "CERTIFICATE", Bytes: target.Certificate().Raw}
	if err := os.WriteFile(cert, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", cert)
	t.Setenv("ARK_REST_TOKEN", restToken)
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		t.Setenv(k, proxy.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	bin := buildArk(t)

	snapshots := func(location string) string {
		t.Helper()
		before := len(seen.String())
		code, _, stderr := runBin(t, bin, "-r", location, "snapshots")
		if code != 1 || !strings.Contains(stderr, "access refused") {
			t.Fatalf("%s: exit %d, stderr %q, want a refusal", location, code, stderr)
		}
		return seen.String()[before:]
	}
	if got := snapshots("rest:http://example.com/web1"); !strings.Contains(got, "Authorization: Bearer "+restToken) {
		t.Errorf("the proxy saw no token over plain HTTP: %q", got)
	}
	if runtime.GOOS == "darwin" {
		return // SSL_CERT_FILE has no effect there
	}
	got := snapshots("rest:https://example.com/web1")
	if !strings.HasPrefix(got, "CONNECT example.com:443 ") ||
		strings.Contains(got, restToken) || strings.Contains(got, "web1") {
		t.Errorf("the proxy saw more than the host over HTTPS: %q", got)
	}
	if served.Load() == 0 {
		t.Error("the server behind the proxy got no token")
	}
}

func TestRestLocationErrors(t *testing.T) {
	bin := buildArk(t)
	code, _, stderr := runBin(t, bin, "-r", "rest:ftp://h/p", "snapshots")
	if code != 2 || !strings.Contains(stderr, "rest:https://host") {
		t.Errorf("bad rest location: exit %d, stderr %q", code, stderr)
	}
	code, _, stderr = runBin(t, bin, "-r", "nosuch://x/y", "snapshots")
	if code != 2 || !strings.Contains(stderr, "rest:") || !strings.Contains(stderr, "s3:") {
		t.Errorf("unknown scheme: exit %d, stderr %q, want rest: and s3: named", code, stderr)
	}
	if code, stdout, _ := runBin(t, bin, "--help"); code != 0 || !strings.Contains(stdout, "rest:https://host/path") {
		t.Errorf("--help: exit %d, no rest form", code)
	}
}
