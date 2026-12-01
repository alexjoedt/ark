package arkfs_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alexjoedt/ark/arkfs"
)

// lease takes a write lease on path, as Samba does for a client's oplock, and
// returns its release. Until then a non-blocking open of path fails with
// EWOULDBLOCK, and the first such open starts the lease break.
func lease(path string) (release func() error, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if _, err := unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_WRLCK); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f.Close, nil
}

// TestBackupWaitsForALeaseBreak: the open that refuses to wait on a fifo must
// still wait for a lease holder to let go, as a plain open does.
func TestBackupWaitsForALeaseBreak(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t)
	src, victim := swapTree(t)

	var leaseErr error
	snap, err := backupSwapped(ctx, t, repo, src, func() {
		release, err := lease(victim)
		if err != nil {
			leaseErr = err
			return
		}
		time.AfterFunc(200*time.Millisecond, func() { _ = release() })
	})
	if leaseErr != nil {
		t.Skipf("the file system grants no lease: %v", leaseErr)
	}
	if err != nil {
		t.Fatalf("Backup: %v, want the leased file read after the break", err)
	}
	if len(snap.Warnings) != 0 {
		t.Errorf("Warnings = %v, want none", snap.Warnings)
	}
	dst := t.TempDir()
	if _, err := arkfs.Restore(ctx, repo, snap.ID, dst); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "victim")); err != nil || string(got) != "walked" {
		t.Errorf("the restored victim = %q, %v, want its content", got, err)
	}
}

// TestBackupReturnsFromALeasedFileAfterCancel: the wait for the lease break
// ends with the context, so a holder that never lets go cannot keep the
// repository lock.
func TestBackupReturnsFromALeasedFileAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo := openRepo(t)
	src, victim := swapTree(t)

	var leaseErr error
	var cancelled time.Time
	_, err := backupSwapped(ctx, t, repo, src, func() {
		release, err := lease(victim)
		if err != nil {
			leaseErr = err
			return
		}
		t.Cleanup(func() { _ = release() })
		time.AfterFunc(100*time.Millisecond, func() {
			cancelled = time.Now()
			cancel()
		})
	})
	if leaseErr != nil {
		t.Skipf("the file system grants no lease: %v", leaseErr)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Backup: %v, want context.Canceled", err)
	}
	if took := time.Since(cancelled); took > time.Second {
		t.Errorf("the backup returned %v after the cancel, want within 1 s", took)
	}
}
