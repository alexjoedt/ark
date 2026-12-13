package arkdocker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

const (
	// shortTimeout stands in for containerTimeout; the slow daemon below
	// takes several times as long to move a volume.
	// The setup calls must fit into it on a loaded machine too.
	shortTimeout = 250 * time.Millisecond
	pieceDelay   = 100 * time.Millisecond
	pieceSize    = 4 << 10
)

// volumeArchive returns the archive the daemon sends for a volume holding
// one file f with content, under a root that is not the daemon's 0:0 0755.
func volumeArchive(t *testing.T, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdrs := []*tar.Header{
		{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o750, Uid: 472, Gid: 473, ModTime: time.Unix(1e9, 0)},
		{Name: "data/f", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))},
	}
	for _, hdr := range hdrs {
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// serveArchive answers the archive GET with archive, one piece every delay.
func serveArchive(archive []byte, delay time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		stat := base64.StdEncoding.EncodeToString([]byte(`{"name":"data","mode":2147484141}`))
		w.Header().Set("X-Docker-Container-Path-Stat", stat)
		w.Header().Set("Content-Type", "application/x-tar")
		w.WriteHeader(http.StatusOK)
		for piece := range slices.Chunk(archive, pieceSize) {
			time.Sleep(delay)
			_, _ = w.Write(piece)
			w.(http.Flusher).Flush()
		}
	}
}

// receiveArchive answers the archive PUT, reading one piece every delay, and
// hands what arrived to got. The PUT into "/" that sets the root of the
// volume after it is answered and dropped.
func receiveArchive(got chan<- []byte, delay time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("path") == "/" {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
			return
		}
		var body bytes.Buffer
		piece := make([]byte, pieceSize)
		for {
			time.Sleep(delay)
			n, err := r.Body.Read(piece)
			body.Write(piece[:n])
			if err != nil {
				break
			}
		}
		got <- body.Bytes()
		w.WriteHeader(http.StatusOK)
	}
}

// fileFromArchive returns the content of the entry named name.
func fileFromArchive(t *testing.T, archive []byte, name string) []byte {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(archive))
	for {
		hdr, err := tr.Next()
		if err != nil {
			t.Fatalf("no %s in the restored archive: %v", name, err)
		}
		if hdr.Name == name {
			data, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
	}
}

// TestVolumeStreamOutlivesTheTimeout moves a volume through a daemon that
// takes several container timeouts for the archive, once on the backup side
// and once on the restore side, and checks every byte arrives.
func TestVolumeStreamOutlivesTheTimeout(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		backupDelay, putDelay time.Duration
	}{
		{"backup", pieceDelay, 0},
		{"restore", 0, pieceDelay},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			content := make([]byte, 8*pieceSize)
			_, _ = rand.Read(content)
			repo := testRepo(t, arkmem.New())

			fd := newFakeDaemon(t)
			fd.client.timeout = shortTimeout
			fd.handle("GET /containers/{id}/archive", serveArchive(volumeArchive(t, content), tc.backupDelay))
			got := make(chan []byte, 1)
			fd.handle("PUT /containers/{id}/archive", receiveArchive(got, tc.putDelay))

			snap, err := repo.Backup(ctx, NewVolumeSource(fd.client, "v"))
			if err != nil {
				t.Fatalf("Backup: %v", err)
			}
			if _, err := repo.Restore(ctx, snap.ID, NewVolumeSink(fd.client, "v")); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			if !bytes.Equal(fileFromArchive(t, <-got, "f"), content) {
				t.Error("the restored file differs from the backed up one")
			}
			if left := fd.leftover(); len(left) > 0 {
				t.Errorf("containers left behind: %v", left)
			}
		})
	}
}

