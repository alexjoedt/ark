package arkrest_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arklocal"
	"github.com/alexjoedt/ark/arkmem"
	"github.com/alexjoedt/ark/arkrest"
)

const endLine = `{"end":true}` + "\n"

// mounts serve h at the root and below a path prefix.
var mounts = map[string]func(h http.Handler) http.Handler{
	"": func(h http.Handler) http.Handler { return h },
	"/repos/one": func(h http.Handler) http.Handler {
		return http.StripPrefix("/repos/one", h)
	},
}

type answer struct {
	status int
	header http.Header
	body   string
}

// send makes one request and follows no redirect.
func send(t *testing.T, method, url, rng, body string) answer {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: body: %v", method, url, err)
	}
	return answer{resp.StatusCode, resp.Header, string(got)}
}

func put(t *testing.T, b ark.Backend, typ ark.HandleType, name, content string) {
	t.Helper()
	if err := b.Put(t.Context(), ark.Handle{Type: typ, Name: name}, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
}

func TestHandlerRoutes(t *testing.T) {
	const object = "/v1/objects/snapshots/one"
	tests := []struct {
		method, path, rng, body string
		status                  int
		code, want              string
		header                  map[string]string
	}{
		{method: "GET", path: object, status: 200, want: "content", header: map[string]string{"Content-Length": "7"}},
		{
			method: "GET",
			path:   "/v1/objects/lostpacks/empty",
			status: 200,
			header: map[string]string{"Content-Length": "0"},
		},
		{method: "GET", path: "/v1/objects/keys/a%20b%25", status: 200, want: "escaped"},
		{method: "HEAD", path: object, status: 200, header: map[string]string{"Content-Length": "7"}},
		{method: "PUT", path: object, body: "new", status: 204},
		{method: "PUT", path: "/v1/objects/locks/new", body: "", status: 204},
		{method: "DELETE", path: object, status: 204},
		{method: "DELETE", path: "/v1/objects/keys/gone", status: 204},
		{method: "POST", path: "/v1/sync", status: 204},
		{method: "DELETE", path: "/v1/leftovers/temp", status: 501, code: "unsupported"},
		{method: "GET", path: "/v1/leftovers/aside", status: 501, code: "unsupported"},
		{method: "GET", path: "/v1/empty", status: 501, code: "unsupported"},
		{method: "POST", path: "/v1/empty", status: 405, code: "bad_method"},
		{method: "GET", path: "/v1/leftovers/temp", status: 405, code: "bad_method"},
		{method: "POST", path: "/v1/leftovers/aside", status: 405, code: "bad_method"},
		{method: "GET", path: "/v1/objects/treepacks", status: 200, want: endLine},
		{
			method: "GET", path: "/v1/objects/snapshots", status: 200,
			want: `{"name":"one","size":7}` + "\n" + endLine,
		},

		{
			method: "GET", path: object, rng: "bytes=1-3", status: 206, want: "ont",
			header: map[string]string{"Content-Range": "bytes 1-3/*", "Content-Length": "3"},
		},
		{method: "GET", path: object, rng: "bytes=0-6", status: 206, want: "content"},
		{method: "GET", path: object, rng: "bytes=5-7", status: 416, code: "short_object"},
		{method: "GET", path: object, rng: "bytes=7-7", status: 416, code: "short_object"},
		{method: "GET", path: object, rng: "bytes=1-9223372036854775807", status: 416, code: "short_object"},
		{method: "GET", path: "/v1/objects/keys/gone", rng: "bytes=0-1", status: 404, code: "not_found"},
		{method: "GET", path: object, rng: "bytes=0-9223372036854775807", status: 400, code: "bad_request"},
		{method: "GET", path: object, rng: "bytes=3-1", status: 400, code: "bad_request"},
		{method: "GET", path: object, rng: "bytes=3-", status: 400, code: "bad_request"},
		{method: "GET", path: object, rng: "bytes=-3", status: 400, code: "bad_request"},
		{method: "GET", path: object, rng: "bytes=0-1,3-4", status: 400, code: "bad_request"},
		{method: "GET", path: object, rng: "bytes=+0-1", status: 400, code: "bad_request"},
		{method: "GET", path: object, rng: "lines=0-1", status: 400, code: "bad_request"},

		{method: "GET", path: "/v1/objects/keys/gone", status: 404, code: "not_found"},
		{method: "HEAD", path: "/v1/objects/keys/gone", status: 404, code: "not_found"},

		{method: "GET", path: "/v1/nothing", status: 404, code: "unknown_route"},
		{method: "HEAD", path: "/v1/nothing", status: 404, code: "unknown_route"},
		{method: "GET", path: "/v1/objects", status: 404, code: "unknown_route"},
		{method: "POST", path: "/v1/sync/", status: 404, code: "unknown_route"},
		{method: "GET", path: "/v2/objects/keys", status: 404, code: "unknown_route"},
		{method: "GET", path: "/v1/../v1/objects/keys", status: 404, code: "unknown_route"},
		{method: "GET", path: "/", status: 404, code: "unknown_route"},

		{
			method: "POST", path: object, status: 405, code: "bad_method",
			header: map[string]string{"Allow": "GET, HEAD, PUT, DELETE"},
		},
		{
			method: "PUT", path: "/v1/objects/keys", status: 405, code: "bad_method",
			header: map[string]string{"Allow": "GET"},
		},
		{method: "HEAD", path: "/v1/objects/keys", status: 405, code: "bad_method"},
		{
			method: "GET", path: "/v1/sync", status: 405, code: "bad_method",
			header: map[string]string{"Allow": "POST"},
		},
	}
	for prefix, mount := range mounts {
		for _, tt := range tests {
			t.Run(strings.Join([]string{prefix, tt.method, tt.path, tt.rng}, " "), func(t *testing.T) {
				b := arkmem.New()
				put(t, b, ark.SnapshotFile, "one", "content")
				put(t, b, ark.KeyFile, "a b%", "escaped")
				put(t, b, ark.LostPackFile, "empty", "")
				srv := httptest.NewServer(mount(arkrest.Handler(b)))
				defer srv.Close()

				got := send(t, tt.method, srv.URL+prefix+tt.path, tt.rng, tt.body)
				checkAnswer(t, got, tt.status, tt.code)
				if tt.code == "" && got.body != tt.want {
					t.Errorf("body %q, want %q", got.body, tt.want)
				}
				for k, v := range tt.header {
					if got.header.Get(k) != v {
						t.Errorf("%s: %q, want %q", k, got.header.Get(k), v)
					}
				}
				if tt.status != http.StatusNoContent || !strings.HasPrefix(tt.path, "/v1/objects/") {
					return
				}
				namespace, name, _ := strings.Cut(strings.TrimPrefix(tt.path, "/v1/objects/"), "/")
				for _, typ := range []ark.HandleType{ark.SnapshotFile, ark.LockFile, ark.KeyFile} {
					if typ.String() != namespace {
						continue
					}
					stored, err := read(b, ark.Handle{Type: typ, Name: name})
					if tt.method == http.MethodDelete && !errors.Is(err, ark.ErrObjectNotFound) {
						t.Errorf("after DELETE: %q, %v", stored, err)
					}
					if tt.method == http.MethodPut && (err != nil || stored != tt.body) {
						t.Errorf("after PUT: %q, %v", stored, err)
					}
				}
			})
		}
	}
}

func read(b ark.Backend, h ark.Handle) (string, error) {
	rc, err := b.Get(context.Background(), h)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	content, err := io.ReadAll(rc)
	return string(content), err
}

// checkAnswer checks the status and the headers every answer carries.
func checkAnswer(t *testing.T, got answer, status int, code string) {
	t.Helper()
	if got.status != status {
		t.Errorf("status %d, want %d", got.status, status)
	}
	if v := got.header.Get("Ark-Rest"); v != "1" {
		t.Errorf("Ark-Rest: %q", v)
	}
	if v := got.header.Get("Ark-Rest-Error"); v != code {
		t.Errorf("Ark-Rest-Error: %q, want %q", v, code)
	}
	if code != "" && strings.Count(got.body, "\n") > 1 {
		t.Errorf("error body has more than one line: %q", got.body)
	}
}

// TestHandlerServesEveryNamespace stores one object per handle type and reads
// it back, so that a type the handler does not map shows up.
func TestHandlerServesEveryNamespace(t *testing.T) {
	b := arkmem.New()
	srv := httptest.NewServer(arkrest.Handler(b))
	defer srv.Close()
	for typ := ark.ConfigFile; typ <= ark.LostPackFile; typ++ {
		checkAnswer(t, send(t, "PUT", srv.URL+"/v1/objects/"+typ.String()+"/x", "", typ.String()), 204, "")
		if got, err := read(b, ark.Handle{Type: typ, Name: "x"}); err != nil || got != typ.String() {
			t.Errorf("%s: stored %q, %v", typ, got, err)
		}
	}
}

// TestHandlerRefusesBeforeTheBackend serves a nil backend: a call of any
// method panics and breaks the connection, which fails the request.
func TestHandlerRefusesBeforeTheBackend(t *testing.T) {
	paths := map[string]string{
		"/v1/objects/keys/":                  "invalid_name",
		"/v1/objects/keys/..":                "invalid_name",
		"/v1/objects/keys/%2E%2E":            "invalid_name",
		"/v1/objects/keys/.hidden":           "invalid_name",
		"/v1/objects/keys/a%2Fb":             "invalid_name",
		"/v1/objects/keys/..%2Fconfig":       "invalid_name",
		"/v1/objects/keys/a/b":               "invalid_name",
		"/v1/objects/keys/../config/config":  "invalid_name",
		"/v1/objects/keys//a":                "invalid_name",
		"/v1/objects/keys/a%5Cb":             "invalid_name",
		"/v1/objects/nosuch/a":               "unknown_type",
		"/v1/objects/unknown/a":              "unknown_type",
		"/v1/objects/../a":                   "unknown_type",
		"/v1/objects//a":                     "unknown_type",
		"/v1/objects/keys%2Fa/b":             "unknown_type",
		"/v1/objects/KEYS/a":                 "unknown_type",
		"/v1/objects/%2E%2E%2Fkeys%2Fa/name": "unknown_type",
	}
	for prefix, mount := range mounts {
		srv := httptest.NewServer(mount(arkrest.Handler(struct{ ark.Backend }{})))
		defer srv.Close()
		for path, code := range paths {
			for _, method := range []string{"GET", "HEAD", "PUT", "DELETE"} {
				t.Run(method+" "+prefix+path, func(t *testing.T) {
					checkAnswer(t, send(t, method, srv.URL+prefix+path, "", ""), 400, code)
				})
			}
		}
		for _, namespace := range []string{"nosuch", "unknown", "", "keys%2Fa", ".."} {
			checkAnswer(t, send(t, "GET", srv.URL+prefix+"/v1/objects/"+namespace, "", ""), 400, "unknown_type")
		}
	}
}

// putBackend runs its own Put on a served backend.
type putBackend struct {
	ark.Backend
	put func(ctx context.Context, h ark.Handle, r io.Reader) error
}

func (b putBackend) Put(ctx context.Context, h ark.Handle, r io.Reader) error {
	return b.put(ctx, h, r)
}

// TestHandlerStreamsAPut sends the second half of a body only after Put has
// read the first.
func TestHandlerStreamsAPut(t *testing.T) {
	got := make(chan string, 1)
	b := putBackend{put: func(_ context.Context, _ ark.Handle, r io.Reader) error {
		half := make([]byte, 5)
		if _, err := io.ReadFull(r, half); err != nil {
			return err
		}
		got <- string(half)
		rest, err := io.ReadAll(r)
		got <- string(rest)
		return err
	}}
	srv := httptest.NewServer(arkrest.Handler(b))
	defer srv.Close()

	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, "first")
		select {
		case half := <-got:
			if half != "first" {
				t.Errorf("Put read %q first", half)
			}
			_, _ = io.WriteString(pw, "second")
			_ = pw.Close()
		case <-time.After(10 * time.Second):
			_ = pw.CloseWithError(errors.New("Put read nothing before the body was complete"))
		}
	}()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL+"/v1/objects/keys/a", pr)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("status %d", resp.StatusCode)
	}
	if rest := <-got; rest != "second" {
		t.Errorf("Put read %q last", rest)
	}
}

