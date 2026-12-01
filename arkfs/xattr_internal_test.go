package arkfs

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestReadXattrsDoesNotFollowASymlink: the walk reads the xattrs of a file or
// directory by path after its lstat. A symlink swapped in between must not
// yield the attributes of the file it points at.
func TestReadXattrsDoesNotFollowASymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(outside, "user.secret", []byte("v"), 0); err != nil {
		t.Skipf("the file system takes no user xattrs: %v", err)
	}
	if got, err := readXattrs(outside); err != nil || string(got["user.secret"]) != "v" {
		t.Fatalf("readXattrs of the file = %v, %v, want user.secret", got, err)
	}

	swapped := filepath.Join(dir, "walked")
	if err := os.Symlink(outside, swapped); err != nil {
		t.Fatal(err)
	}
	got, err := readXattrs(swapped)
	if err != nil {
		t.Fatalf("readXattrs: %v", err)
	}
	if _, leaked := got["user.secret"]; leaked {
		t.Errorf("readXattrs of a symlink = %v, the attributes of its target", got)
	}
}