// TestCancelAbortsVolumeStream cancels the caller's context while the
// archive moves, in each direction, and checks the call fails and removes
// its helper containers.
func TestCancelAbortsVolumeStream(t *testing.T) {
	content := make([]byte, 64*pieceSize)
	_, _ = rand.Read(content)

	t.Run("backup", func(t *testing.T) {
		fd := newFakeDaemon(t)
		started := make(chan struct{})
		archive := volumeArchive(t, content)
		fd.handle("GET /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
			stat := base64.StdEncoding.EncodeToString([]byte(`{"name":"data"}`))
			w.Header().Set("X-Docker-Container-Path-Stat", stat)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(archive[:2*pieceSize])
			w.(http.Flusher).Flush()
			close(started)
			fd.hang(w, r)
		})
		ctx, cancel := context.WithCancel(context.Background())
		go func() { <-started; cancel() }()

		_, err := testRepo(t, arkmem.New()).Backup(ctx, NewVolumeSource(fd.client, "v"))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Backup returned %v, want context.Canceled", err)
		}
		if left := fd.leftover(); len(left) > 0 {
			t.Errorf("containers left behind: %v", left)
		}
	})

	t.Run("restore", func(t *testing.T) {
		repo := testRepo(t, arkmem.New())
		snap := backupThroughFake(t, repo, content)

		fd := newFakeDaemon(t)
		started := make(chan struct{})
		fd.handle("PUT /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
			_, _ = r.Body.Read(make([]byte, pieceSize))
			close(started)
			select {
			case <-r.Context().Done():
			case <-fd.stop:
			}
		})
		ctx, cancel := context.WithCancel(context.Background())
		go func() { <-started; cancel() }()

		_, err := repo.Restore(ctx, snap.ID, NewVolumeSink(fd.client, "v"))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Restore returned %v, want context.Canceled", err)
		}
		if left := fd.leftover(); len(left) > 0 {
			t.Errorf("containers left behind: %v", left)
		}
	})
}

// backupThroughFake backs up a volume holding one file f with content.
func backupThroughFake(t *testing.T, repo *ark.Repository, content []byte) *ark.Snapshot {
	t.Helper()
	fd := newFakeDaemon(t)
	fd.handle("GET /containers/{id}/archive", serveArchive(volumeArchive(t, content), 0))
	snap, err := repo.Backup(context.Background(), NewVolumeSource(fd.client, "v"))
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	return snap
}

// TestClientOptionsWithoutEngine backs up a volume through a Client of its
// own, given a mirror helper image and a logger without an Engine.
func TestClientOptionsWithoutEngine(t *testing.T) {
	const mirror = "mirror-busybox:stable"
	fd := newFakeDaemon(t)
	fd.handle("GET /containers/{id}/archive", serveArchive(volumeArchive(t, []byte("x")), 0))
	var mu sync.Mutex
	var images []string
	fd.handle("GET /images/{name}/json", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		images = append(images, r.PathValue("name"))
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"Id": "sha256:helper"})
	})
	fd.handle("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Image string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode create: %v", err)
		}
		mu.Lock()
		images = append(images, req.Image)
		mu.Unlock()
		fd.create(w, r)
	})

	var logs bytes.Buffer
	c, err := NewClient(fd.addr,
		WithClientHelperImage(mirror),
		WithClientLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()
	if _, err := testRepo(t, arkmem.New()).Backup(context.Background(), NewVolumeSource(c, "v")); err != nil {
		t.Fatalf("Backup: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(images) == 0 {
		t.Fatal("the daemon saw no image")
	}
	for _, img := range images {
		if img != mirror {
			t.Errorf("helper image %q, want %q", img, mirror)
		}
	}
	if !strings.Contains(logs.String(), "starting streaming backup") {
		t.Errorf("the client logger got nothing of the backup: %q", logs.String())
	}
}

// TestHelperCallsKeepTheTimeout hangs one daemon call around the stream at a
// time and checks the backup or restore fails once the container timeout
// passes.
func TestHelperCallsKeepTheTimeout(t *testing.T) {
	hangCreate := func(fd *fakeDaemon, cmd string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			got, err := createCmd(r)
			if err != nil || got == cmd {
				fd.hang(w, r)
				return
			}
			fd.create(w, r)
		}
	}
	for _, tc := range []struct {
		name    string
		restore bool
		pattern string
		handler func(fd *fakeDaemon) http.HandlerFunc
	}{
		{"backup image pull", false, "GET /images/{name}/json", func(*fakeDaemon) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }
		}},
		{"backup create", false, "POST /containers/create", func(fd *fakeDaemon) http.HandlerFunc {
			return fd.hang
		}},
		{"restore clear create", true, "POST /containers/create", func(fd *fakeDaemon) http.HandlerFunc {
			return hangCreate(fd, "sh -c "+clearScript)
		}},
		{"restore clear wait", true, "POST /containers/{id}/wait", func(fd *fakeDaemon) http.HandlerFunc {
			return fd.hang
		}},
		{"restore extract create", true, "POST /containers/create", func(fd *fakeDaemon) http.HandlerFunc {
			return hangCreate(fd, "true")
		}},
		{"restore root archive", true, "PUT /containers/{id}/archive", func(fd *fakeDaemon) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("path") == "/" {
					fd.hang(w, r)
					return
				}
				receiveArchive(make(chan []byte, 1), 0)(w, r)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testRepo(t, arkmem.New())
			var snap *ark.Snapshot
			if tc.restore {
				snap = backupThroughFake(t, repo, []byte("x"))
			}

			fd := newFakeDaemon(t)
			fd.client.timeout = shortTimeout
			fd.handle(tc.pattern, tc.handler(fd))
			fd.handle("POST /images/create", fd.hang)

			start := time.Now()
			var err error
			if tc.restore {
				_, err = repo.Restore(context.Background(), snap.ID, NewVolumeSink(fd.client, "v"))
			} else {
				_, err = repo.Backup(context.Background(), NewVolumeSource(fd.client, "v"))
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v, want context.DeadlineExceeded", err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("returned after %v, the timeout is %v", d, shortTimeout)
			}
			if left := fd.leftover(); len(left) > 0 {
				t.Errorf("containers left behind: %v", left)
			}
		})
	}
}