// TestHandlerCutPutLeavesThePreviousObject breaks the connection in the middle
// of a body, sent with a length and in chunks.
func TestHandlerCutPutLeavesThePreviousObject(t *testing.T) {
	bodies := map[string]string{
		"length":  "Content-Length: 100\r\n\r\npartial",
		"chunked": "Transfer-Encoding: chunked\r\n\r\n7\r\npartial\r\n",
	}
	for name, body := range bodies {
		for _, previous := range []string{"", "previous"} {
			t.Run(name+" "+previous, func(t *testing.T) {
				dir := t.TempDir()
				local, err := arklocal.New(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer local.Close()
				obj := ark.Handle{Type: ark.DataPackFile, Name: "abcd"}
				if previous != "" {
					put(t, local, obj.Type, obj.Name, previous)
				}
				failed := make(chan error, 1)
				b := putBackend{local, func(ctx context.Context, h ark.Handle, r io.Reader) error {
					err := local.Put(ctx, h, r)
					failed <- err
					return err
				}}
				var log bytes.Buffer
				logger := slog.New(slog.NewTextHandler(&log, nil))
				srv := httptest.NewServer(arkrest.Handler(b, arkrest.WithLogger(logger)))

				conn, err := net.Dial("tcp", srv.Listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := fmt.Fprint(
					conn,
					"PUT /v1/objects/datapacks/abcd HTTP/1.1\r\nHost: x\r\n",
					body,
				); err != nil {
					t.Fatal(err)
				}
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-failed:
					if !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Errorf("Put of a cut body: %v, want io.ErrUnexpectedEOF", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("Put did not return")
				}
				srv.Close() // waits for the handler, which writes the log

				got, err := read(local, obj)
				if previous == "" && !errors.Is(err, ark.ErrObjectNotFound) {
					t.Errorf("got %q, %v, want no object", got, err)
				}
				if previous != "" && (err != nil || got != previous) {
					t.Errorf("got %q, %v, want the previous object", got, err)
				}
				temps, err := filepath.Glob(filepath.Join(dir, "*", "*", ".ark-tmp-*"))
				if err != nil || len(temps) > 0 {
					t.Errorf("temporary files left: %v, %v", temps, err)
				}
				if log.Len() > 0 {
					t.Errorf("a cut request is logged as a failure: %s", log.String())
				}
			})
		}
	}
}

// failing fails every call with err, a listing and a body after their start
// when midway is set.
type failing struct {
	ark.Backend
	err    error
	midway bool
}

func (b failing) Put(context.Context, ark.Handle, io.Reader) error { return b.err }
func (b failing) Delete(context.Context, ark.Handle) error         { return b.err }
func (b failing) Sync(context.Context) error                       { return b.err }

func (b failing) GetRange(context.Context, ark.Handle, int64, int64) ([]byte, error) {
	return nil, b.err
}

func (b failing) Stat(context.Context, ark.Handle) (ark.BlobInfo, error) {
	if b.midway {
		return ark.BlobInfo{Size: 4 << 20}, nil
	}
	return ark.BlobInfo{}, b.err
}

func (b failing) Get(context.Context, ark.Handle) (io.ReadCloser, error) {
	return io.NopCloser(io.MultiReader(strings.NewReader(strings.Repeat("x", 3<<20)), errReader{b.err})), nil
}

func (b failing) List(_ context.Context, _ ark.HandleType, fn func(ark.BlobInfo) error) error {
	if b.midway {
		for _, name := range []string{"one", "two"} {
			if err := fn(ark.BlobInfo{Name: name, Size: 1}); err != nil {
				return err
			}
		}
	}
	return b.err
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// TestHandlerKeepsTheBackendsErrorToItself also wraps a missing object, which
// only a read of one object may report, and a short read of the store.
func TestHandlerKeepsTheBackendsErrorToItself(t *testing.T) {
	plain := errors.New("sftp://backup@10.0.0.7/srv/vault: disk on fire")
	permanent := []error{fs.ErrPermission, syscall.EACCES, syscall.EROFS, syscall.EIO}
	requests := []struct {
		method, path, rng string
		errs              []error
	}{
		{"PUT", "/v1/objects/keys/a", "", []error{plain, ark.ErrObjectNotFound, io.ErrUnexpectedEOF}},
		{"DELETE", "/v1/objects/keys/a", "", []error{plain, ark.ErrObjectNotFound, syscall.EACCES, syscall.EROFS}},
		{"POST", "/v1/sync", "", []error{plain, ark.ErrObjectNotFound}},
		{"GET", "/v1/objects/keys", "", []error{plain, ark.ErrObjectNotFound, io.ErrUnexpectedEOF, fs.ErrPermission}},
		{"GET", "/v1/objects/keys/a", "", []error{plain, io.ErrUnexpectedEOF}},
		{"HEAD", "/v1/objects/keys/a", "", []error{plain, io.ErrUnexpectedEOF}},
		{
			"GET",
			"/v1/objects/keys/a",
			"bytes=0-1",
			[]error{plain, fs.ErrNotExist, context.Canceled, io.ErrUnexpectedEOF, syscall.EIO},
		},
	}
	type key struct{}
	for _, req := range requests {
		for _, sentinel := range req.errs {
			t.Run(strings.Join([]string{req.method, req.path, req.rng, sentinel.Error()}, " "), func(t *testing.T) {
				err := fmt.Errorf("/srv/vault/secret: %w", sentinel)
				var log bytes.Buffer
				logger := slog.New(contextHandler{slog.NewTextHandler(&log, nil), key{}})
				h := arkrest.Handler(failing{err: err}, arkrest.WithLogger(logger))
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), key{}, "host-7")))
				}))
				got := send(t, req.method, srv.URL+req.path, req.rng, "")
				srv.Close()

				if req.path == "/v1/sync" || slices.Contains(permanent, sentinel) {
					checkAnswer(t, got, 409, "permanent")
				} else {
					checkAnswer(t, got, 500, "internal")
				}
				answered := got.body + fmt.Sprint(slices.Collect(maps.Values(got.header)))
				for _, secret := range []string{"vault", "secret", "fire", "10.0.0.7", sentinel.Error()} {
					if strings.Contains(answered, secret) {
						t.Errorf("the answer holds %q: %s", secret, answered)
					}
				}
				if !strings.Contains(log.String(), err.Error()) || !strings.Contains(log.String(), "host=host-7") {
					t.Errorf("log lacks the error or the context of the request: %s", log.String())
				}
			})
		}
	}
}

