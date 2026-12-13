package arkdocker

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

const webID = "web0123456789"

// serveWeb answers the volume and container queries of an engine for
// volume v, used by one running container named web.
func serveWeb(fd *fakeDaemon, status func() string) {
	serveWebState(fd, func() map[string]any { return map[string]any{"Status": status()} })
}

// serveWebState is serveWeb with the whole State of the inspect answer.
func serveWebState(fd *fakeDaemon, state func() map[string]any) {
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
			"State":  state(),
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

// fakeEngine returns an engine over a fresh repository that talks to fd and
// polls a restarted container every 10 ms.
func fakeEngine(t *testing.T, fd *fakeDaemon) *Engine {
	t.Helper()
	e, err := New(testRepo(t, arkmem.New()), WithDockerHost(fd.client.host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { e.Close() })
	e.docker.restartPoll = 10 * time.Millisecond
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
			e.docker.restartTimeout = 100 * time.Millisecond

			ok, err := o.op(t, e, fd)
			if !ok {
				t.Fatalf("no result for an operation that succeeded: %v", err)
			}
			if err == nil || !strings.Contains(err.Error(), "web is not running: status restarting") {
				t.Fatalf("got %v, want an error naming the container web and its status", err)
			}
		})
	}
}

// TestRestartWait pins what the wait after a start makes of the inspect
// answers. Each case gets the number of the inspect, counted from 1 at the
// first one after the start.
func TestRestartWait(t *testing.T) {
	running := func(startedAt string) map[string]any {
		return map[string]any{"Status": "running", "StartedAt": startedAt}
	}
	for _, tc := range []struct {
		name    string
		budget  time.Duration
		inspect func(n int) (status int, state map[string]any)
		want    string // part of the error, empty for none
		cut     bool   // the error is the budget running out
	}{
		{
			name:   "an inspect that fails once is tried again",
			budget: time.Minute,
			inspect: func(n int) (int, map[string]any) {
				if n == 1 {
					return http.StatusInternalServerError, nil
				}
				return http.StatusOK, running("t1")
			},
		},
		{
			name:   "an inspect that keeps failing is reported with the container",
			budget: 100 * time.Millisecond,
			inspect: func(int) (int, map[string]any) {
				return http.StatusInternalServerError, nil
			},
			want: "web is not running: inspect: ",
			cut:  true,
		},
		{
			name:   "a container that is gone fails at once",
			budget: time.Minute,
			inspect: func(int) (int, map[string]any) {
				return http.StatusNotFound, nil
			},
			want: "web is gone after the start",
		},
		{
			name:   "a container that exited fails at once with its code",
			budget: time.Minute,
			inspect: func(n int) (int, map[string]any) {
				if n == 1 {
					return http.StatusOK, running("t1")
				}
				return http.StatusOK, map[string]any{"Status": "exited", "ExitCode": 3}
			},
			want: "web exited with code 3 after the start",
		},
		{
			name:   "a container its restart policy keeps starting is not back",
			budget: 100 * time.Millisecond,
			inspect: func(n int) (int, map[string]any) {
				return http.StatusOK, running(strconv.Itoa(n))
			},
			want: "web is not running: it keeps restarting",
			cut:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fd := newFakeDaemon(t)
			serveWeb(fd, func() string { return "running" })
			var mu sync.Mutex
			var started bool
			var n int
			fd.handle("POST /containers/{id}/start", func(w http.ResponseWriter, r *http.Request) {
				if r.PathValue("id") == webID {
					mu.Lock()
					started = true
					mu.Unlock()
				}
				w.WriteHeader(http.StatusNoContent)
			})
			fd.handle("GET /containers/{id}/json", func(w http.ResponseWriter, _ *http.Request) {
				mu.Lock()
				status, state := http.StatusOK, running("t0")
				if started {
					n++
					status, state = tc.inspect(n)
				}
				mu.Unlock()
				if status != http.StatusOK {
					writeJSON(w, status, map[string]any{"message": "inspect failed"})
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"Id": webID, "Name": "/web", "State": state, "Config": map[string]any{"Image": "nginx"},
				})
			})
			e := fakeEngine(t, fd)
			e.docker.restartTimeout = tc.budget

			ok, err := backupOp(t, e, fd)
			if !ok {
				t.Fatalf("no result for an operation that succeeded: %v", err)
			}
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("got %v, want no error", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("got %v, want an error with %q", err, tc.want)
			case errors.Is(err, context.DeadlineExceeded) != tc.cut:
				t.Fatalf("got %v, ended by the restart timeout: want %v", err, tc.cut)
			}
		})
	}
}

