package arkfs

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestChmodPinnedFollowsNoSymlink: the chmod of a kernel without fchmodat2
// reaches a fifo by its name and leaves alone what a symlink points at.
func TestChmodPinnedFollowsNoSymlink(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "p")
	if err := unix.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("p", filepath.Join(dir, "l")); err != nil {
		t.Fatal(err)
	}
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := chmodPinned(int(d.Fd()), "p", 0o666); err != nil {
		t.Fatalf("chmodPinned: %v", err)
	}
	if err := chmodPinned(int(d.Fd()), "l", 0o600); err == nil {
		t.Error("chmodPinned of a symlink passed")
	}
	if got := mustStat(t, pipe).Mode().Perm(); got != 0o666 {
		t.Errorf("the fifo has mode %v, want 0666", got)
	}
}
