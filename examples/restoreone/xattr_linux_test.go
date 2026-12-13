package main

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestRestoreOneKeepsXattrs needs a file system that takes user xattrs.
func TestRestoreOneKeepsXattrs(t *testing.T) {
	dir := t.TempDir()
	want := []byte("from the backup")
	repo, id, _ := backupSite(t, dir, func(file string) {
		if err := syscall.Setxattr(file, "user.note", want, 0); err != nil {
			t.Skipf("no user xattrs here: %v", err)
		}
	})

	to := filepath.Join(dir, "out", "style.css")
	if err := restoreOne(t.Context(), repo, id, "css/site.css", to); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := syscall.Getxattr(to, "user.note", buf)
	if err != nil || !bytes.Equal(buf[:n], want) {
		t.Errorf("user.note = %q, %v; want %q", buf[:n], err, want)
	}
	if _, err := os.Stat(to); err != nil {
		t.Fatal(err)
	}
}
