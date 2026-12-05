package arkdocker

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

const webID = "web0123456789"

// serveWeb answers the volume and container queries of an engine for
// volume v, used by one running container named web.
func serveWeb(fd *fakeDaemon, status func() string) {
	fd.handle("GET /volumes", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"Volumes": []map[string]any{{"Name": "v"}}})
	})
	fd.handle("GET /containers/json", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, []map[string]any{{
			"Id":     webID,
			"Names":  []string{"/web"},
			"Image":  "nginx",
			"State":  "running",
			"Mounts": []map[string]any{{"Type": "volume", "Name": "v"}},
		}})
	})
	fd.handle("GET /containers/{id}/json", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"Id":     webID,
			"Name":   "/web",
			"State":  map[string]any{"Status": status()},
			"Config": map[string]any{"Image": "nginx"},
		})
	})
}

// failWebStart makes the start of web fail; the helper containers start.
func failWebStart(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("id") == webID {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "port is already allocated"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// fakeEngine returns an engine over a fresh repository that talks to fd.
func fakeEngine(t *testing.T, fd *fakeDaemon, opts ...Option) *Engine {
	t.Helper()
	e, err := New(testRepo(t, arkmem.New()), append([]Option{WithDockerHost(fd.client.host)}, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

// volumeOp runs a backup or a restore of volume v through e and reports
// whether it returned a result.
type volumeOp func(t *testing.T, e *Engine, fd *fakeDaemon) (bool, error)

func backupOp(t *testing.T, e *Engine, fd *fakeDaemon) (bool, error) {
	fd.handle("GET /containers/{id}/archive", serveArchive(volumeArchive(t, []byte("x")), 0))
	snap, err := e.BackupVolume(context.Background(), "v")
	return snap != nil, err
}

func restoreOp(t *testing.T, e *Engine, fd *fakeDaemon) (bool, error) {
	snap := backupThroughFake(t, e.repo, []byte("x"))
	got := make(chan []byte, 1)
	fd.handle("PUT /containers/{id}/archive", receiveArchive(got, 0))
	res, err := e.RestoreVolume(context.Background(), snap.ID, "v")
	return res != nil, err
}

var volumeOps = []struct {
	name string
	op   volumeOp
}{
	{"backup", backupOp},
	{"restore", restoreOp},
}

func TestFailedRestartIsReturned(t *testing.T) {
	for _, o := range volumeOps {
		t.Run(o.name+"/start fails", func(t *testing.T) {
			fd := newFakeDaemon(t)
			serveWeb(fd, func() string { return "exited" })
			fd.handle("POST /containers/{id}/start", failWebStart)

			ok, err := o.op(t, fakeEngine(t, fd), fd)
			if !ok {
				t.Fatalf("no result for an operation that succeeded: %v", err)
			}
			if err == nil || !strings.Contains(err.Error(), "start web") {
				t.Fatalf("got %v, want an error naming the container web", err)
			}
		})
		t.Run(o.name+"/not running", func(t *testing.T) {
			fd := newFakeDaemon(t)
			serveWeb(fd, func() string { return "restarting" })
			e := fakeEngine(t, fd)
			e.docker.restartTimeout = time.Second

			ok, err := o.op(t, e, fd)
			if !ok {
				t.Fatalf("no result for an operation that succeeded: %v", err)
			}
			if err == nil || !strings.Contains(err.Error(), "web is not running") {
				t.Fatalf("got %v, want an error naming the container web", err)
			}
		})
	}
}

// TestFailedOperationAndRestartJoin fails the operation inside the stopped
// window and the restart after it.
func TestFailedOperationAndRestartJoin(t *testing.T) {
	unknown := ark.SnapshotID(strings.Repeat("ab", 16))
	for _, tc := range []struct {
		name string
		run  func(e *Engine) (bool, error)
	}{
		{"backup", func(e *Engine) (bool, error) {
			snap, err := e.BackupVolume(context.Background(), "v", ark.WithParent(unknown))
			return snap != nil, err
		}},
		{"restore", func(e *Engine) (bool, error) {
			res, err := e.RestoreVolume(context.Background(), unknown, "v")
			return res != nil, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fd := newFakeDaemon(t)
			var mu sync.Mutex
			var stopped bool
			serveWeb(fd, func() string { return "exited" })
			fd.handle("POST /containers/{id}/stop", func(w http.ResponseWriter, _ *http.Request) {
				mu.Lock()
				stopped = true
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			})
			fd.handle("POST /containers/{id}/start", failWebStart)

			ok, err := tc.run(fakeEngine(t, fd))
			mu.Lock()
			defer mu.Unlock()
			if !stopped {
				t.Fatal("the operation failed before web was stopped")
			}
			if ok {
				t.Error("a failed operation returned a result")
			}
			if !errors.Is(err, ark.ErrNotFound) || !strings.Contains(err.Error(), "start web") {
				t.Fatalf("got %v, want ark.ErrNotFound and an error naming web", err)
			}
		})
	}
}

// TestRestartOutlivesTheStopTimeout: the restart has a budget of its own, a
// short stop timeout does not cut it.
func TestRestartOutlivesTheStopTimeout(t *testing.T) {
	fd := newFakeDaemon(t)
	var mu sync.Mutex
	var startedAt time.Time
	serveWeb(fd, func() string {
		mu.Lock()
		defer mu.Unlock()
		if !startedAt.IsZero() && time.Since(startedAt) >= 3*time.Second {
			return "running"
		}
		return "created"
	})
	fd.handle("POST /containers/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == webID {
			mu.Lock()
			startedAt = time.Now()
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	})

	ok, err := backupOp(t, fakeEngine(t, fd, WithStopTimeout(time.Second)), fd)
	if !ok || err != nil {
		t.Fatalf("got result %v, %v, want the snapshot and no error", ok, err)
	}
}