// TestRemovedContainerNamesAutoRemove: Docker removes a --rm container when
// it stops, the failed start says so.
func TestRemovedContainerNamesAutoRemove(t *testing.T) {
	fd := newFakeDaemon(t)
	serveWeb(fd, func() string { return "running" })
	fd.handle("GET /containers/{id}/json", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"Id":         webID,
			"Name":       "/web",
			"State":      map[string]any{"Status": "running"},
			"Config":     map[string]any{"Image": "nginx"},
			"HostConfig": map[string]any{"AutoRemove": true},
		})
	})
	fd.handle("POST /containers/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == webID {
			writeJSON(w, http.StatusNotFound, map[string]any{"message": "No such container: web"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	ok, err := backupOp(t, fakeEngine(t, fd), fd)
	if !ok {
		t.Fatalf("no result for an operation that succeeded: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "start web: created with --rm") {
		t.Fatalf("got %v, want an error naming web and --rm", err)
	}
}

// TestCutStopIsAwaitedBeforeTheStart: the daemon carries out a stop whose
// request the caller cancelled, so the start has to come after it.
func TestCutStopIsAwaitedBeforeTheStart(t *testing.T) {
	fd := newFakeDaemon(t)
	serveWeb(fd, func() string { return "running" })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var down, startedDown bool
	fd.handle("POST /containers/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		cancel()
		fd.hang(w, r)
	})
	fd.handle("POST /containers/{id}/wait", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		down = true
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"StatusCode": 0})
	})
	fd.handle("POST /containers/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		startedDown = down
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	snap, err := fakeEngine(t, fd).BackupVolume(ctx, "v")
	if snap != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, %v, want no snapshot and context.Canceled", snap, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !startedDown {
		t.Fatal("web was started before its cut stop had ended")
	}
}

// TestFailedOperationAndRestartJoin fails the operation inside the stopped
// window and the restart after it.
func TestFailedOperationAndRestartJoin(t *testing.T) {
	unknown := ark.SnapshotID(strings.Repeat("ab", 16))
	for _, tc := range []struct {
		name string
		run  func(e *Engine, fd *fakeDaemon) (bool, error)
		want error
	}{
		{"backup", func(e *Engine, _ *fakeDaemon) (bool, error) {
			snap, err := e.BackupVolume(context.Background(), "v", WithBackupOptions(ark.WithParent(unknown)))
			return snap != nil, err
		}, ark.ErrSnapshotNotFound},
		{"restore", func(e *Engine, fd *fakeDaemon) (bool, error) {
			snap := backupThroughFake(t, e.repo, []byte("x"))
			fd.handle("PUT /containers/{id}/archive", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			})
			res, err := e.RestoreVolume(context.Background(), snap.ID, "v")
			return res != nil, err
		}, nil},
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

			ok, err := tc.run(fakeEngine(t, fd), fd)
			mu.Lock()
			defer mu.Unlock()
			if !stopped {
				t.Fatal("the operation failed before web was stopped")
			}
			if ok {
				t.Error("a failed operation returned a result")
			}
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "start web") {
				t.Fatalf("got %v, want %v and an error naming web", err, tc.want)
			}
			if strings.Contains(err.Error(), "\n") {
				t.Errorf("the error spans lines, the CLI and ARK_ERROR carry one: %q", err)
			}
		})
	}
}

// TestRestartOutlivesTheStopTimeout: the restart has a budget of its own, a
// short stop timeout does not cut it. The 50ms reach the daemon as one
// second, the shortest stop timeout there is, and 150 polls take half as
// long again.
func TestRestartOutlivesTheStopTimeout(t *testing.T) {
	fd := newFakeDaemon(t)
	var mu sync.Mutex
	var inspects int
	serveWeb(fd, func() string {
		mu.Lock()
		defer mu.Unlock()
		if inspects++; inspects > 150 {
			return "running"
		}
		return "created"
	})
	var stopT atomic.Value
	fd.handle("POST /containers/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		stopT.Store(r.URL.Query().Get("t"))
		w.WriteHeader(http.StatusNoContent)
	})
	e := fakeEngine(t, fd)
	e.config.StopTimeout = 50 * time.Millisecond

	ok, err := backupOp(t, e, fd)
	if !ok || err != nil {
		t.Fatalf("got result %v, %v, want the snapshot and no error", ok, err)
	}
	if got := stopT.Load(); got != "1" {
		t.Errorf("the daemon was asked for a stop timeout of %v s, want the 50ms rounded up to 1", got)
	}
}

// TestRestoreVolumeChecksBeforeTheDaemon: a path not in the snapshot, an
// unknown snapshot and a snapshot of another source type fail before the
// volume is created or a container stopped.
func TestRestoreVolumeChecksBeforeTheDaemon(t *testing.T) {
	fd := newFakeDaemon(t)
	var mu sync.Mutex
	var calls []string
	fd.handle("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	})
	e := fakeEngine(t, fd)
	snap := backupThroughFake(t, e.repo, []byte("x"))
	other, err := e.repo.Backup(context.Background(), otherSource{})
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	for _, c := range []struct {
		name string
		id   ark.SnapshotID
		opts []ark.RestoreOption
		want error
	}{
		{"path not in snapshot", snap.ID, []ark.RestoreOption{ark.WithRestorePaths("typo")}, ark.ErrPathNotFound},
		{"unknown snapshot", "ffffffff", nil, ark.ErrSnapshotNotFound},
		{"other source type", other.ID, nil, ark.ErrIncompatibleSourceType},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := e.RestoreVolume(context.Background(), c.id, "v", WithRestoreOptions(c.opts...))
			if !errors.Is(err, c.want) {
				t.Errorf("RestoreVolume = %v, want %v", err, c.want)
			}
		})
	}
	if len(calls) != 0 || len(fd.created) != 0 {
		t.Errorf("the daemon was asked %q and created %d containers, want nothing", calls, len(fd.created))
	}
}

// otherSource is an empty source of a type no sink here restores.
type otherSource struct{}

func (otherSource) Meta() ark.SourceMeta { return ark.SourceMeta{Name: "o", Type: "other"} }

func (otherSource) Walk(context.Context, ark.WalkFunc) error { return nil }
