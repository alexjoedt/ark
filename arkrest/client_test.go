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
	"io/fs"
	"log/slog"
	"maps"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

// newClient returns a client that hardly waits before it repeats a request.
func newClient(t *testing.T, cfg arkrest.Config) *arkrest.Backend {
	t.Helper()
	b, err := arkrest.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	arkrest.SetFirstWait(b, time.Microsecond)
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
				close(entered) // a second time panics: no failed Sync is repeated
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

// methods returns a call of every method that sends a request.
func methods(b ark.Backend) map[string]func(context.Context) error {
	h := ark.Handle{Type: ark.KeyFile, Name: "a"}
	return map[string]func(context.Context) error{
		"Put":    func(ctx context.Context) error { return b.Put(ctx, h, strings.NewReader("content")) },
		"Delete": func(ctx context.Context) error { return b.Delete(ctx, h) },
		"Sync":   b.Sync,
		"List": func(ctx context.Context) error {
			return b.List(ctx, h.Type, func(ark.BlobInfo) error { return nil })
		},
		"Get":      func(ctx context.Context) error { _, err := b.Get(ctx, h); return err },
		"GetRange": func(ctx context.Context) error { _, err := b.GetRange(ctx, h, 0, 1); return err },
		"Exists":   func(ctx context.Context) error { _, err := b.Exists(ctx, h); return err },
		"Stat":     func(ctx context.Context) error { _, err := b.Stat(ctx, h); return err },
	}
}

// calls runs the methods of b and returns their errors.
func calls(ctx context.Context, b ark.Backend) map[string]error {
	errs := map[string]error{}
	for name, call := range methods(b) {
		errs[name] = call(ctx)
	}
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

// page answers every request with the same status and body. The header comes in
// pairs of key and value.
func page(status int, body string, header ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

const loginPage = "<!DOCTYPE html><title>Sign in</title>"

// TestClientTakesNoForeignAnswer runs every method against answers that mean
// neither success nor a missing object.
func TestClientTakesNoForeignAnswer(t *testing.T) {
	type answer struct {
		handler http.Handler
		refused bool
		denied  bool   // refused by the handler itself
		names   string // what the error says besides the host of the base URL
	}
	answers := map[string]answer{
		"502 of a gateway": {handler: page(502, "<h1>Bad Gateway</h1>")},
		"404 with another code": {
			handler: page(404, "", "Ark-Rest", "1", "Ark-Rest-Error", "unknown_route"), names: "unknown_route",
		},
		"404 with a code of a later server": {
			handler: page(404, "", "Ark-Rest", "1", "Ark-Rest-Error", "not_found_yet"), names: "not_found_yet",
		},
		"404 without a code": {handler: page(404, "", "Ark-Rest", "1")},
		"403 of the handler": {
			handler: page(403, "", "Ark-Rest", "1", "Ark-Rest-Error", "refused"),
			refused: true, denied: true, names: "does not allow this operation",
		},
		"foreign 403 with the code": {
			handler: page(403, loginPage, "Ark-Rest-Error", "refused"), refused: true, names: "403",
		},
	}
	for _, status := range []int{200, 201, 204, 206, 404} {
		body := loginPage
		if status == 204 {
			body = ""
		}
		answers[fmt.Sprint("foreign ", status)] = answer{
			handler: page(status, body, "Content-Type", "text/html", "Ark-Rest-Error", "not_found"),
		}
	}
	for _, status := range []int{401, 403} {
		answers[fmt.Sprint("foreign ", status)] = answer{
			handler: page(status, loginPage), refused: true, names: strconv.Itoa(status),
		}
		answers[fmt.Sprint("marked ", status)] = answer{
			handler: page(status, "", "Ark-Rest", "1", "Ark-Rest-Error", "not_found"),
			refused: true, names: strconv.Itoa(status),
		}
	}

	for name, a := range answers {
		t.Run(name, func(t *testing.T) {
			url := serve(t, a.handler)
			b := newClient(t, arkrest.Config{BaseURL: url})
			errs := calls(t.Context(), b)
			// The answer arrives while the client still writes.
			pack := ark.Handle{Type: ark.DataPackFile, Name: "ab"}
			errs["Put of a pack"] = b.Put(t.Context(), pack, bytes.NewReader(make([]byte, 16<<20)))
			for method, err := range errs {
				checkForeign(t, method, err, strings.TrimPrefix(url, "http://"), a.names)
				if errors.Is(err, arkrest.ErrRefused) != a.refused {
					t.Errorf("%s = %v, refused must be %v", method, err, a.refused)
				}
				if errors.Is(err, fs.ErrPermission) != a.denied {
					t.Errorf("%s = %v, wrapping fs.ErrPermission must be %v", method, err, a.denied)
				}
			}
		})
	}
}

// checkForeign checks the error of a method that met no valid answer.
func checkForeign(t *testing.T, method string, err error, names ...string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s gave no error", method)
		return
	}
	for _, wrong := range []error{ark.ErrObjectNotFound, io.ErrUnexpectedEOF, io.EOF} {
		if errors.Is(err, wrong) {
			t.Errorf("%s = %v, which wraps %q", method, err, wrong)
		}
	}
	for _, name := range names {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("%s = %v, which does not name %q", method, err, name)
		}
	}
}

func TestClientFollowsNoRedirect(t *testing.T) {
	var followed atomic.Int64
	other := serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed.Add(1)
		w.Header().Set("Ark-Rest", "1")
		w.WriteHeader(http.StatusNoContent)
	}))
	for name, target := range map[string]func(host string) (location, named string){
		"other host":         func(string) (string, string) { return other + "/login?session=s3cret", other },
		"login page":         func(host string) (string, string) { return "/login", "http://" + host },
		"https on same host": func(host string) (string, string) { return "https://" + host + "/", "https://" + host },
		"broken escape": func(string) (string, string) {
			return other + "/cb%zz?session=s3cret", "an invalid address"
		},
		"broken host": func(string) (string, string) {
			return "https://user:s3cret@[login/", "an invalid address"
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, status := range []int{301, 302, 303, 307, 308} {
				for _, mark := range []string{"", "1"} {
					url := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if !strings.HasPrefix(r.URL.Path, "/v1/") {
							followed.Add(1)
						}
						location, _ := target(r.Host)
						page(status, loginPage, "Location", location, "Ark-Rest", mark)(w, r)
					}))
					host := strings.TrimPrefix(url, "http://")
					_, named := target(host)
					for method, err := range calls(t.Context(), newClient(t, arkrest.Config{BaseURL: url})) {
						checkForeign(t, method, err, host, "redirect to "+named)
						if err != nil && strings.Contains(err.Error(), "s3cret") {
							t.Errorf("%s = %v, which holds the query of the target", method, err)
						}
					}
				}
			}
		})
	}
	if n := followed.Load(); n != 0 {
		t.Errorf("%d redirects were followed", n)
	}
}

