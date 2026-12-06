package arkfs_test

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
)

// TestRestoreAppliesTheRootOnlyToADirectoryItMade: the source directory
// itself, mode, owner, mtime and xattr, comes back on a target the restore
// created. A target that was there before keeps its own, and so does one a
// restore of some paths created.
func TestRestoreAppliesTheRootOnlyToADirectoryItMade(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t)

	src := filepath.Join(t.TempDir(), "src")
	writeTree(t, src, "sub/f", "top")
	xattr := unix.Setxattr(src, "user.k", []byte("v"), 0) == nil
	if !xattr {
		t.Log("the file system takes no user xattrs, the root is restored without one")
	}
	uid, gid := os.Getuid(), os.Getgid()
	if uid == 0 {
		uid, gid = 472, 473
		if err := os.Chown(src, uid, gid); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(src, 0o775); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2001, 2, 3, 4, 5, 6, 789, time.UTC)
	if err := os.Chtimes(src, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	snap, err := arkfs.Backup(ctx, repo, src)
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}

	// like reports whether dir carries the metadata of the source directory.
	like := func(dir string) (mode, owner, time, attr bool) {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		buf := make([]byte, 8)
		n, err := unix.Getxattr(dir, "user.k", buf)
		return fi.Mode().Perm() == 0o775, int(st.Uid) == uid && int(st.Gid) == gid, fi.ModTime().Equal(mtime),
			err == nil && string(buf[:n]) == "v"
	}

	made := filepath.Join(t.TempDir(), "parent", "made")
	if _, err := arkfs.Restore(ctx, repo, snap.ID, made); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	mode, owner, at, attr := like(made)
	if !mode || !owner || !at || attr != xattr {
		t.Errorf("a target the restore made: mode %v, owner %v, mtime %v, xattr %v (source has one: %v), "+
			"want all of the source", mode, owner, at, attr, xattr)
	}
	if _, err := os.Stat(filepath.Join(made, "sub", "f")); err != nil {
		t.Errorf("the restore left out an entry: %v", err)
	}

	existing := t.TempDir()
	if err := os.Chmod(existing, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := arkfs.Restore(ctx, repo, snap.ID, existing); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	mode, owner, at, attr = like(existing)
	if mode || at || attr || (os.Getuid() == 0 && owner) {
		t.Errorf("a target that was there: mode %v, owner %v, mtime %v, xattr %v, want none of the source",
			mode, owner, at, attr)
	}

	some := filepath.Join(t.TempDir(), "some")
	if _, err := arkfs.Restore(ctx, repo, snap.ID, some, ark.WithRestorePaths("sub")); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	mode, owner, at, attr = like(some)
	if mode || at || attr || (os.Getuid() == 0 && owner) {
		t.Errorf("a restore of some paths: mode %v, owner %v, mtime %v, xattr %v, want none of the source",
			mode, owner, at, attr)
	}
}