// TestRestoreSetsTheRootOfTheVolumeLast: the daemon passes over an entry "./"
// in the archive it extracts into the volume, so the root of the volume gets
// its owner, mode and mtime from a second archive, extracted into the
// directory above the mount point once the first is in.
func TestRestoreSetsTheRootOfTheVolumeLast(t *testing.T) {
	repo := testRepo(t, arkmem.New())
	snap := backupThroughFake(t, repo, []byte("x"))

	type put struct {
		path    string
		entries []tar.Header
	}
	var mu sync.Mutex
	var puts []put
	fd := newFakeDaemon(t)
	fd.handle("PUT /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		p := put{path: r.URL.Query().Get("path")}
		for tr := tar.NewReader(r.Body); ; {
			hdr, err := tr.Next()
			if err != nil {
				break
			}
			p.entries = append(p.entries, *hdr)
		}
		mu.Lock()
		puts = append(puts, p)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	if _, err := repo.Restore(context.Background(), snap.ID, NewVolumeSink(fd.client, "v")); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if len(puts) != 2 || puts[0].path != "/data" || len(puts[0].entries) != 1 || puts[0].entries[0].Name != "f" {
		t.Fatalf("the daemon got %+v, want the file f into /data and then the root", puts)
	}
	if puts[1].path != "/" || len(puts[1].entries) != 1 {
		t.Fatalf("the root went to the daemon as %+v, want one entry into /", puts[1])
	}
	root := puts[1].entries[0]
	owner := root.Uid == 472 && root.Gid == 473
	if root.Name != "data/" || root.Typeflag != tar.TypeDir || root.Mode != 0o750 || !owner ||
		!root.ModTime.Equal(time.Unix(1e9, 0)) {
		t.Errorf("the root entry is %+v, want the directory data/ with 472:473, 0750 and the mtime of the backup", root)
	}
	if left := fd.leftover(); len(left) > 0 {
		t.Errorf("containers left behind: %v", left)
	}

	// A restore of some paths gets no root from the core, so none is set.
	puts = nil
	_, err := repo.Restore(context.Background(), snap.ID, NewVolumeSink(fd.client, "v"), ark.WithRestorePaths("f"))
	if err != nil || len(puts) != 1 || puts[0].path != "/data" {
		t.Errorf("a restore of the path f: %v, the daemon got %+v, want one archive into /data", err, puts)
	}
}

// TestRestoreReportsWhatEndedTheExtraction lets the daemon refuse the archive
// midway and checks the restore names the daemon's reason, not the closed
// pipe the aborted request leaves behind.
func TestRestoreReportsWhatEndedTheExtraction(t *testing.T) {
	// More than the server reads of an unread body before it answers, so
	// the answer arrives while the sink still writes.
	content := make([]byte, 1<<20)
	_, _ = rand.Read(content)
	repo := testRepo(t, arkmem.New())
	snap := backupThroughFake(t, repo, content)

	fd := newFakeDaemon(t)
	fd.handle("PUT /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		_, _ = r.Body.Read(make([]byte, pieceSize))
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "no space left on device"})
	})

	_, err := repo.Restore(context.Background(), snap.ID, NewVolumeSink(fd.client, "v"))
	if err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Fatalf("Restore returned %v, want the daemon's message", err)
	}
	if left := fd.leftover(); len(left) > 0 {
		t.Errorf("containers left behind: %v", left)
	}
}

// TestFailedRestoreContainerFailsReceive hangs the create of the restore
// container and checks the first entry already fails, so a restore does not
// fetch the whole snapshot before it reports the failure.
func TestFailedRestoreContainerFailsReceive(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.client.timeout = shortTimeout
	fd.handle("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		if cmd, err := createCmd(r); err != nil || cmd == "true" {
			fd.hang(w, r)
			return
		}
		fd.create(w, r)
	})

	ctx := context.Background()
	sink := NewVolumeSink(fd.client, "v")
	if err := sink.Open(ctx, ark.SourceMeta{Type: SourceTypeDockerVolume}); err != nil {
		t.Fatalf("Open: %v", err)
	}
	entry := ark.FileInfo{Path: "f", Type: ark.FileTypeRegular, Mode: 0o644, Size: 1}
	if err := sink.Receive(ctx, entry, strings.NewReader("x")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Receive returned %v, want context.DeadlineExceeded", err)
	}
	if err := sink.Close(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Close returned %v, want context.DeadlineExceeded", err)
	}
}

