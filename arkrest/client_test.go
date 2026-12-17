package arkrest_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkmem"
	"github.com/alexjoedt/ark/arkrest"
	"github.com/alexjoedt/ark/arktest"
)

// served returns the backends the handler is tested over.
var served = map[string]func(t *testing.T) ark.Backend{
	"arkmem": func(*testing.T) ark.Backend { return arkmem.New() },
	"arklocal": func(t *testing.T) ark.Backend {
		t.Helper()
		b, err := arklocal.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return b
	},
}

func newClient(t *testing.T, cfg arkrest.Config) *arkrest.Backend {
	t.Helper()
	b, err := arkrest.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// serve returns the URL of a server that answers with h until the test ends.
func serve(t *testing.T, h http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestConformance(t *testing.T) {
	for name, backend := range served {
		for prefix, mount := range mounts {
			t.Run(name+prefix, func(t *testing.T) {
				arktest.RunBackendTests(t, func(t *testing.T) ark.Backend {
					url := serve(t, mount(arkrest.Handler(backend(t))))
					return newClient(t, arkrest.Config{BaseURL: url + prefix + "/"})
				})
			})
		}
	}
}

// clientCertificate returns a self-signed certificate and a pool that holds it.
func clientCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func TestConformanceMutualTLS(t *testing.T) {
	cert, clients := clientCertificate(t)
	start := func(t *testing.T) (url string, servers *x509.CertPool) {
		t.Helper()
		srv := httptest.NewUnstartedServer(arkrest.Handler(arkmem.New()))
		srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients}
		srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, 0) // the refused handshake
		srv.StartTLS()
		t.Cleanup(srv.Close)
		servers = x509.NewCertPool()
		servers.AddCert(srv.Certificate())
		return srv.URL, servers
	}
	client := func(t *testing.T, config *tls.Config) *http.Client {
		t.Helper()
		transport := &http.Transport{TLSClientConfig: config}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Transport: transport}
	}

	arktest.RunBackendTests(t, func(t *testing.T) ark.Backend {
		url, servers := start(t)
		return newClient(t, arkrest.Config{
			BaseURL: url,
			Client:  client(t, &tls.Config{RootCAs: servers, Certificates: []tls.Certificate{cert}}),
		})
	})

	url, servers := start(t)
	b := newClient(t, arkrest.Config{BaseURL: url, Client: client(t, &tls.Config{RootCAs: servers})})
	if err := b.Sync(t.Context()); err == nil {
		t.Error("a client without a certificate got through")
	}
}