// contextHandler adds the value of key to each record, as a caller's handler
// does that names the host behind a request.
type contextHandler struct {
	slog.Handler
	key any
}

func (h contextHandler) Handle(ctx context.Context, r slog.Record) error {
	r.AddAttrs(slog.Any("host", ctx.Value(h.key)))
	return h.Handler.Handle(ctx, r)
}

func TestHandlerListingThatFailsMidwayHasNoEndLine(t *testing.T) {
	for code, failure := range map[string]error{"internal": errors.New("disk on fire"), "permanent": fs.ErrPermission} {
		var log bytes.Buffer
		b := failing{err: failure, midway: true}
		srv := httptest.NewServer(arkrest.Handler(b, arkrest.WithLogger(slog.New(slog.NewTextHandler(&log, nil)))))
		got := send(t, "GET", srv.URL+"/v1/objects/keys", "", "")
		srv.Close()
		if want := `{"name":"one","size":1}` + "\n" + `{"name":"two","size":1}` + "\n" +
			`{"error":"` + code + `"}` + "\n"; got.body != want {
			t.Errorf("body %q, want %q", got.body, want)
		}
		if !strings.Contains(log.String(), failure.Error()) {
			t.Errorf("log: %s", log.String())
		}
	}
}

// TestHandlerRangeOfACutAnswerIsNoShortObject fails a range inside the object
// with the error of one past its end, as a store does whose answer was cut.
func TestHandlerRangeOfACutAnswerIsNoShortObject(t *testing.T) {
	var log bytes.Buffer
	b := failing{err: fmt.Errorf("store: %w", io.ErrUnexpectedEOF), midway: true}
	srv := httptest.NewServer(arkrest.Handler(b, arkrest.WithLogger(slog.New(slog.NewTextHandler(&log, nil)))))
	inside := send(t, "GET", srv.URL+"/v1/objects/datapacks/a", "bytes=4194302-4194303", "")
	logged := log.String()
	past := send(t, "GET", srv.URL+"/v1/objects/datapacks/a", "bytes=4194303-4194304", "")
	srv.Close()

	checkAnswer(t, inside, 500, "internal")
	if !strings.Contains(logged, "level=ERROR") {
		t.Errorf("log: %s", logged)
	}
	checkAnswer(t, past, 416, "short_object")
}

