package arkfs_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
)

// swapSource runs swap right before the open of the entry at path, which is
// the gap between the walk's lstat and the read that an attacker races.
type swapSource struct {
	ark.Source

	path string
	swap func()
}

func (s swapSource) Walk(ctx context.Context, fn ark.WalkFunc) error {
	return s.Source.Walk(ctx, func(e ark.FileInfo, open func() (io.ReadCloser, error)) error {
		if e.Path != s.path || open == nil {
			return fn(e, open)
		}
		return fn(e, func() (io.ReadCloser, error) {
			s.swap()
			return open()
		})
	})
}

// swapTree writes the tree every swap test backs up: the victim between two
// files that stay as they are.
func swapTree(t *testing.T) (src, victim string) {
	t.Helper()
	src = t.TempDir()
	for name, content := range map[string]string{"a": "first", "victim": "walked", "z": "last"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return src, filepath.Join(src, "victim")
}

// backupSwapped backs up src while swap replaces the victim before its open.
// A backup that is still running after 10 s is an error: an open that follows
// the swap can block for good.
func backupSwapped(
	ctx context.Context, t *testing.T, repo *ark.Repository, src string, swap func(),
) (*ark.Snapshot, error) {
	t.Helper()
	inner, err := arkfs.NewSource(src)
	if err != nil {
		t.Fatalf("NewSource: %v", err)
	}
	type result struct {
		snap *ark.Snapshot
		err  error
	}
	done := make(chan result, 1)
	go func() {
		snap, err := repo.Backup(ctx, swapSource{Source: inner, path: "victim", swap: swap})
		done <- result{snap, err}
	}()
	select {
	case r := <-done:
		return r.snap, r.err
	case <-time.After(10 * time.Second):
		return nil, errors.New("the backup blocks on the swapped entry")
	}
}

func TestBackupSkipsAFileSwappedBeforeItsOpen(t *testing.T) {
	const secret = "outside bytes that no snapshot may hold"

	tests := []struct {
		name string
		swap func(t *testing.T, victim string) error
		// want is the reason the warning gives. Some checks of the open share
		// a reason, so it pins the kind of refusal, not which check made it.
		want string
	}{
		{"symlink to an outside file", func(t *testing.T, victim string) error {
			outside := filepath.Join(t.TempDir(), "shadow")
			if err := os.WriteFile(outside, []byte(secret), 0o600); err != nil {
				return err
			}
			if err := os.Remove(victim); err != nil {
				return err
			}
			return os.Symlink(outside, victim)
		}, "holds a symlink now"},
		{"fifo", func(_ *testing.T, victim string) error {
			if err := os.Remove(victim); err != nil {
				return err
			}
			return unix.Mkfifo(victim, 0o600)
		}, "no longer a regular file"},
		{"another file", func(t *testing.T, victim string) error {
			other := filepath.Join(t.TempDir(), "other")
			if err := os.WriteFile(other, []byte(secret), 0o600); err != nil {
				return err
			}
			// Both exist at once, so the new one has another inode.
			return os.Rename(other, victim)
		}, "another file took its place"},
		{"removed", func(_ *testing.T, victim string) error {
			return os.Remove(victim)
		}, "it is gone"},
		{"parent is a symlink to an outside directory", func(t *testing.T, victim string) error {
			outside := t.TempDir()
			if err := os.WriteFile(filepath.Join(outside, "victim"), []byte(secret), 0o600); err != nil {
				return err
			}
			src := filepath.Dir(victim)
			if err := os.Rename(src, src+".walked"); err != nil {
				return err
			}
			if err := os.Symlink(outside, src); err != nil {
				return err
			}
			// The files after the victim are still read through the root.
			for _, name := range []string{"a", "z"} {
				if err := os.Link(filepath.Join(src+".walked", name), filepath.Join(outside, name)); err != nil {
					return err
				}
			}
			return nil
		}, "another file took its place"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			repo := openRepo(t)
			src, victim := swapTree(t)

			// The swap runs on the backup's goroutine, where t.Fatal would
			// only end that goroutine and leave the test waiting.
			snap, err := backupSwapped(ctx, t, repo, src, func() {
				if err := tt.swap(t, victim); err != nil {
					t.Errorf("swap: %v", err)
				}
			})
			if err != nil {
				t.Fatalf("Backup: %v, want a snapshot with a warning", err)
			}
			if len(snap.Warnings) != 1 || snap.Stats.Warnings != 1 {
				t.Fatalf("Warnings = %v, count %d, want one", snap.Warnings, snap.Stats.Warnings)
			}
			if w := snap.Warnings[0]; !errors.Is(w, ark.ErrEntryChanged) || !strings.HasPrefix(w.Error(), "victim: ") {
				t.Errorf("warning %q, want one naming victim and wrapping ErrEntryChanged", w)
			}
			if w := snap.Warnings[0].Error(); !strings.Contains(w, tt.want) {
				t.Errorf("warning %q, want the reason %q", w, tt.want)
			}

			stored := map[string]string{}
			dst := t.TempDir()
			if _, err := arkfs.Restore(ctx, repo, snap.ID, dst); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			entries, err := os.ReadDir(dst)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				data, err := os.ReadFile(filepath.Join(dst, e.Name()))
				if err != nil {
					t.Fatal(err)
				}
				stored[e.Name()] = string(data)
			}
			if len(stored) != 2 || stored["a"] != "first" || stored["z"] != "last" {
				t.Errorf("the snapshot holds %q, want a and z only", stored)
			}
		})
	}
}

// TestBackupReturnsFromASwappedFifoAfterCancel: before, the open of a fifo
// without a writer blocked past the cancel, with the repository lock held.
func TestBackupReturnsFromASwappedFifoAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo := openRepo(t)
	src, victim := swapTree(t)

	var cancelled time.Time
	_, err := backupSwapped(ctx, t, repo, src, func() {
		if err := os.Remove(victim); err != nil {
			t.Error(err)
		}
		if err := unix.Mkfifo(victim, 0o600); err != nil {
			t.Error(err)
		}
		cancelled = time.Now()
		cancel()
	})
	if took := time.Since(cancelled); took > time.Second {
		t.Errorf("the backup returned %v after the cancel, want within 1 s", took)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Backup: %v, want context.Canceled", err)
	}
}