// TestCleanupCallsAreBounded hangs the stop and the removal of a helper
// container whose wait timed out and checks the restore still returns.
func TestCleanupCallsAreBounded(t *testing.T) {
	repo := testRepo(t, arkmem.New())
	snap := backupThroughFake(t, repo, []byte("x"))

	fd := newFakeDaemon(t)
	fd.client.timeout = shortTimeout
	fd.handle("POST /containers/{id}/wait", fd.hang)
	fd.handle("POST /containers/{id}/stop", fd.hang)
	fd.handle("DELETE /containers/{id}", fd.hang)

	start := time.Now()
	_, err := repo.Restore(context.Background(), snap.ID, NewVolumeSink(fd.client, "v"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > hangLimit/2 {
		t.Errorf("returned after %v, the stop and the removal have %v each", d, shortTimeout)
	}
}

// TestFailedClearFailsRestore lets the clear container exit non-zero and
// checks Open and a restore through it fail on one line with the first line
// the helper wrote and the state the volume is left in, and that no archive
// reaches the volume.
func TestFailedClearFailsRestore(t *testing.T) {
	repo := testRepo(t, arkmem.New())
	snap := backupThroughFake(t, repo, []byte("x"))

	fd := newFakeDaemon(t)
	const stderr = "find: /data/f: Read-only file system"
	const output = stderr + "\nfind: /data/g: Read-only file system\n"
	fd.handle("POST /containers/{id}/wait", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"StatusCode": 1})
	})
	fd.handle("GET /containers/{id}/logs", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		hdr := []byte{2, 0, 0, 0, 0, 0, 0, byte(len(output))}
		_, _ = w.Write(append(hdr, output...))
	})
	var uploads atomic.Int32
	fd.handle("PUT /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		uploads.Add(1)
		receiveArchive(make(chan []byte, 1), 0)(w, r)
	})

	check := func(name string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "could not clear volume v, it is incomplete") ||
			!strings.Contains(err.Error(), stderr) {
			t.Fatalf("%s returned %v, want the clear failure with the helper's message", name, err)
		}
		if strings.Contains(err.Error(), "\n") || strings.Contains(err.Error(), "/data/g") {
			t.Errorf("%s: the error carries more than the first line of the output: %q", name, err)
		}
		if strings.Count(err.Error(), "arkdocker:") != 1 {
			t.Errorf("%s: the error repeats the package prefix: %q", name, err)
		}
	}
	sink := NewVolumeSink(fd.client, "v")
	check("Open", sink.Open(context.Background(), ark.SourceMeta{Type: SourceTypeDockerVolume}))
	_, err := repo.Restore(context.Background(), snap.ID, NewVolumeSink(fd.client, "v"))
	check("Restore", err)
	if n := uploads.Load(); n != 0 {
		t.Errorf("%d archives uploaded after a failed clear, want none", n)
	}
	if left := fd.leftover(); len(left) > 0 {
		t.Errorf("containers left behind: %v", left)
	}
}

// TestClearThatNeverRanClaimsNoLoss refuses the create of the clear container
// and checks the error does not say the volume lost anything.
func TestClearThatNeverRanClaimsNoLoss(t *testing.T) {
	fd := newFakeDaemon(t)
	fd.handle("POST /containers/create", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "no"})
	})
	err := fd.client.clearVolume(context.Background(), "v")
	if err == nil || !strings.Contains(err.Error(), "could not clear volume v") || errors.Is(err, errExited) ||
		strings.Contains(err.Error(), "incomplete") {
		t.Errorf("got %v, want a clear failure that claims nothing about the contents", err)
	}
}

func TestFirstLineIsBounded(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{" a b \n", "a b"},
		{"a\r\nb\n", "a ... (more in the log)"},
		{strings.Repeat("x", maxOutputLen+1), strings.Repeat("x", maxOutputLen) + " ... (more in the log)"},
		{strings.Repeat("x", maxOutputLen-1) + "é", strings.Repeat("x", maxOutputLen-1) + " ... (more in the log)"},
	} {
		if got := firstLine(tc.in); got != tc.want {
			t.Errorf("firstLine(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