// TestClientCutAnswerIsNoShortObject sends answers that end too early or hold
// too much. [io.ErrUnexpectedEOF] from GetRange would read as a damaged pack.
func TestClientCutAnswerIsNoShortObject(t *testing.T) {
	const marked = "\r\nArk-Rest: 1\r\n"
	obj := ark.Handle{Type: ark.DataPackFile, Name: "ab"}
	get := func(ctx context.Context, b ark.Backend) error { _, err := b.Get(ctx, obj); return err }
	getRange := func(ctx context.Context, b ark.Backend) error { _, err := b.GetRange(ctx, obj, 0, 10); return err }
	list := func(ctx context.Context, b ark.Backend) error {
		return b.List(ctx, obj.Type, func(info ark.BlobInfo) error {
			t.Errorf("List handed out %v of a listing that was cut", info)
			return nil
		})
	}
	const (
		line    = `{"name":"ab","size":1}` + "\n"
		partial = "HTTP/1.1 206 Partial Content"
	)
	for name, c := range map[string]struct {
		call   func(context.Context, ark.Backend) error
		answer string
	}{
		"range, header cut":      {getRange, partial + "\r\nArk-Re"},
		"range, body cut":        {getRange, partial + marked + "Content-Length: 10\r\n\r\nhalf"},
		"range, too few bytes":   {getRange, partial + marked + "Content-Length: 4\r\n\r\nhalf"},
		"range, no length":       {getRange, "HTTP/1.0 206 Partial Content" + marked + "\r\nhalf"},
		"range, too many bytes":  {getRange, partial + marked + "Content-Length: 11\r\n\r\n0123456789a"},
		"range, many, no length": {getRange, "HTTP/1.0 206 Partial Content" + marked + "\r\n0123456789a"},
		"range, whole object":    {getRange, "HTTP/1.1 200 OK" + marked + "Content-Length: 10\r\n\r\n0123456789"},
		"get, body cut":          {get, "HTTP/1.1 200 OK" + marked + "Content-Length: 10\r\n\r\nhalf"},
		"get, no length":         {get, "HTTP/1.0 200 OK" + marked + "\r\nhalf"},
		"get, chunk cut":         {get, "HTTP/1.1 200 OK" + marked + "Transfer-Encoding: chunked\r\n\r\n4\r\nhalf\r\n"},
		"list, empty":            {list, "HTTP/1.0 200 OK" + marked + "\r\n"},
		"list, no end line":      {list, "HTTP/1.0 200 OK" + marked + "\r\n" + line},
		"list, line cut":         {list, "HTTP/1.0 200 OK" + marked + "\r\n" + line + line[:9]},
		"list, end line cut":     {list, "HTTP/1.0 200 OK" + marked + "\r\n" + line + `{"end":true`},
		"list, body cut": {
			list, "HTTP/1.1 200 OK" + marked + "Content-Length: 99\r\n\r\n" + line,
		},
	} {
		url := serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = io.WriteString(conn, c.answer)
		}))
		err := c.call(t.Context(), newClient(t, arkrest.Config{BaseURL: url}))
		checkForeign(t, name, err, strings.TrimPrefix(url, "http://"))
	}
}

