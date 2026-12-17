package arkrest_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
		"permanent":       {marked(409, "permanent"), 1},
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

// TestClientGivesUpOnAnAddressThatDropsPackets has dials that time out:
// before the first answer the time is bounded as well as the attempts.
func TestClientGivesUpOnAnAddressThatDropsPackets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := direct(t, func(*http.Request) (http.Handler, error) {
			time.Sleep(30 * time.Second)
			return nil, errDown
		})
		start := time.Now()
		err := b.Sync(t.Context())
		if took := time.Since(start); !errors.Is(err, errDown) || took != 30*time.Second {
			t.Errorf("Sync = %v after %v, want the error of the dial after 30s", err, took)
		}
	})
}

// TestClientRepeatsNoChangeAfterASuspend sets the wall clock on during the
// first attempt, as a suspend of the host does.
func TestClientRepeatsNoChangeAfterASuspend(t *testing.T) {
	for _, c := range []struct {
		slept            time.Duration
		changes, reading int // requests
	}{
		{time.Minute, 2, 2},
		{31 * time.Minute, 1, 2},
	} {
		for method := range methods(arkmem.New()) {
			want := c.reading
			if method == "Put" || method == "Delete" {
				want = c.changes
			}
			synctest.Test(t, func(t *testing.T) {
				requests, slept := 0, time.Duration(0)
				h := arkrest.Handler(arkmem.New())
				b := direct(t, func(*http.Request) (http.Handler, error) {
					if requests++; requests == 1 {
						slept = c.slept
						return nil, errDown
					}
					return h, nil
				})
				arkrest.SetWall(b, func() time.Time { return time.Now().Round(0).Add(slept) })
				err := methods(b)[method](t.Context())
				if requests != want || errors.Is(err, errDown) != (want == 1) {
					t.Errorf("slept %v: %s sent %d requests, want %d: %v", c.slept, method, requests, want, err)
				}
			})
		}
	}
}

// TestFailedSyncStaysFailed has a backend whose Sync fails once, as syncfs
// does after a writeback error, and loses the first answer.
func TestFailedSyncStaysFailed(t *testing.T) {
	for _, lost := range []bool{false, true} {
		syncs := 0
		h := arkrest.Handler(syncBackend{sync: func() error {
			if syncs++; syncs == 1 {
				return errors.New("input/output error")
			}
			return nil
		}})
		requests := 0
		url := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests++; lost && requests == 1 {
				h.ServeHTTP(httptest.NewRecorder(), r)
				panic(http.ErrAbortHandler)
			}
			h.ServeHTTP(w, r)
		}))
		b := newClient(t, arkrest.Config{BaseURL: url})
		if err := b.Sync(t.Context()); err == nil {
			t.Errorf("answer lost %v: Sync = nil although the one of the server failed", lost)
		}
		if err := b.Sync(t.Context()); err != nil || syncs != 2 {
			t.Errorf("answer lost %v: the next Sync = %v after %d on the server, want nil after 2", lost, err, syncs)
		}
	}
}

// TestFailedSyncFailsTheOtherClients has a backend that reports a lost write to
// the Sync of one client, while another one waits for its own.
func TestFailedSyncFailsTheOtherClients(t *testing.T) {
	ctx := t.Context()
	syncs := 0
	url := serve(t, arkrest.Handler(syncBackend{Backend: arkmem.New(), sync: func() error {
		if syncs++; syncs == 1 {
			return errors.New("input/output error")
		}
		return nil
	}}))
	one, other := newClient(t, arkrest.Config{BaseURL: url}), newClient(t, arkrest.Config{BaseURL: url})
	put(t, other, ark.DataPackFile, "ab", "content")
	if err := one.Sync(ctx); err == nil {
		t.Error("Sync = nil although the one of the server failed")
	}
	for range 2 {
		if err := other.Sync(ctx); err == nil {
			t.Error("Sync of the other client = nil although its pack may be lost")
		}
	}
	put(t, one, ark.DataPackFile, "cd", "content")
	if err := one.Sync(ctx); err != nil {
		t.Errorf("Sync of a change after the failure = %v", err)
	}
}