// objects reads every object of b.
func objects(t *testing.T, b ark.Backend) map[string]string {
	t.Helper()
	got := map[string]string{}
	for typ := ark.ConfigFile; typ <= ark.LostPackFile; typ++ {
		err := b.List(t.Context(), typ, func(info ark.BlobInfo) error {
			content, err := read(b, ark.Handle{Type: typ, Name: info.Name})
			if err == nil && int64(len(content)) != info.Size {
				err = fmt.Errorf("%s/%s lists %d bytes and holds %d", typ, info.Name, info.Size, len(content))
			}
			got[typ.String()+"/"+info.Name] = content
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return got
}

func TestRepositoryThroughTheClient(t *testing.T) {
	ctx := t.Context()
	src := t.TempDir()
	random := mrand.NewChaCha8([32]byte{1})
	write := func(name string, size int) {
		t.Helper()
		content := make([]byte, size)
		_, _ = random.Read(content)
		if err := os.WriteFile(filepath.Join(src, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("stays", 1<<20)
	write("empty", 0)

	for name, backend := range served {
		t.Run(name, func(t *testing.T) {
			under := backend(t)
			b := newClient(t, arkrest.Config{BaseURL: serve(t, arkrest.Handler(under))})
			if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
				t.Fatal(err)
			}
			repo, err := ark.Open(ctx, b, ark.NoPassword())
			if err != nil {
				t.Fatal(err)
			}
			var snap *ark.Snapshot
			for range 2 {
				write("changes", 3<<20)
				if snap, err = arkfs.Backup(ctx, repo, src); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := repo.Forget(ctx, ark.ForgetPolicy{KeepLast: 1}, ark.SnapshotFilter{}); err != nil {
				t.Fatal(err)
			}
			pruned, err := repo.Prune(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if pruned.PacksDeleted == 0 {
				t.Error("prune deleted no pack")
			}
			if got, want := objects(t, b), objects(t, under); len(want) == 0 || !maps.Equal(got, want) {
				t.Errorf("the client has %d objects, the served backend %d, or their bytes differ", len(got), len(want))
			}

			direct, err := ark.Open(ctx, under, ark.NoPassword())
			if err != nil {
				t.Fatal(err)
			}
			for name, repo := range map[string]*ark.Repository{"client": repo, "served backend": direct} {
				res, err := repo.Check(ctx, ark.WithCheckReadPacks())
				if err != nil {
					t.Fatalf("check on the %s: %v", name, err)
				}
				if len(res.Errors)+len(res.Unread)+len(res.Warnings) != 0 {
					t.Errorf("check on the %s: %+v", name, res)
				}
				dest := filepath.Join(t.TempDir(), "restored")
				if _, err := arkfs.Restore(ctx, repo, snap.ID, dest); err != nil {
					t.Fatalf("restore from the %s: %v", name, err)
				}
				for _, file := range []string{"stays", "empty", "changes"} {
					want, err := os.ReadFile(filepath.Join(src, file))
					if err != nil {
						t.Fatal(err)
					}
					if got, err := os.ReadFile(filepath.Join(dest, file)); err != nil || !bytes.Equal(got, want) {
						t.Errorf("%s from the %s differs: %v", file, name, err)
					}
				}
			}
			// Close of a repository closes its backend.
			if err := repo.Close(); err != nil {
				t.Error(err)
			}
			if err := direct.Close(); err != nil {
				t.Error(err)
			}
		})
	}
}

// syncBackend runs its own Sync on a served backend.
type syncBackend struct {
	ark.Backend
	sync func() error
}

func (b syncBackend) Sync(context.Context) error { return b.sync() }

func TestClientSyncWaitsForTheServedBackend(t *testing.T) {
	for _, want := range []error{nil, errors.New("disk is gone")} {
		t.Run(fmt.Sprint(want), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			b := newClient(t, arkrest.Config{BaseURL: serve(t, arkrest.Handler(syncBackend{sync: func() error {
				close(entered)
				<-release
				return want
			}}))})
			got := make(chan error, 1)
			go func() { got <- b.Sync(t.Context()) }()
			<-entered
			select {
			case err := <-got:
				t.Errorf("Sync returned %v before the served backend did", err)
			case <-time.After(100 * time.Millisecond):
			}
			close(release)
			if err := <-got; (err != nil) != (want != nil) {
				t.Errorf("Sync = %v, served backend returned %v", err, want)
			}
		})
	}
}

// calls runs every method of b that sends a request.
func calls(ctx context.Context, b ark.Backend) map[string]error {
	h := ark.Handle{Type: ark.KeyFile, Name: "a"}
	errs := map[string]error{
		"Put":    b.Put(ctx, h, strings.NewReader("content")),
		"Delete": b.Delete(ctx, h),
		"Sync":   b.Sync(ctx),
		"List":   b.List(ctx, h.Type, func(ark.BlobInfo) error { return nil }),
	}
	_, errs["Get"] = b.Get(ctx, h)
	_, errs["GetRange"] = b.GetRange(ctx, h, 0, 1)
	_, errs["Exists"] = b.Exists(ctx, h)
	_, errs["Stat"] = b.Stat(ctx, h)
	return errs
}

func TestClientToken(t *testing.T) {
	const token = "s3cret-token"
	var requests, foreign, withToken atomic.Int64
	count := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.Header.Get("Authorization") == "Bearer "+token {
				withToken.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	}
	other := serve(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { foreign.Add(1) }))
	status := func(code int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Ark-Rest", "1")
			w.Header().Set("Location", other+r.URL.Path)
			w.WriteHeader(code)
		})
	}

	for name, h := range map[string]http.Handler{
		"served":       arkrest.Handler(arkmem.New()),
		"broken":       http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
		"refused":      status(401),
		"redirect 302": status(302),
		"redirect 307": status(307),
	} {
		t.Run(name, func(t *testing.T) {
			// A policy that follows everything, with the header the caller's
			// own code would add again on another host.
			followed := &http.Client{CheckRedirect: func(next *http.Request, via []*http.Request) error {
				next.Header = via[0].Header.Clone()
				return nil
			}}
			for _, client := range []*http.Client{nil, followed} {
				requests.Store(0)
				withToken.Store(0)
				b := newClient(t, arkrest.Config{BaseURL: serve(t, count(h)), Client: client, Token: token})
				for method, err := range calls(t.Context(), b) {
					if err == nil && name != "served" {
						t.Errorf("%s gave no error", method)
					}
					if err != nil && strings.Contains(fmt.Sprintf("%v %+v", err, err), token) {
						t.Errorf("%s names the token: %v", method, err)
					}
				}
				if n := requests.Load(); n == 0 || withToken.Load() != n {
					t.Errorf("%d of %d requests carried the token", withToken.Load(), n)
				}
			}
		})
	}
	if n := foreign.Load(); n != 0 {
		t.Errorf("%d requests went to another host", n)
	}
}

func TestClientRequestHeader(t *testing.T) {
	h := arkrest.Handler(arkmem.New())
	b := newClient(t, arkrest.Config{BaseURL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Authorization"]; ok {
			t.Error("the request has an Authorization header without a token")
		}
		if got := r.Header.Get("Accept-Encoding"); got != "identity" {
			t.Errorf("Accept-Encoding %q lets a proxy drop the length of an object", got)
		}
		h.ServeHTTP(w, r)
	}))})
	if err := b.Sync(t.Context()); err != nil {
		t.Error(err)
	}
}