// TestRepositoryAtAWrongBaseURL opens and initializes a repository where no
// handler answers. Neither may find an empty backend there.
func TestRepositoryAtAWrongBaseURL(t *testing.T) {
	ctx := t.Context()
	const prefix = "/repos/one"
	under := arkmem.New()
	var changes atomic.Int64
	count := func(next http.Handler) string {
		return serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				changes.Add(1)
			}
			next.ServeHTTP(w, r)
		}))
	}
	mounted := count(mounts[prefix](arkrest.Handler(under)))
	for name, url := range map[string]string{
		"above the mount": mounted,
		"beside it":       mounted + "/repos/two",
		"below it":        mounted + prefix + "/sub",
		"a website":       count(page(200, loginPage, "Content-Type", "text/html")),
		"a login":         count(http.RedirectHandler("/login", http.StatusFound)),
		"a refusal":       count(page(403, "")),
	} {
		b := newClient(t, arkrest.Config{BaseURL: url})
		if _, err := ark.Open(ctx, b, ark.NoPassword()); err == nil || errors.Is(err, ark.ErrNotInitialized) {
			t.Errorf("Open at %s = %v", name, err)
		}
		if err := ark.Init(ctx, b, ark.NoPassword()); err == nil || errors.Is(err, ark.ErrAlreadyInitialized) {
			t.Errorf("Init at %s = %v", name, err)
		}
	}
	if n, stored := changes.Load(), objects(t, under); n != 0 || len(stored) != 0 {
		t.Errorf("%d changing requests were sent and %d objects stored", n, len(stored))
	}
	if err := ark.Init(ctx, newClient(t, arkrest.Config{BaseURL: mounted + prefix}), ark.NoPassword()); err != nil {
		t.Errorf("Init at the right URL: %v", err)
	}
}

