package arkdocker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkmem"
)

const (
	// shortTimeout stands in for containerTimeout; the slow daemon below
	// takes several times as long to move a volume.
	shortTimeout = 50 * time.Millisecond
	pieceDelay   = 30 * time.Millisecond
	pieceSize    = 4 << 10
)

// volumeArchive returns the archive the daemon sends for a volume holding
// one file f with content.
func volumeArchive(t *testing.T, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdrs := []*tar.Header{
		{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o755},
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
// hands what arrived to got.
func receiveArchive(got chan<- []byte, delay time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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

		// The transport closes the request body on cancel, so the sink
		// sees a closed pipe rather than the cancellation.
		if _, err := repo.Restore(ctx, snap.ID, NewVolumeSink(fd.client, "v")); err == nil {
			t.Fatal("Restore succeeded although its context was cancelled mid-stream")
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
			return hangCreate(fd, "sh -c rm -rf /data/* /data/.[!.]* /data/..?* 2>/dev/null || true")
		}},
		{"restore clear wait", true, "POST /containers/{id}/wait", func(fd *fakeDaemon) http.HandlerFunc {
			return fd.hang
		}},
		{"restore extract create", true, "POST /containers/create", func(fd *fakeDaemon) http.HandlerFunc {
			return hangCreate(fd, "true")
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
