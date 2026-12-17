package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// serveChild runs ark serve over dir in a process of its own, without any
// repository password, and returns the URL of its start line and a func that
// returns the stderr lines so far.
func serveChild(t *testing.T, dir string, args ...string) (string, func() []string) {
	t.Helper()
	cmd := cliChild(t, append([]string{"-r", dir, "serve"}, args...)...)
	cmd.Env = append(cmd.Env, "ARK_INSECURE_NO_PASSWORD=", "ARK_PASSWORD=")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var lines []string
	url := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for sc := bufio.NewScanner(stderr); sc.Scan(); {
			mu.Lock()
			lines = append(lines, sc.Text())
			mu.Unlock()
			if addr, ok := strings.CutPrefix(sc.Text(), "serving "+dir+" on "); ok {
				url <- addr
			}
		}
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
		_ = cmd.Wait()
	})
	read := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
	select {
	case u := <-url:
		return u, read
	case <-done:
		t.Fatalf("ark serve ended without a start line: %q", read())
	case <-time.After(10 * time.Second):
		t.Fatalf("no start line within 10 s: %q", read())
	}
	return "", nil
}

// getStatus sends a GET with the Authorization header auth, none when empty.
func getStatus(t *testing.T, c *http.Client, url, auth string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// TestServeLifecycle serves an empty directory and runs every step from init
// to check through it.
func TestServeLifecycle(t *testing.T) {
	bin := buildArk(t)
	t.Setenv("ARK_REST_TOKEN", restToken)
	url, stderr := serveChild(t, t.TempDir(), "--listen", "127.0.0.1:0")
	lifecycle(t, bin, "rest:"+url)
	if got := stderr(); len(got) != 1 {
		t.Errorf("stderr %q, want the start line only", got)
	}
}

func TestServeOutput(t *testing.T) {
	t.Setenv("ARK_REST_TOKEN", restToken)
	dir := t.TempDir()
	// A file in place of the snapshots directory fails every listing of it.
	if err := os.WriteFile(filepath.Join(dir, "snapshots"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	url, stderr := serveChild(t, dir, "--listen", "127.0.0.1:0")
	if code := getStatus(t, http.DefaultClient, url+"/v1/empty", "Bearer "+restToken); code != http.StatusOK {
		t.Errorf("a request with the token: %d", code)
	}
	if code := getStatus(
		t,
		http.DefaultClient,
		url+"/v1/empty",
		"Bearer wrong-token",
	); code != http.StatusUnauthorized {
		t.Errorf("a request with a wrong token: %d", code)
	}
	if code := getStatus(t, http.DefaultClient, url+"/v1/objects/snapshots", "Bearer "+restToken); code < 400 {
		t.Errorf("a listing that fails: %d", code)
	}
	var got []string
	for range 500 {
		if got = stderr(); len(got) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(got) != 3 || !strings.Contains(got[1], "client=127.0.0.1:") ||
		!strings.Contains(got[2], "path=/v1/objects/snapshots") {
		t.Errorf("stderr %q, want the start line and one line per failed request", got)
	}
	if all := strings.Join(got, "\n"); strings.Contains(all, restToken) || strings.Contains(all, "wrong-token") {
		t.Errorf("stderr holds a token: %q", all)
	}
}

func TestServeWarnsAboutATokenOverPlainHTTP(t *testing.T) {
	t.Setenv("ARK_REST_TOKEN", restToken)
	_, stderr := serveChild(t, t.TempDir(), "--listen", ":0")
	if got := stderr(); len(got) != 2 || !strings.HasPrefix(got[0], "warning: the token travels over plain HTTP") {
		t.Errorf("with a token: stderr %q, want a warning and the start line", got)
	}
	t.Setenv("ARK_REST_TOKEN", "")
	url, stderr := serveChild(t, t.TempDir(), "--listen", ":0", "--insecure-no-auth")
	if got := stderr(); len(got) != 1 {
		t.Errorf("without a token: stderr %q, want the start line only", got)
	}
	_, port, _ := strings.Cut(url, "]:")
	if code := getStatus(t, http.DefaultClient, "http://127.0.0.1:"+port+"/v1/empty", ""); code != http.StatusOK {
		t.Errorf("a request to a server without a token: %d", code)
	}
}

func TestServeTLS(t *testing.T) {
	t.Setenv("ARK_REST_TOKEN", "from the environment, which --token-file beats")
	ts := httptest.NewTLSServer(nil)
	ts.Close()
	pair := ts.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cert := write("cert.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}))
	keyFile := write("key.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))
	token := write("token", []byte(restToken+"\r\n"))
	if err := os.Chmod(keyFile, 0o644); err != nil { //nolint:gosec // the mode the warning is about
		t.Fatal(err)
	}

	url, stderr := serveChild(t, t.TempDir(), "--listen", ":0",
		"--tls-cert", cert, "--tls-key", keyFile, "--token-file", token)
	if got := stderr(); len(got) != 2 || !strings.HasPrefix(got[0], "warning: TLS key file "+keyFile) ||
		!strings.HasPrefix(url, "https://") {
		t.Errorf("stderr %q, want a warning about the key file and a start line with https://", got)
	}
	_, port, _ := strings.Cut(url, "]:")
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	client := func(version uint16) *http.Client {
		return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs: pool, MinVersion: tls.VersionTLS10, MaxVersion: version,
		}}}
	}
	target := "https://127.0.0.1:" + port + "/v1/empty"
	for _, v := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		if code := getStatus(t, client(v), target, "Bearer "+restToken); code != http.StatusOK {
			t.Errorf("%s: %d", tls.VersionName(v), code)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := client(tls.VersionTLS11).Do(req); err == nil {
		resp.Body.Close()
		t.Error("the server took TLS 1.1")
	}
}

func TestServeRefusals(t *testing.T) {
	dir, tmp := t.TempDir(), t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(tmp, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const local = "ark serve takes a local directory"
	tests := []struct {
		name, repo, token string
		args              []string
		want              string
	}{
		{"sftp", "sftp://host/srv/ark", restToken, nil, local},
		{"s3", "s3:https://host/bucket", restToken, nil, local},
		{"rest", "rest:https://host", restToken, nil, local},
		{"no token", dir, "", nil, "--insecure-no-auth"},
		{"blank variable", dir, " \t", nil, "ARK_REST_TOKEN is empty"},
		{"space in the variable", dir, "secret word", nil, "visible ASCII"},
		{"umlaut in the variable", dir, "secrät", nil, "visible ASCII"},
		{"empty file", dir, restToken, []string{"--token-file", file("empty", "")}, "--token-file is empty"},
		{"blank file", dir, restToken, []string{"--token-file", file("blank", " \n")}, "--token-file is empty"},
		{"two lines", dir, restToken, []string{"--token-file", file("two", "secret\nword\n")}, "visible ASCII"},
		{"no auth with a variable", dir, restToken, []string{"--insecure-no-auth"}, "conflicts with ARK_REST_TOKEN"},
		{"no auth with a blank variable", dir, " ", []string{"--insecure-no-auth"}, "conflicts with ARK_REST_TOKEN"},
		{
			"no auth with a file", dir, "",
			[]string{"--insecure-no-auth", "--token-file", file("ok", restToken)}, "conflicts with --token-file",
		},
		{"certificate without key", dir, restToken, []string{"--tls-cert", "c.pem"}, "--tls-key"},
		{"key without certificate", dir, restToken, []string{"--tls-key", "k.pem"}, "--tls-cert"},
		{"empty certificate and key", dir, restToken, []string{"--tls-cert", "", "--tls-key", ""}, "--tls-cert"},
		{"empty certificate", dir, restToken, []string{"--tls-cert", "", "--tls-key", "k.pem"}, "--tls-cert"},
		{"port alone", dir, restToken, []string{"--listen", "8000"}, "host:port"},
		{"unknown port", dir, restToken, []string{"--listen", ":99999"}, "host:port"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ARK_REST_TOKEN", tt.token)
			code, _, stderr := runCaptureAll(t, append([]string{"-r", tt.repo, "serve"}, tt.args...)...)
			if code != 2 || !strings.Contains(stderr, tt.want) {
				t.Errorf("exit %d, stderr %q, want 2 and %q", code, stderr, tt.want)
			}
			if strings.Contains(stderr, "secr") || strings.Contains(stderr, restToken) {
				t.Errorf("stderr holds the token: %q", stderr)
			}
		})
	}
}

func TestServeRefusesAMissingDirectory(t *testing.T) {
	t.Setenv("ARK_REST_TOKEN", restToken)
	dir := filepath.Join(t.TempDir(), "missing")
	code, _, stderr := runCaptureAll(t, "-r", dir, "serve", "--listen", "127.0.0.1:0")
	if code != 1 || !strings.Contains(stderr, dir) {
		t.Errorf("exit %d, stderr %q, want 1 and the directory named", code, stderr)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the directory exists after the refusal: %v", err)
	}
}

// TestServeOutlivesItsLogReader closes the stderr pipe of a running server,
// which then logs a refused request, answers the next one and stops with exit 0.
func TestServeOutlivesItsLogReader(t *testing.T) {
	t.Setenv("ARK_REST_TOKEN", restToken)
	dir := t.TempDir()
	cmd := cliChild(t, "-r", dir, "serve", "--listen", "127.0.0.1:0")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(stderr).ReadString('\n')
	stderr.Close()
	url, ok := strings.CutPrefix(strings.TrimSpace(line), "serving "+dir+" on ")
	if !ok {
		t.Fatalf("start line %q", line)
	}
	for _, want := range []int{http.StatusUnauthorized, http.StatusUnauthorized, http.StatusOK} {
		auth := ""
		if want == http.StatusOK {
			auth = "Bearer " + restToken
		}
		if code := getStatus(t, http.DefaultClient, url+"/v1/empty", auth); code != want {
			t.Errorf("status %d, want %d", code, want)
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := exitCode(t, cmd); code != 0 {
		t.Errorf("exit %d, want 0", code)
	}
}

// TestRequireTokenCutsABodyThatNeverComes checks that a client without the
// token cannot hold its connection by announcing a body.
func TestRequireTokenCutsABodyThatNeverComes(t *testing.T) {
	srv := httptest.NewServer(requireToken(restToken, http.NotFoundHandler()))
	defer srv.Close()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	const req = "PUT /v1/objects/keys/a HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	// ReadAll returns without an error only once the server closed.
	got, err := io.ReadAll(conn)
	if err != nil || !strings.HasPrefix(string(got), "HTTP/1.1 401 ") {
		t.Errorf("%q, %v; want a 401 and a closed connection", got, err)
	}
}

// TestRequireToken checks that no request without the token reaches what
// stands behind the check.
func TestRequireToken(t *testing.T) {
	reached := 0
	h := requireToken(restToken, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
	tests := []struct {
		auth string
		want int
	}{
		{"Bearer " + restToken, http.StatusOK},
		{"bearer " + restToken, http.StatusOK},
		{"", http.StatusUnauthorized},
		{"Bearer", http.StatusUnauthorized},
		{"Bearer ", http.StatusUnauthorized},
		{restToken, http.StatusUnauthorized},
		{"Basic " + restToken, http.StatusUnauthorized},
		{"Bearer " + restToken + "x", http.StatusUnauthorized},
		{"Bearer " + restToken[1:], http.StatusUnauthorized},
	}
	for _, tt := range tests {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			reached = 0
			w := httptest.NewRecorder()
			r := httptest.NewRequest(method, "/v1/objects/keys/a", http.NoBody)
			r.Header.Set("Authorization", tt.auth)
			h.ServeHTTP(w, r)
			if passed := tt.want == http.StatusOK; w.Code != tt.want || (reached == 1) != passed {
				t.Errorf("%s with %q: %d, reached %d times", method, tt.auth, w.Code, reached)
			}
		}
	}
}