// TestPruneWithACutListingDeletesNothing cuts the listing of one namespace
// behind its first line, for every namespace a prune lists.
func TestPruneWithACutListingDeletesNothing(t *testing.T) {
	ctx := t.Context()
	under := arkmem.New()
	h := arkrest.Handler(under)
	var target string   // the namespace whose listing is cut, set between two prunes
	var listed sync.Map // the namespaces listed since it was set
	b := newClient(t, arkrest.Config{BaseURL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		typ, object, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/objects/"), "/")
		if r.Method == http.MethodGet && object == "" {
			listed.Store(typ, true)
		}
		if typ != target || object != "" {
			h.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		first, _, _ := strings.Cut(rec.Body.String(), "\n")
		maps.Copy(w.Header(), rec.Header())
		if first+"\n" != endLine {
			_, _ = io.WriteString(w, first+"\n")
		}
	}))})

	if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	random := mrand.NewChaCha8([32]byte{2})
	for range 4 {
		content := make([]byte, 1<<20)
		_, _ = random.Read(content)
		if err := os.WriteFile(filepath.Join(src, "file"), content, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := arkfs.Backup(ctx, repo, src); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.Forget(ctx, ark.ForgetPolicy{KeepLast: 2}, ark.SnapshotFilter{}); err != nil {
		t.Fatal(err)
	}

	before := objects(t, under)
	namespaces := []string{"locks", "snapshots", "dataindex", "treeindex", "datapacks", "treepacks"}
	for _, target = range namespaces {
		if _, err := repo.Prune(ctx); err == nil {
			t.Errorf("prune with a cut listing of %s gave no error", target)
		}
		if !maps.Equal(objects(t, under), before) {
			t.Fatalf("prune with a cut listing of %s changed the repository", target)
		}
	}

	target = ""
	listed.Clear()
	if pruned, err := repo.Prune(ctx); err != nil || pruned.PacksDeleted == 0 {
		t.Errorf("prune without a cut = %+v, %v, want packs deleted", pruned, err)
	}
	listed.Range(func(typ, _ any) bool {
		if !slices.Contains(namespaces, typ.(string)) {
			t.Errorf("prune lists %s, which was not cut", typ)
		}
		return true
	})
}

// TestClientRepeatsOnAClosedPooledConnection has a server that closes each
// connection at its second request, as one does whose idle timeout runs out
// just then.
func TestClientRepeatsOnAClosedPooledConnection(t *testing.T) {
	var seen sync.Map
	var closed atomic.Int64
	h := arkrest.Handler(arkmem.New())
	b := newClient(t, arkrest.Config{BaseURL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Idempotency-Key"]; ok && r.URL.Path != "/v1/sync" {
			t.Errorf("%s %s has an Idempotency-Key, so net/http may repeat it", r.Method, r.URL.Path)
		}
		if _, again := seen.LoadOrStore(r.RemoteAddr, true); again {
			_, _ = io.Copy(io.Discard, r.Body)
			closed.Add(1)
			panic(http.ErrAbortHandler)
		}
		h.ServeHTTP(w, r)
	}))})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	obj := ark.Handle{Type: ark.DataPackFile, Name: "ab"}
	for range 2 {
		if err := b.Put(ctx, obj, strings.NewReader("content")); err != nil {
			t.Error(err)
		}
		if err := b.Sync(ctx); err != nil {
			t.Error(err)
		}
		if got, err := read(b, obj); err != nil || got != "content" {
			t.Errorf("Get = %q, %v", got, err)
		}
		if err := b.Delete(ctx, obj); err != nil {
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

func TestOpenSendsTheTokenOfTheEnvironment(t *testing.T) {
	for _, token := range []string{"", "s3cret"} {
		t.Run(token, func(t *testing.T) {
			t.Setenv("ARK_REST_TOKEN", token)
			var got []string
			var mu sync.Mutex
			url := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				got = append(got, r.Header.Get("Authorization"))
				mu.Unlock()
				w.Header().Set("Ark-Rest", "1")
				w.WriteHeader(http.StatusNoContent)
			}))
			b, err := arkrest.Open(t.Context(), "rest:"+url+"/repo/")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = b.Close() })
			if err := b.Sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := ""
			if token != "" {
				want = "Bearer " + token
			}
			if len(got) != 1 || got[0] != want {
				t.Errorf("Authorization = %q, want %q", got, want)
			}
		})
	}
	_, err := arkrest.Open(t.Context(), "rest:https://user:secret@host")
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("Open with a password = %v, want an error without it", err)
	}
}