// resized reports another size for an object than Get then yields.
type resized struct {
	ark.Backend
	size int64
}

func (b resized) Stat(context.Context, ark.Handle) (ark.BlobInfo, error) {
	return ark.BlobInfo{Size: b.size}, nil
}

// TestHandlerServesASmallObjectReplacedMeanwhile covers a lock its holder
// refreshes between the read of its size and of its content.
func TestHandlerServesASmallObjectReplacedMeanwhile(t *testing.T) {
	mem := arkmem.New()
	put(t, mem, ark.LockFile, "a", "content")
	for _, size := range []int64{0, 6, 7, 8, 1 << 20, 4 << 20} {
		srv := httptest.NewServer(arkrest.Handler(resized{mem, size}))
		got := send(t, "GET", srv.URL+"/v1/objects/locks/a", "", "")
		srv.Close()
		checkAnswer(t, got, 200, "")
		if got.body != "content" || got.header.Get("Content-Length") != "7" {
			t.Errorf("size %d: body %q, Content-Length %s", size, got.body, got.header.Get("Content-Length"))
		}
	}
}

// TestHandlerBreaksOffAnIncompleteObject covers a body that fails midway and
// an object too large to hold that was replaced between the read of its size
// and of its content.
func TestHandlerBreaksOffAnIncompleteObject(t *testing.T) {
	const size = 3 << 20
	mem := arkmem.New()
	put(t, mem, ark.KeyFile, "a", strings.Repeat("x", size))
	backends := map[string]ark.Backend{
		"fails midway": failing{err: errors.New("disk on fire"), midway: true},
		"shorter":      resized{mem, size + 1},
		"longer":       resized{mem, size - 1},
		"not empty":    resized{mem, 0},
	}
	for name, b := range backends {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			srv := httptest.NewServer(arkrest.Handler(b, arkrest.WithLogger(slog.New(slog.NewTextHandler(&log, nil)))))
			resp, err := http.Get(srv.URL + "/v1/objects/keys/a")
			if err == nil {
				_, err = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			srv.Close()
			if err == nil {
				t.Error("the client read an incomplete object without an error")
			}
			if !strings.Contains(log.String(), "level=ERROR") {
				t.Errorf("log: %s", log.String())
			}
		})
	}
}

