package arkdocker

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDaemon is a Docker daemon over HTTP that answers what the helper
// containers ask, so a test runs the real client against it without a
// daemon. Every container create succeeds with a fresh ID, start, stop and
// wait succeed, the logs are empty and the image is present. A test replaces
// a route with handle, by its ServeMux pattern written without the API
// version prefix.
type fakeDaemon struct {
	client *Client
	addr   string // the daemon address NewClient takes
	mux    *http.ServeMux

	// stop is closed before the server shuts down, so a handler that hangs
	// on it returns even when the client never closed the connection.
	stop chan struct{}

	mu      sync.Mutex
	routes  map[string]http.HandlerFunc
	created []string
	removed []string
}

const hangLimit = 5 * time.Second

var apiVersionPrefix = regexp.MustCompile(`^/v[0-9.]+/`)

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	fd := &fakeDaemon{
		mux:    http.NewServeMux(),
		stop:   make(chan struct{}),
		routes: make(map[string]http.HandlerFunc),
	}
	fd.handle("/_ping", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Api-Version", "1.47")
		w.Header().Set("Ostype", "linux")
		_, _ = io.WriteString(w, "OK")
	})
	fd.handle("GET /images/{name}/json", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"Id": "sha256:helper"})
	})
	fd.handle("POST /containers/create", fd.create)
	fd.handle("POST /containers/{id}/start", noContent)
	fd.handle("POST /containers/{id}/stop", noContent)
	fd.handle("POST /containers/{id}/wait", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"StatusCode": 0})
	})
	fd.handle("GET /containers/{id}/logs", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	fd.handle("DELETE /containers/{id}", func(w http.ResponseWriter, r *http.Request) {
		fd.mu.Lock()
		fd.removed = append(fd.removed, r.PathValue("id"))
		fd.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = apiVersionPrefix.ReplaceAllString(r.URL.Path, "/")
		r.URL.RawPath = ""
		fd.mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(fd.stop) })

	fd.addr = "tcp://" + srv.Listener.Addr().String()
	c, err := NewClient(fd.addr)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	fd.client = c
	return fd
}

// handle routes pattern to h, replacing what answered it before.
func (fd *fakeDaemon) handle(pattern string, h http.HandlerFunc) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if _, ok := fd.routes[pattern]; !ok {
		fd.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			fd.mu.Lock()
			h := fd.routes[pattern]
			fd.mu.Unlock()
			h(w, r)
		})
	}
	fd.routes[pattern] = h
}

// create answers a container create with a fresh ID.
func (fd *fakeDaemon) create(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	fd.mu.Lock()
	id := fmt.Sprintf("%064x", len(fd.created)+1)
	fd.created = append(fd.created, id)
	fd.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{"Id": id, "Warnings": []string{}})
}

// hang reads the request body and blocks until the client goes away or the
// test ends. After hangLimit it answers 503, so a client without a deadline
// fails its test instead of hanging it.
func (fd *fakeDaemon) hang(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	select {
	case <-r.Context().Done():
	case <-fd.stop:
	case <-time.After(hangLimit):
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}

// leftover returns the containers created and never removed.
func (fd *fakeDaemon) leftover() []string {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	var left []string
	for _, id := range fd.created {
		if !slices.Contains(fd.removed, id) {
			left = append(left, id)
		}
	}
	return left
}

// createCmd returns the command of a container create request.
func createCmd(r *http.Request) (string, error) {
	var req struct{ Cmd []string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return "", err
	}
	return strings.Join(req.Cmd, " "), nil
}

func noContent(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
