package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkrest"
)

// serveProc is a running ark serve child.
type serveProc struct {
	url  string
	cmd  *exec.Cmd
	done <-chan struct{}
	mu   *sync.Mutex
	logs *[]string
}

// stderr returns the stderr lines so far.
func (p serveProc) stderr() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), *p.logs...)
}

// exit waits for the child to end and returns its exit code, -1 for a signal.
func (p serveProc) exit(t *testing.T) int {
	t.Helper()
	<-p.done
	return exitCode(t, p.cmd)
}

// startServe runs ark serve over dir in a process of its own, without any
// repository password, and waits for its start line. A stop timeout other than
// the default is set through envServeStop in the environment of the caller.
func startServe(t *testing.T, dir string, args ...string) serveProc {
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
	p := serveProc{cmd: cmd, done: done, mu: &mu, logs: &lines}
	select {
	case p.url = <-url:
	case <-done:
		t.Fatalf("ark serve ended without a start line: %q", p.stderr())
	case <-time.After(10 * time.Second):
		t.Fatalf("no start line within 10 s: %q", p.stderr())
	}
	return p
}

// serveChild is startServe for a test that only needs the URL and the stderr lines.
func serveChild(t *testing.T, dir string, args ...string) (string, func() []string) {
	t.Helper()
	p := startServe(t, dir, args...)
	return p.url, p.stderr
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
	dir := t.TempDir()
	p := startServe(t, dir, "--listen", "127.0.0.1:0")
	lifecycle(t, bin, "rest:"+p.url)
	if got := p.stderr(); len(got) != 1 {
		t.Errorf("stderr %q, want the start line only", got)
	}
	if err := p.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if code := p.exit(t); code != 0 {
		t.Errorf("ark serve after a signal: exit %d, want 0", code)
	}
	// the storage read without the server
	code, stdout, stderr := runBin(t, bin, "--json", "-r", dir, "check")
	var checked struct {
		SnapshotsChecked int      `json:"snapshots_checked"`
		Errors           []string `json:"errors"`
	}
	if err := json.Unmarshal([]byte(stdout), &checked); err != nil || code != 0 ||
		checked.SnapshotsChecked != 1 || len(checked.Errors) != 0 {
		t.Errorf("check of the directory: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// TestServeTokenAloneDeletesTheRepository reads, replaces and deletes every
// object of a repository with the token and without the password. Without a
// token, anyone who reaches the address can do the same.
func TestServeTokenAloneDeletesTheRepository(t *testing.T) {
	for name, token := range map[string]string{"token": restToken, "no auth": ""} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			t.Setenv("ARK_REST_TOKEN", token)
			dir := t.TempDir()
			args := []string{"--listen", "127.0.0.1:0"}
			if token == "" {
				args = append(args, "--insecure-no-auth")
			}
			url, _ := serveChild(t, dir, args...)
			b, err := arkrest.New(arkrest.Config{BaseURL: url, Token: token})
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if err := ark.Init(ctx, b, ark.NewPassword("unknown to the attacker")); err != nil {
				t.Fatal(err)
			}

			deleted := 0
			for typ := ark.ConfigFile; typ <= ark.LostPackFile; typ++ {
				err := b.List(ctx, typ, func(info ark.BlobInfo) error {
					h := ark.Handle{Type: typ, Name: info.Name}
					rc, err := b.Get(ctx, h)
					if err != nil {
						return err
					}
					rc.Close()
					deleted++
					return errors.Join(b.Put(ctx, h, strings.NewReader("replaced")), b.Delete(ctx, h))
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if deleted < 2 {
				t.Errorf("%d objects deleted, want at least the config and a key file", deleted)
			}
			if err := ark.Init(ctx, b, ark.NewPassword("of the attacker")); err != nil {
				t.Errorf("the directory still holds a repository: %v", err)
			}
		})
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

// TestServeVerbose pins what -v adds: one line per request that had the token,
// and nothing a client without it chose.
func TestServeVerbose(t *testing.T) {
	t.Setenv("ARK_REST_TOKEN", restToken)
	url, stderr := serveChild(t, t.TempDir(), "--listen", "127.0.0.1:0", "-v")
	requests := []struct {
		path, token string
		status      int
	}{
		{"/v1/refused", "wrong-token", http.StatusUnauthorized},
		{"/v1/objects/snapshots", restToken, http.StatusOK},
		{"/v1/objects/snapshots/" + strings.Repeat("ab", 32), restToken, http.StatusNotFound},
	}
	for _, r := range requests {
		if code := getStatus(t, http.DefaultClient, url+r.path, "Bearer "+r.token); code != r.status {
			t.Errorf("%s: %d, want %d", r.path, code, r.status)
		}
	}
	var got []string
	for range 500 {
		if got = stderr(); len(got) >= 4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(got) != 4 {
		t.Fatalf("stderr %q, want the start line and one line per request", got)
	}
	for i, want := range [][]string{
		{"level=WARN", "client=127.0.0.1:"},
		{"level=DEBUG", "method=GET", "path=/v1/objects/snapshots ", "status=200", "duration=", "client=127.0.0.1:"},
		{"level=DEBUG", "method=GET", "path=/v1/objects/snapshots/abab", "status=404", "duration=", "client=127.0.0.1:"},
	} {
		for _, w := range want {
			if !strings.Contains(got[i+1], w) {
				t.Errorf("line %q lacks %q", got[i+1], w)
			}
		}
	}
	all := strings.Join(got, "\n")
	for _, secret := range []string{restToken, "wrong-token", "/v1/refused"} {
		if strings.Contains(all, secret) {
			t.Errorf("stderr holds %q: %q", secret, all)
		}
	}
}

func TestLogRequests(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    string
	}{
		{"body without a status", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "hel")
			_, _ = io.WriteString(w, "lo")
		}, "status=200 bytes=5 "},
		{"no answer of its own", func(http.ResponseWriter, *http.Request) {}, "status=200 bytes=0 "},
		{"informational status first", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusNoContent)
		}, "status=204 bytes=0 "},
		{"aborted", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "cut")
			panic(http.ErrAbortHandler)
		}, "status=200 bytes=3 "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var log strings.Builder
			logger := slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
			func() {
				defer func() { _ = recover() }()
				r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody)
				logRequests(logger, tt.handler).ServeHTTP(httptest.NewRecorder(), r)
			}()
			if strings.Count(log.String(), "\n") != 1 || !strings.Contains(log.String(), tt.want) {
				t.Errorf("log %q, want one line with %q", log.String(), tt.want)
			}
		})
	}
}