// counted counts the reads of the body of a Get, each a round trip on a
// remote backend.
type counted struct {
	ark.Backend
	reads *int
}

func (b counted) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	rc, err := b.Backend.Get(ctx, h)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{countedReader{rc, b.reads}, rc}, nil
}

type countedReader struct {
	r     io.Reader
	reads *int
}

func (r countedReader) Read(p []byte) (int, error) {
	*r.reads++
	return r.r.Read(p)
}

func TestHandlerReadsALargeObjectInLargePieces(t *testing.T) {
	content := strings.Repeat("0123456789abcdef", 1<<20)
	mem := arkmem.New()
	put(t, mem, ark.TreePackFile, "ab", content)
	reads := 0
	srv := httptest.NewServer(arkrest.Handler(counted{mem, &reads}))
	got := send(t, "GET", srv.URL+"/v1/objects/treepacks/ab", "", "")
	srv.Close()
	checkAnswer(t, got, 200, "")
	if got.body != content {
		t.Errorf("got %d other bytes, want %d", len(got.body), len(content))
	}
	if reads > 10 {
		t.Errorf("%d reads for 16 MiB, want pieces of 2 MiB", reads)
	}
}

// TestModuleRequiresOnlyArk keeps the module free of dependencies of its own.
func TestModuleRequiresOnlyArk(t *testing.T) {
	mod, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(mod)) {
		f := strings.Fields(strings.TrimPrefix(line, "require "))
		if len(f) >= 2 && strings.Contains(f[0], ".") && !strings.Contains(line, "// indirect") &&
			f[0] != "github.com/alexjoedt/ark" {
			t.Errorf("go.mod requires %s", f[0])
		}
	}
}
