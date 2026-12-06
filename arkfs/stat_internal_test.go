package arkfs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alexjoedt/ark"
)

// TestCloseIgnoresTheCtimeOfADatalessFile: the read of a dataless file
// downloads it, so only a file the walk saw with its content is reported for
// a ctime that moved alone.
func TestCloseIgnoresTheCtimeOfADatalessFile(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"cloud", "local"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	src, err := NewSource(root)
	if err != nil {
		t.Fatal(err)
	}
	fs, ok := src.(*fileSource)
	if !ok {
		t.Fatalf("NewSource returned %T", src)
	}
	fs.dataless = func(fi os.FileInfo) bool { return fi.Name() == "cloud" }

	// Past the timestamp granularity of the file system.
	time.Sleep(20 * time.Millisecond)
	closed := map[string]error{}
	err = src.Walk(context.Background(), func(e ark.FileInfo, open func() (io.ReadCloser, error)) error {
		if open == nil {
			return nil // the root directory
		}
		rc, err := open()
		if err != nil {
			return err
		}
		if err := os.Chmod(filepath.Join(root, e.Path), 0o640); err != nil {
			return err
		}
		closed[e.Path] = rc.Close()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if closed["cloud"] != nil {
		t.Errorf("dataless file: Close = %v, want nil", closed["cloud"])
	}
	if !errors.Is(closed["local"], ark.ErrEntryChanged) {
		t.Errorf("file with content: Close = %v, want ErrEntryChanged", closed["local"])
	}
}

// TestCloseReportsAFileItCannotStatAsChanged: without the second stat nothing
// says the bytes read are the file the walk saw.
func TestCloseReportsAFileItCannotStatAsChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	walked, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := (&walkedFile{f: f, walked: walked}).Close(); !errors.Is(err, ark.ErrEntryChanged) {
		t.Errorf("Close = %v, want ErrEntryChanged", err)
	}
}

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
