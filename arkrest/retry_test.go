package arkrest_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	mrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
	"github.com/alexjoedt/ark/arkmem"
	"github.com/alexjoedt/ark/arkrest"
)

// cutAnswer passes a request to h and breaks the connection in the middle of
// the answer, or before it when it has no body.
func cutAnswer(h http.Handler, w http.ResponseWriter, r *http.Request) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if body := rec.Body.String(); body != "" {
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, body[:len(body)/2])
		_ = http.NewResponseController(w).Flush()
	}
	panic(http.ErrAbortHandler)
}

func TestBackupThroughAFaultyProxy(t *testing.T) {
	ctx := t.Context()
	under := arkmem.New()
	h := arkrest.Handler(under)
	faults := []http.HandlerFunc{
		page(http.StatusServiceUnavailable, "<h1>Service Unavailable</h1>"),
		func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		func(w http.ResponseWriter, r *http.Request) { cutAnswer(h, w, r) },
	}
	var requests atomic.Int64
	b := newClient(t, arkrest.Config{BaseURL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if n%20 != 0 {
			h.ServeHTTP(w, r)
			return
		}
		faults[int(n/20)%len(faults)](w, r)
	}))})

	if err := ark.Init(ctx, b, ark.NoPassword()); err != nil {
		t.Fatal(err)
	}
	repo, err := ark.Open(ctx, b, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	random := mrand.NewChaCha8([32]byte{3})
	var snap *ark.Snapshot
	for i := 0; i < 5 || requests.Load() < 200; i++ {
		content := make([]byte, 1<<20)
		_, _ = random.Read(content)
		if err := os.WriteFile(filepath.Join(src, strconv.Itoa(i)), content, 0o600); err != nil {
			t.Fatal(err)
		}
		if snap, err = arkfs.Backup(ctx, repo, src); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := arkfs.Restore(ctx, repo, snap.ID, filepath.Join(t.TempDir(), "restored")); err != nil {
		t.Error(err)
	}

	direct, err := ark.Open(ctx, under, ark.NoPassword())
	if err != nil {
		t.Fatal(err)
	}
	res, err := direct.Check(ctx, ark.WithCheckReadPacks())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Errors)+len(res.Unread)+len(res.Warnings) != 0 {
		t.Errorf("check on the served backend: %+v", res)
	}
}

// direct returns a client with the waits of the package whose requests go to
// h without a network. It is for a [synctest] bubble.
func direct(t *testing.T, h func(*http.Request) (http.Handler, error)) *arkrest.Backend {
	t.Helper()
	b, err := arkrest.New(arkrest.Config{BaseURL: "http://host", Client: &http.Client{
		Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			handler, err := h(r)
			if err != nil {
				return nil, err
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			return rec.Result(), nil
		}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var errDown = errors.New("connection refused")

// TestClientOutlastsARestart has a handler that is gone for a while.
func TestClientOutlastsARestart(t *testing.T) {
	for _, c := range []struct {
		name     string
		answered bool // before it went away
		down     time.Duration
		requests int // 0 when the call must succeed
		min, max time.Duration
	}{
		{"back after a minute", true, time.Minute, 0, time.Minute, 76 * time.Second},
		{"stays away", true, time.Hour, 10, 67 * time.Second, 76 * time.Second},
		{"never there", false, time.Hour, 5, 6 * time.Second, 8 * time.Second},
		{"first there after 5 s", false, 5 * time.Second, 0, 5 * time.Second, 8 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := arkrest.Handler(arkmem.New())
				var up time.Time
				requests := 0
				b := direct(t, func(*http.Request) (http.Handler, error) {
					requests++
					if time.Now().Before(up) {
						return nil, fmt.Errorf("%w, request %d", errDown, requests)
					}
					return h, nil
				})
				obj := ark.Handle{Type: ark.DataPackFile, Name: "ab"}
				if c.answered {
					if _, err := b.Exists(t.Context(), obj); err != nil {
						t.Fatal(err)
					}
				}
				requests = 0
				start := time.Now()
				up = start.Add(c.down)
				err := b.Put(t.Context(), obj, strings.NewReader("content"))
				if took := time.Since(start); took < c.min || took > c.max {
					t.Errorf("Put took %v, want %v to %v", took, c.min, c.max)
				}
				if c.requests == 0 {
					if err != nil {
						t.Fatal(err)
					}
					if got, err := read(b, obj); err != nil || got != "content" {
						t.Errorf("Get = %q, %v", got, err)
					}
					return
				}
				if !errors.Is(err, errDown) || !strings.Contains(err.Error(), fmt.Sprintf("request %d", c.requests)) ||
					requests != c.requests {
					t.Errorf("Put = %v after %d requests, want the last error of %d", err, requests, c.requests)
				}
			})
		})
	}
}

// TestClientRepeatsOnlyTemporaryFailures counts the requests of each method
// for answers that stay the same.
func TestClientRepeatsOnlyTemporaryFailures(t *testing.T) {
	marked := func(status int, code string) http.Handler {
		return page(status, "", "Ark-Rest", "1", "Ark-Rest-Error", code)
	}
	type answer struct {
		handler  http.Handler
		requests int
	}
	answers := map[string]answer{
		"not found":       {marked(404, "not_found"), 1},
		"unknown route":   {marked(404, "unknown_route"), 1},
		"invalid name":    {marked(400, "invalid_name"), 1},
		"short object":    {marked(416, "short_object"), 1},
		"unsupported":     {marked(501, "unsupported"), 1},
		"foreign 501":     {page(501, ""), 1},
		"foreign 404":     {page(404, loginPage), 1},
		"foreign 200":     {page(200, loginPage), 1},
		"redirect":        {page(302, "", "Location", "/login"), 1},
		"broken redirect": {page(302, "", "Location", "https://[login/"), 1},
		"internal":        {marked(500, "internal"), 10},
		"marked 503":      {marked(503, ""), 10},
	}
	for _, status := range []int{401, 403} {
		answers[fmt.Sprint("foreign ", status)] = answer{page(status, ""), 1}
		answers[fmt.Sprint("marked ", status)] = answer{marked(status, ""), 1}
	}
	for _, status := range []int{429, 500, 502, 503, 504, 599} {
		answers[fmt.Sprint("foreign ", status)] = answer{page(status, loginPage), 5}
	}
	for name, a := range answers {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requests := map[string]int{}
				b := direct(t, func(r *http.Request) (http.Handler, error) {
					requests[r.Method+" "+r.URL.Path+" "+r.Header.Get("Range")]++
					return a.handler, nil
				})
				for method, err := range calls(t.Context(), b) {
					if err == nil && (method != "Exists" || name != "not found") {
						t.Errorf("%s gave no error", method)
					}
				}
				for request, got := range requests {
					want := a.requests
					if strings.HasPrefix(request, http.MethodHead) {
						want *= 2 // Exists and Stat
					}
					if got != want {
						t.Errorf("%s was sent %d times, want %d", request, got, want)
					}
				}
				if len(requests) != 7 {
					t.Errorf("%d different requests, want 7: %v", len(requests), requests)
				}
			})
		})
	}

	b := direct(t, func(r *http.Request) (http.Handler, error) {
		t.Errorf("%s %s was sent for an invalid name", r.Method, r.URL)
		return nil, errDown
	})
	if _, err := b.Stat(t.Context(), ark.Handle{Type: ark.KeyFile, Name: "../a"}); !errors.Is(err, ark.ErrInvalidName) {
		t.Errorf("Stat = %v, want ark.ErrInvalidName", err)
	}
}