// TestClientTrustsOnlyMarkedAnswers runs every method against a server that is
// not the handler.
func TestClientTrustsOnlyMarkedAnswers(t *testing.T) {
	for _, status := range []int{200, 204, 206, 404} {
		b := newClient(t, arkrest.Config{BaseURL: serve(t, http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Ark-Rest-Error", "not_found")
				w.WriteHeader(status)
			}))})
		for method, err := range calls(t.Context(), b) {
			if err == nil || errors.Is(err, ark.ErrObjectNotFound) {
				t.Errorf("%s answered with a foreign %d = %v", method, status, err)
			}
		}
	}
}

// TestClientCutAnswerIsNoShortObject breaks the connection within the header
// and within the body. [io.ErrUnexpectedEOF] from GetRange would read as a
// damaged pack.
func TestClientCutAnswerIsNoShortObject(t *testing.T) {
	for name, answer := range map[string]string{
		"header": "HTTP/1.1 206 Partial Content\r\nArk-Re",
		"body":   "HTTP/1.1 206 Partial Content\r\nArk-Rest: 1\r\nContent-Length: 10\r\n\r\nhalf",
	} {
		b := newClient(t, arkrest.Config{BaseURL: serve(t, http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				_, _ = io.WriteString(conn, answer)
			}))})
		_, err := b.GetRange(t.Context(), ark.Handle{Type: ark.DataPackFile, Name: "ab"}, 0, 10)
		if err == nil || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			t.Errorf("GetRange cut in the %s = %v", name, err)
		}
	}
}