// TestLogRequestsKeepsFlush guards the empty lines that keep a long listing
// alive: the handler flushes them through a ResponseController.
func TestLogRequestsKeepsFlush(t *testing.T) {
	rec := httptest.NewRecorder()
	h := logRequests(slog.New(slog.DiscardHandler), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
	}))
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x", http.NoBody))
	if !rec.Flushed {
		t.Error("the flush did not reach the connection")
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

// openPut starts a PUT of keys/a whose body stays open until close is called,
// and waits until the server holds a temp file for it. wait returns the status
// of the answer, or the error of the request.
func openPut(t *testing.T, url, dir string) (feed func(string), finish func(), wait func() (int, error)) {
	t.Helper()
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, url+"/v1/objects/keys/a", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+restToken)
	type result struct {
		code int
		err  error
	}
	res := make(chan result, 1)
	go func() {
		resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
		if err != nil {
			res <- result{err: err}
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		res <- result{code: resp.StatusCode}
	}()
	feed = func(s string) {
		t.Helper()
		if _, err := io.WriteString(pw, s); err != nil {
			t.Fatal(err)
		}
	}
	feed("first half, ")
	for range 500 {
		if len(tempFiles(t, dir)) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(tempFiles(t, dir)) == 0 {
		t.Fatal("the server holds no temp file within 5 s")
	}
	return feed, func() { pw.Close() }, func() (int, error) {
		select {
		case r := <-res:
			return r.code, r.err
		case <-time.After(10 * time.Second):
			t.Fatal("no answer within 10 s")
			return 0, nil
		}
	}
}

// tempFiles lists the .ark-tmp-* files under dir.
func tempFiles(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), ".ark-tmp-") {
			found = append(found, p)
		}
		return nil
	})
	return found
}

// waitRefused waits until the server at url takes no new connection.
func waitRefused(t *testing.T, url string) {
	t.Helper()
	addr := strings.TrimPrefix(url, "http://")
	for range 500 {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return
		}
		c.Close()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the server still takes connections after 5 s")
}

// TestServeStopFinishesAPut sends the first signal in the middle of an upload:
// no new connection, the upload is stored and answered, exit 0.
func TestServeStopFinishesAPut(t *testing.T) {
	t.Setenv("ARK_REST_TOKEN", restToken)
	dir := t.TempDir()
	p := startServe(t, dir, "--listen", "127.0.0.1:0")
	feed, finish, wait := openPut(t, p.url, dir)
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitRefused(t, p.url)
	feed("second half")
	finish()
	if code, err := wait(); err != nil || code != http.StatusNoContent && code != http.StatusOK {
		t.Fatalf("the upload answered %d, %v", code, err)
	}
	if code := p.exit(t); code != 0 {
		t.Errorf("exit %d, want 0", code)
	}
	const want = "first half, second half"
	if got, err := os.ReadFile(filepath.Join(dir, "keys", "a")); err != nil || string(got) != want {
		t.Errorf("stored %q, %v", got, err)
	}
	if left := tempFiles(t, dir); len(left) > 0 {
		t.Errorf("temp files left: %v", left)
	}
}

