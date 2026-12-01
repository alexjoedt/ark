package arkfs

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestOpenWalkedReturnsABlockingDescriptor: O_NONBLOCK is there for the open
// alone, no read of the file may see it.
func TestOpenWalkedReturnsABlockingDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	walked, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := openWalked(t.Context(), path, walked)
	if err != nil {
		t.Fatalf("openWalked: %v", err)
	}
	defer f.Close()

	conn, err := f.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var flags int
	var ferr error
	err = conn.Control(func(fd uintptr) { flags, ferr = unix.FcntlInt(fd, unix.F_GETFL, 0) })
	if err != nil || ferr != nil {
		t.Fatalf("F_GETFL: %v, %v", err, ferr)
	}
	if flags&unix.O_NONBLOCK != 0 {
		t.Errorf("flags = %#o, O_NONBLOCK is still set", flags)
	}
}