// TestClientRepeatsOnAClosedPooledConnection has a server that closes each
// connection at its second request, as one does whose idle timeout runs out
// just then.
func TestClientRepeatsOnAClosedPooledConnection(t *testing.T) {
	var seen sync.Map
	var closed atomic.Int64
	h := arkrest.Handler(arkmem.New())
	b := newClient(t, arkrest.Config{BaseURL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Idempotency-Key"]; ok {
			t.Error("the Idempotency-Key entry went over the wire")
		}
		if _, again := seen.LoadOrStore(r.RemoteAddr, true); again {
			_, _ = io.Copy(io.Discard, r.Body)
			closed.Add(1)
			panic(http.ErrAbortHandler)
		}
		h.ServeHTTP(w, r)
	}))})
	obj := ark.Handle{Type: ark.DataPackFile, Name: "ab"}
	for range 2 {
		if err := b.Put(t.Context(), obj, strings.NewReader("content")); err != nil {
			t.Error(err)
		}
		if err := b.Sync(t.Context()); err != nil {
			t.Error(err)
		}
		if got, err := read(b, obj); err != nil || got != "content" {
			t.Errorf("Get = %q, %v", got, err)
		}
		if err := b.Delete(t.Context(), obj); err != nil {
			t.Error(err)
		}
	}
	if closed.Load() == 0 {
		t.Error("no request met a closed connection")
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestClientWaitsForAChangeAfterACancel checks that a Put or Delete cut off by
// its context returns only with the answer of the server, for a limited time.
func TestClientWaitsForAChangeAfterACancel(t *testing.T) {
	obj := ark.Handle{Type: ark.LockFile, Name: "a"}
	calls := map[string]func(context.Context, ark.Backend) error{
		"Put":    func(ctx context.Context, b ark.Backend) error { return b.Put(ctx, obj, strings.NewReader("x")) },
		"Delete": func(ctx context.Context, b ark.Backend) error { return b.Delete(ctx, obj) },
		"Sync":   func(ctx context.Context, b ark.Backend) error { return b.Sync(ctx) },
	}
	for _, c := range []struct {
		call          string
		answer, waits time.Duration
		err           error
	}{
		{"Put", 4 * time.Second, 4 * time.Second, nil},
		{"Delete", 4 * time.Second, 4 * time.Second, nil},
		{"Put", time.Hour, 11 * time.Second, context.DeadlineExceeded},
		{"Delete", time.Hour, 11 * time.Second, context.DeadlineExceeded},
		{"Sync", time.Hour, time.Second, context.DeadlineExceeded},
	} {
		t.Run(fmt.Sprint(c.call, " answered after ", c.answer), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newClient(t, arkrest.Config{BaseURL: "http://host", Client: &http.Client{
					Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
						select {
						case <-r.Context().Done():
							return nil, context.Cause(r.Context())
						case <-time.After(c.answer):
						}
						return &http.Response{
							StatusCode: http.StatusNoContent,
							Header:     http.Header{"Ark-Rest": {"1"}},
							Body:       http.NoBody,
						}, nil
					}),
				}})
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				start := time.Now()
				err := calls[c.call](ctx, b)
				if !errors.Is(err, c.err) || errors.Is(err, context.Canceled) {
					t.Errorf("error %v, want %v", err, c.err)
				}
				if got := time.Since(start); got != c.waits {
					t.Errorf("returned after %v, want %v", got, c.waits)
				}
			})
		})
	}
}

// endless is the body of an answer that never ends.
type endless struct{ read int64 }

func (e *endless) Read(p []byte) (int, error) {
	e.read += int64(len(p))
	return len(p), nil
}

func (*endless) Close() error { return nil }

func TestClientBoundsAnAnswer(t *testing.T) {
	ctx := t.Context()
	get := func(typ ark.HandleType) func(ark.Backend) error {
		return func(b ark.Backend) error { _, err := b.Get(ctx, ark.Handle{Type: typ, Name: "a"}); return err }
	}
	for name, c := range map[string]struct {
		status int
		limit  int64
		call   func(ark.Backend) error
	}{
		"config":   {http.StatusOK, 1 << 20, get(ark.ConfigFile)},
		"key":      {http.StatusOK, 1 << 20, get(ark.KeyFile)},
		"lock":     {http.StatusOK, 1 << 20, get(ark.LockFile)},
		"snapshot": {http.StatusOK, 8 << 20, get(ark.SnapshotFile)},
		"index":    {http.StatusOK, 128 << 20, get(ark.DataIndexFile)},
		"key list": {http.StatusOK, 1 << 20, func(b ark.Backend) error {
			return b.List(ctx, ark.KeyFile, func(ark.BlobInfo) error { return nil })
		}},
		"range": {http.StatusPartialContent, 10, func(b ark.Backend) error {
			_, err := b.GetRange(ctx, ark.Handle{Type: ark.DataPackFile, Name: "a"}, 0, 10)
			return err
		}},
	} {
		for _, length := range []int64{-1, c.limit + 1} {
			body := &endless{}
			b := newClient(t, arkrest.Config{BaseURL: "http://host", Client: &http.Client{
				Transport: roundTripper(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: c.status, Header: http.Header{"Ark-Rest": {"1"}}, Body: body, ContentLength: length,
					}, nil
				}),
			}})
			if err := c.call(b); err == nil {
				t.Errorf("%s: an endless answer of length %d gave no error", name, length)
			}
			if body.read > c.limit+1 || length > 0 && body.read != 0 {
				t.Errorf("%s: read %d bytes of an answer of length %d", name, body.read, length)
			}
		}
	}
}