// TestServeStopCutsAfterTheTimeout leaves an upload open past the stop
// timeout: it is cut, no temp file stays and the exit code is 1.
func TestServeStopCutsAfterTheTimeout(t *testing.T) {
	t.Setenv("ARK_REST_TOKEN", restToken)
	t.Setenv(envServeStop, "300ms")
	dir := t.TempDir()
	p := startServe(t, dir, "--listen", "127.0.0.1:0")
	_, finish, wait := openPut(t, p.url, dir)
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := p.exit(t); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	// The client's transport keeps writing until the body ends.
	finish()
	if code, err := wait(); err == nil && code < 400 {
		t.Errorf("the cut upload answered %d", code)
	}
	if left := tempFiles(t, dir); len(left) > 0 {
		t.Errorf("temp files left: %v", left)
	}
	if _, err := os.Stat(filepath.Join(dir, "keys", "a")); err == nil {
		t.Error("the cut upload was stored")
	}
	if got := strings.Join(p.stderr(), "\n"); !strings.Contains(got, "1 requests cut after 300ms") {
		t.Errorf("stderr %q does not name the cut", got)
	}
}

// TestServeStopLeavesAHungHandler has a handler hang in the open of a fifo that
// nobody writes to, as on a disk that does not answer: the cut does not reach
// it, and the process ends with a message all the same.
func TestServeStopLeavesAHungHandler(t *testing.T) {
	t.Setenv("ARK_REST_TOKEN", restToken)
	t.Setenv(envServeStop, "300ms")
	t.Setenv(envServeCut, "200ms")
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "keys"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "keys", "a"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := startServe(t, dir, "--listen", "127.0.0.1:0")
	conn, err := net.Dial("tcp", strings.TrimPrefix(p.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const req = "GET /v1/objects/keys/a HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer " + restToken + "\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	// Nothing shows from outside that the handler has got to the open.
	time.Sleep(200 * time.Millisecond)
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		t.Fatal("still running 10 s after the signal")
	}
	if code := p.exit(t); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	const want = "1 requests cut after 300ms, 1 still running 200ms later"
	if got := strings.Join(p.stderr(), "\n"); !strings.Contains(got, want) {
		t.Errorf("stderr %q does not name the handler left behind", got)
	}
}

// TestServeSecondSignalEndsAtOnce kills a server that waits for an open upload.
func TestServeSecondSignalEndsAtOnce(t *testing.T) {
	t.Setenv("ARK_REST_TOKEN", restToken)
	dir := t.TempDir()
	p := startServe(t, dir, "--listen", "127.0.0.1:0")
	openPut(t, p.url, dir)
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitRefused(t, p.url)
	// A signal that arrives before the first one has been taken off the
	// notification is lost, so repeat it.
	deadline := time.After(5 * time.Second)
wait:
	for {
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
			break wait
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			t.Fatal("still running 5 s after the second signal")
		}
	}
	if code := p.exit(t); code != -1 {
		t.Errorf("exit %d, want the signal", code)
	}
}

// TestServeRestartInABackup stops and restarts ark serve on its address while a
// backup runs; the backup finishes and the repository checks.
func TestServeRestartInABackup(t *testing.T) {
	bin := buildArk(t)
	t.Setenv("ARK_REST_TOKEN", restToken)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := l.Addr().String()
	l.Close()
	repo := t.TempDir()
	p := startServe(t, repo, "--listen", listen)
	loc := "rest:" + p.url
	ark := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), bin, append([]string{"-q", "-r", loc}, args...)...)
		cmd.Env = append(os.Environ(), "ARK_PASSWORD=restart-password", "ARK_INSECURE_NO_PASSWORD=")
		return cmd
	}
	if out, err := ark("init").CombinedOutput(); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	src := t.TempDir()
	for i := range 4 {
		name := filepath.Join(src, "big"+string(rune('a'+i)))
		if err := os.WriteFile(name, []byte(randomBytes(t, 16<<20)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	backup := ark("backup", src)
	var out strings.Builder
	backup.Stdout, backup.Stderr = &out, &out
	if err := backup.Start(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- backup.Wait() }()
	for range 2 {
		for range 500 {
			if e, _ := os.ReadDir(filepath.Join(repo, "datapacks")); len(e) > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if code := p.exit(t); code != 0 {
			t.Fatalf("serve exit %d, want 0", code)
		}
		p = startServe(t, repo, "--listen", listen)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("backup: %v\n%s", err, out.String())
		}
	case <-time.After(2 * time.Minute):
		t.Fatalf("backup did not finish\n%s", out.String())
	}
	if out, err := ark("check").CombinedOutput(); err != nil {
		t.Fatalf("check: %v\n%s", err, out)
	}
	if left := tempFiles(t, repo); len(left) > 0 {
		t.Errorf("temp files left: %v", left)
	}
}
