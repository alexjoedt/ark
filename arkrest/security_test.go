package arkrest_test

import (
	"bytes"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
	"github.com/alexjoedt/ark/arkmem"
	"github.com/alexjoedt/ark/arkrest"
)

// tap records every byte its connections carry, in both directions.
type tap struct {
	net.Listener
	mu   sync.Mutex
	wire bytes.Buffer
}

func (l *tap) record(p []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.wire.Write(p)
}

func (l *tap) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	return tapConn{c, l}, err
}

type tapConn struct {
	net.Conn
	tap *tap
}

func (c tapConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.tap.record(p[:n])
	return n, err
}

func (c tapConn) Write(p []byte) (int, error) {
	c.tap.record(p)
	return c.Conn.Write(p)
}

// TestPlainHTTPShowsTheTokenAndNoPlaintext backs a file up and restores it
// over plain HTTP and records what crosses the wire: the token and the object
// names do, the password, the file name and the content do not.
func TestPlainHTTPShowsTheTokenAndNoPlaintext(t *testing.T) {
	const token, password, name, content = "wire-token", "wire-password", "payroll-2026.txt", "the secret salaries"
	ctx := t.Context()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	under := arkmem.New()
	srv := httptest.NewUnstartedServer(arkrest.Handler(under))
	wire := &tap{Listener: srv.Listener}
	srv.Listener = wire
	srv.Start()
	defer srv.Close()

	b := newClient(t, arkrest.Config{BaseURL: srv.URL, Token: token})
	pw := ark.NewPassword(password)
	if err := ark.Init(ctx, b, pw); err != nil {
		t.Fatal(err)
	}
	repo, err := ark.Open(ctx, b, pw)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	snap, err := arkfs.Backup(ctx, repo, src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := arkfs.Restore(ctx, repo, snap.ID, t.TempDir()); err != nil {
		t.Fatal(err)
	}

	stored := objects(t, under)
	wire.mu.Lock()
	defer wire.mu.Unlock()
	got := wire.wire.String()
	if !strings.Contains(got, "Authorization: Bearer "+token) {
		t.Error("the token is not on the wire")
	}
	for object := range stored {
		if !strings.Contains(got, object) {
			t.Errorf("%s is not on the wire", object)
		}
	}
	for _, secret := range []string{password, name, content, src} {
		if strings.Contains(got, secret) {
			t.Errorf("%q is on the wire", secret)
		}
	}
}

// TestUntrustedServerCertificateGetsNoToken serves TLS with a certificate no
// system root signs: every call fails before a request, and with it the token,
// is sent.
func TestUntrustedServerCertificateGetsNoToken(t *testing.T) {
	var reached atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	srv.StartTLS()
	defer srv.Close()

	b := newClient(t, arkrest.Config{BaseURL: srv.URL, Token: "token"})
	for method, err := range calls(t.Context(), b) {
		if err == nil || !strings.Contains(err.Error(), "certificate") {
			t.Errorf("%s = %v, want a certificate error", method, err)
		}
	}
	if n := reached.Load(); n != 0 {
		t.Errorf("%d requests reached the server", n)
	}
}