// connections counts the connections of a server by state.
type connections struct {
	mu     sync.Mutex
	opened int
	closed int
}

func (c *connections) track(_ net.Conn, s http.ConnState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch s {
	case http.StateNew:
		c.opened++
	case http.StateClosed:
		c.closed++
	case http.StateActive, http.StateIdle, http.StateHijacked:
	}
}

func (c *connections) counts() (opened, closed int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.opened, c.closed
}

func TestClientConnections(t *testing.T) {
	const workers = 64
	transport := &http.Transport{MaxIdleConnsPerHost: workers}
	defer transport.CloseIdleConnections()
	for name, client := range map[string]*http.Client{"own": nil, "caller's": {Transport: transport}} {
		t.Run(name, func(t *testing.T) {
			// Every request of a round waits for the others, so each of them
			// has a connection of its own.
			var round atomic.Pointer[sync.WaitGroup]
			var conns connections
			srv := httptest.NewUnstartedServer(arkrest.Handler(syncBackend{sync: func() error {
				wg := round.Load()
				wg.Done()
				wg.Wait()
				return nil
			}}))
			srv.Config.ConnState = conns.track
			srv.Start()
			defer srv.Close()

			b := newClient(t, arkrest.Config{BaseURL: srv.URL, Client: client})
			for range 3 {
				var wg, done sync.WaitGroup
				wg.Add(workers)
				round.Store(&wg)
				for range workers {
					done.Go(func() {
						if err := b.Sync(t.Context()); err != nil {
							t.Error(err)
						}
					})
				}
				done.Wait()
			}
			opened, _ := conns.counts()
			if opened >= 2*workers {
				t.Errorf("%d connections for three rounds of %d requests", opened, workers)
			}

			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			if client != nil {
				time.Sleep(50 * time.Millisecond)
				if _, closed := conns.counts(); closed != 0 {
					t.Errorf("Close closed %d connections of the caller's client", closed)
				}
				return
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				opened, closed := conns.counts()
				if closed == opened {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("%d of %d connections closed after Close", closed, opened)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestNew(t *testing.T) {
	const secret = "s3cret"
	for _, url := range []string{
		"", "host", "ftp://host", "http://", "http:///path", "http://:8000", "host:8000",
		"http://u:" + secret + "@host", "http://" + secret + "@host", "http://u:" + secret + "%@host",
		"http://host/?" + secret, "http://host?", "http://host/#" + secret, "http://host#", "http://host:" + secret,
	} {
		if _, err := arkrest.New(arkrest.Config{BaseURL: url}); err == nil {
			t.Errorf("New accepted %q", url)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("New echoes the URL: %v", err)
		}
	}
	for _, token := range []string{secret + "\n", secret + " x", secret + "\x00", secret + "ä"} {
		_, err := arkrest.New(arkrest.Config{BaseURL: "http://host", Token: token})
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("New with token %q = %v", token, err)
		}
	}

	var zone string
	b := newClient(t, arkrest.Config{BaseURL: "http://[fe80::1%25eth0]:8000/a%2Fb/", Client: &http.Client{
		Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			zone = r.URL.Host + r.URL.EscapedPath()
			return nil, errors.New("no network")
		}),
	}})
	if err := b.Sync(t.Context()); err == nil || zone != "[fe80::1%eth0]:8000/a%2Fb/v1/sync" {
		t.Errorf("a base URL with a zone sent a request to %q: %v", zone, err)
	}

	called := false
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { called = true; return nil }}
	newClient(t, arkrest.Config{BaseURL: "https://host:8000/a/b", Client: client})
	if err := client.CheckRedirect(nil, nil); err != nil || !called {
		t.Error("New changed the caller's client")
	}
}