func TestClientRepeatsACutAnswer(t *testing.T) {
	ctx := t.Context()
	under := arkmem.New()
	h := arkrest.Handler(under)
	content := strings.Repeat("0123456789", 1<<10)
	names := []string{"aa", "bb", "cc", "dd"}
	for _, name := range names {
		h := ark.Handle{Type: ark.DataPackFile, Name: name}
		if err := under.Put(ctx, h, strings.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}
	var requests atomic.Int64
	b := newClient(t, arkrest.Config{BaseURL: serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch requests.Add(1) {
		case 1:
			cutAnswer(h, w, r)
		case 2:
			// Without a length or an end of the chunks a cut looks like an end.
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			if r.URL.Path == "/v1/objects/datapacks/aa" && r.Header.Get("Range") == "" {
				_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nArk-Rest: 1\r\nContent-Length: %d\r\n\r\n", rec.Body.Len())
			} else {
				_, _ = fmt.Fprintf(conn, "HTTP/1.0 %d OK\r\nArk-Rest: 1\r\n\r\n", rec.Code)
			}
			_, _ = conn.Write(rec.Body.Bytes()[:rec.Body.Len()/2])
		default:
			h.ServeHTTP(w, r)
		}
	}))})
	check := func(method string, want int64) {
		t.Helper()
		if got := requests.Swap(0); got != want {
			t.Errorf("%s took %d requests, want %d", method, got, want)
		}
	}

	obj := ark.Handle{Type: ark.DataPackFile, Name: "aa"}
	if got, err := read(b, obj); err != nil || got != content {
		t.Errorf("Get = %d bytes, %v, want %d", len(got), err, len(content))
	}
	check("Get", 3)
	if got, err := b.GetRange(ctx, obj, 5, 1000); err != nil || string(got) != content[5:1005] {
		t.Errorf("GetRange = %d bytes, %v, want 1000", len(got), err)
	}
	check("GetRange", 3)

	var got []string
	if err := b.List(ctx, ark.DataPackFile, func(info ark.BlobInfo) error {
		got = append(got, info.Name)
		return nil
	}); err != nil {
		t.Error(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, names) {
		t.Errorf("List called fn for %q, want %q", got, names)
	}
	check("List", 3)

	stop, called := errors.New("stop"), 0
	err := b.List(ctx, ark.DataPackFile, func(ark.BlobInfo) error { called++; return stop })
	if !errors.Is(err, stop) || called != 1 {
		t.Errorf("List = %v after %d calls of fn, want its error after one", err, called)
	}
	check("List with an error of fn", 3)
}

func TestDoneContextEndsTheWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := 0
		b := direct(t, func(*http.Request) (http.Handler, error) { requests++; return nil, errDown })
		// The attempts start at about 0, 0.5 and 1.5 s.
		for method, call := range methods(b) {
			requests = 0
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			start := time.Now()
			err := call(ctx)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, errDown) {
				t.Errorf("%s = %v, want the error of the context and the last one", method, err)
			}
			if took := time.Since(start); took != time.Second || requests != 2 {
				t.Errorf("%s returned after %v and %d requests, want 1s and 2", method, took, requests)
			}
		}
	})
}