// TestEndOfAnOperationForgetsItsChanges has an operation that ends without a
// Sync. Its pack is gone and a Sync failed since, which fails a Sync only as
// long as the client holds a lock.
func TestEndOfAnOperationForgetsItsChanges(t *testing.T) {
	ctx := t.Context()
	under, fail := arkmem.New(), false
	url := serve(t, arkrest.Handler(syncBackend{Backend: under, sync: func() error {
		if fail {
			return errors.New("input/output error")
		}
		return nil
	}}))
	b, other := newClient(t, arkrest.Config{BaseURL: url}), newClient(t, arkrest.Config{BaseURL: url})
	unlock := func(name string) {
		t.Helper()
		if err := b.Delete(ctx, ark.Handle{Type: ark.LockFile, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	put(t, other, ark.LockFile, "foreign", "lock")
	put(t, b, ark.LockFile, "one", "lock")
	put(t, b, ark.LockFile, "two", "lock")
	put(t, b, ark.DataPackFile, "ab", "content")
	fail = true
	if err := other.Sync(ctx); err == nil {
		t.Fatal("Sync = nil although the one of the server failed")
	}
	fail = false
	if err := under.Delete(ctx, ark.Handle{Type: ark.DataPackFile, Name: "ab"}); err != nil {
		t.Fatal(err)
	}

	unlock("foreign")
	unlock("one")
	if err := b.Sync(ctx); err == nil {
		t.Error("Sync = nil although the client still holds a lock")
	}
	unlock("two")
	if err := b.Sync(ctx); err != nil {
		t.Errorf("Sync after the last lock is gone = %v", err)
	}
}

// TestSyncFindsWhatACrashTookBack has a server that comes back without some of
// what it acknowledged.
func TestSyncFindsWhatACrashTookBack(t *testing.T) {
	ctx := t.Context()
	pack := ark.Handle{Type: ark.DataPackFile, Name: "ab"}
	index := ark.Handle{Type: ark.DataIndexFile, Name: "cd"}
	lock := ark.Handle{Type: ark.LockFile, Name: "ef"}
	store := func(b ark.Backend, h ark.Handle, content string) error {
		return b.Put(ctx, h, strings.NewReader(content))
	}
	for _, c := range []struct {
		name   string
		crash  func(under ark.Backend) error
		read   bool // before the Sync
		failed bool
	}{
		{"nothing lost", func(ark.Backend) error { return nil }, false, false},
		{"lock lost", func(b ark.Backend) error { return b.Delete(ctx, lock) }, false, false},
		{"pack lost", func(b ark.Backend) error { return b.Delete(ctx, pack) }, false, true},
		{"pack lost before a read", func(b ark.Backend) error { return b.Delete(ctx, pack) }, true, true},
		{"pack empty", func(b ark.Backend) error { return store(b, pack, "") }, false, true},
		{"deleted index back", func(b ark.Backend) error { return store(b, index, "index") }, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			under := arkmem.New()
			h := arkrest.Handler(under)
			var down atomic.Bool
			var heads atomic.Int64
			url := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if down.Swap(false) {
					panic(http.ErrAbortHandler)
				}
				if r.Method == http.MethodHead {
					heads.Add(1)
				}
				h.ServeHTTP(w, r)
			}))
			b := newClient(t, arkrest.Config{BaseURL: url})
			if err := errors.Join(store(b, index, "index"), b.Sync(ctx), store(b, pack, "content"),
				b.Delete(ctx, index), store(b, lock, "lock")); err != nil {
				t.Fatal(err)
			}
			if n := heads.Swap(0); n > 1 {
				t.Errorf("%d HEAD requests, want at most one for the change that came with the connection", n)
			}
			if err := c.crash(under); err != nil {
				t.Fatal(err)
			}
			down.Store(true)
			if c.read {
				// net/http repeats this one, so no failure shows the restart.
				if _, err := b.Exists(ctx, pack); err != nil {
					t.Fatal(err)
				}
				heads.Store(0)
			}
			for range 2 {
				if err := b.Sync(ctx); (err != nil) != c.failed {
					t.Errorf("Sync = %v, want an error: %v", err, c.failed)
				}
			}
			if n := heads.Load(); !c.failed && n != 2 {
				t.Errorf("%d HEAD requests, want one for each of 2 changes", n)
			}
		})
	}
}

// TestClientRepeatsNoPermanentFailure has a walk that fails late in a place the
// server may not read, and a listing that fails in between.
func TestClientRepeatsNoPermanentFailure(t *testing.T) {
	for _, c := range []struct {
		err      error
		requests int64
	}{{fs.ErrPermission, 1}, {errors.New("disk on fire"), 10}} {
		synctest.Test(t, func(t *testing.T) {
			var requests int64
			h := arkrest.Handler(slow{Backend: failing{err: c.err, midway: true}, err: c.err})
			b := direct(t, func(*http.Request) (http.Handler, error) { requests++; return h, nil })
			for name, call := range map[string]func() error{
				"RemoveTemp": func() error { return b.RemoveTemp(t.Context()) },
				"ListAside":  func() error { return b.ListAside(t.Context(), func(string) error { return nil }) },
				"List": func() error {
					return b.List(t.Context(), ark.KeyFile, func(ark.BlobInfo) error { return nil })
				},
			} {
				requests = 0
				if err := call(); err == nil || requests != c.requests {
					t.Errorf("%s = %v after %d requests, want an error after %d", name, err, requests, c.requests)
				}
			}
		})
	}
}
