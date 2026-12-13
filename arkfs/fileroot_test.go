package arkfs_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkfs"
)

// TestBackupOfAFile: a regular file as the root is the one entry under its
// name, with its metadata, and a restore writes dest/name with it.
func TestBackupOfAFile(t *testing.T) {
	ctx := context.Background()
	repo := openRepo(t)

	file := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(file, []byte("127.0.0.1 localhost\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	xattr := unix.Setxattr(file, "user.k", []byte("v"), 0) == nil
	uid, gid := os.Getuid(), os.Getgid()
	if uid == 0 {
		uid, gid = 472, 473
		if err := os.Chown(file, uid, gid); err != nil {
			t.Fatal(err)
		}
	}
	mtime := time.Date(2001, 2, 3, 4, 5, 6, 789, time.UTC)
	if err := os.Chtimes(file, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	src, err := arkfs.NewSource(file)
	if err != nil {
		t.Fatalf("NewSource: %v", err)
	}
	if m := src.Meta(); m.Name != file || m.Labels["ark/path"] != file {
		t.Errorf("name %q, ark/path %q, want both %q", m.Name, m.Labels["ark/path"], file)
	}
	named, err := arkfs.NewSource(file, arkfs.WithName("hosts"))
	if err != nil {
		t.Fatal(err)
	}
	if m := named.Meta(); m.Name != "hosts" || m.Labels["ark/path"] != file {
		t.Errorf("WithName: name %q, ark/path %q", m.Name, m.Labels["ark/path"])
	}

	snap, err := repo.Backup(ctx, src)
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if snap.Stats.FileCount != 1 || snap.Stats.DirCount != 0 {
		t.Errorf("files %d, dirs %d, want 1 and 0", snap.Stats.FileCount, snap.Stats.DirCount)
	}

	dst := t.TempDir()
	if _, err := arkfs.Restore(ctx, repo, snap.ID, dst); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	got := filepath.Join(dst, "hosts")
	data, err := os.ReadFile(got)
	if err != nil || string(data) != "127.0.0.1 localhost\n" {
		t.Fatalf("restored %q (%v)", data, err)
	}
	fi, err := os.Lstat(got)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	if fi.Mode().Perm() != 0o640 || !fi.ModTime().Equal(mtime) || int(st.Uid) != uid || int(st.Gid) != gid {
		t.Errorf("restored mode %v, mtime %v, owner %d:%d, want 0640, %v, %d:%d",
			fi.Mode().Perm(), fi.ModTime(), st.Uid, st.Gid, mtime, uid, gid)
	}
	buf := make([]byte, 8)
	n, err := unix.Getxattr(got, "user.k", buf)
	if attr := err == nil && string(buf[:n]) == "v"; attr != xattr {
		t.Errorf("restored xattr %v, source has one: %v", attr, xattr)
	}

	again, err := repo.Backup(ctx, src)
	if err != nil {
		t.Fatalf("second Backup: %v", err)
	}
	if again.Stats.FilesUnchanged != 1 || again.Stats.ChunksNew != 0 {
		t.Errorf("second backup: unchanged %d, new chunks %d, want 1 and 0",
			again.Stats.FilesUnchanged, again.Stats.ChunksNew)
	}
}

// TestFileRootOptions: exclude patterns on a file root fail, WithExcludeDir
// has no effect there, and a root that is neither file nor directory fails.
func TestFileRootOptions(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := arkfs.NewSource(file, arkfs.WithExclude("*.tmp")); err == nil {
		t.Error("NewSource took an exclude pattern on a file root")
	}
	src, err := arkfs.NewSource(file, arkfs.WithExcludeDir(dir))
	if err != nil {
		t.Fatalf("NewSource with WithExcludeDir on a file root: %v", err)
	}
	var paths []string
	err = src.Walk(context.Background(), func(fi ark.FileInfo, _ func() (io.ReadCloser, error)) error {
		paths = append(paths, fi.Path)
		return nil
	})
	if err != nil || len(paths) != 1 || paths[0] != "f" {
		t.Errorf("walk with WithExcludeDir yielded %q (%v), want only f", paths, err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := arkfs.NewSource(fifo); err == nil {
		t.Error("NewSource took a fifo as its root")
	}

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(file, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(file, "sub", "g"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	paths = nil
	err = src.Walk(context.Background(), func(fi ark.FileInfo, _ func() (io.ReadCloser, error)) error {
		paths = append(paths, fi.Path)
		return nil
	})
	if err == nil {
		t.Errorf("walk of a file root that became a directory yielded %q, want an error", paths)
	}
}

// TestSymlinkRoot: a symlink at the root is followed to a directory or a
// regular file, symlinks below it stay links, the name and ark/path label are
// the link's path, and a dangling link fails with a message that says so.
func TestSymlinkRoot(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.MkdirAll(filepath.Join(target, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "sub", "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub/f", filepath.Join(target, "inner")); err != nil {
		t.Fatal(err)
	}
	walk := func(src ark.Source) map[string]ark.FileType {
		t.Helper()
		got := map[string]ark.FileType{}
		err := src.Walk(ctx, func(fi ark.FileInfo, _ func() (io.ReadCloser, error)) error {
			got[fi.Path] = fi.Type
			return nil
		})
		if err != nil {
			t.Fatalf("Walk: %v", err)
		}
		return got
	}

	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	src, err := arkfs.NewSource(link)
	if err != nil {
		t.Fatalf("NewSource on a symlink to a directory: %v", err)
	}
	if m := src.Meta(); m.Name != link || m.Labels["ark/path"] != link {
		t.Errorf("name %q, ark/path %q, want both %q", m.Name, m.Labels["ark/path"], link)
	}
	got := walk(src)
	if got["."] != ark.FileTypeDirectory || got["sub/f"] != ark.FileTypeRegular ||
		got["inner"] != ark.FileTypeSymlink || len(got) != 4 {
		t.Errorf("walk of a directory link yielded %v", got)
	}

	flink := filepath.Join(base, "flink")
	if err := os.Symlink(filepath.Join(target, "sub", "f"), flink); err != nil {
		t.Fatal(err)
	}
	fsrc, err := arkfs.NewSource(flink)
	if err != nil {
		t.Fatalf("NewSource on a symlink to a file: %v", err)
	}
	if m := fsrc.Meta(); m.Name != flink {
		t.Errorf("file link name %q, want %q", m.Name, flink)
	}
	if got := walk(fsrc); len(got) != 1 || got["flink"] != ark.FileTypeRegular {
		t.Errorf("walk of a file link yielded %v, want only flink", got)
	}
	repo := openRepo(t)
	snap, err := repo.Backup(ctx, fsrc)
	if err != nil || snap.Stats.FileCount != 1 {
		t.Errorf("Backup of a file link: %+v (%v)", snap.Stats, err)
	}

	dangling := filepath.Join(base, "dangling")
	if err := os.Symlink(filepath.Join(base, "gone"), dangling); err != nil {
		t.Fatal(err)
	}
	if _, err := arkfs.NewSource(dangling); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("NewSource on a dangling symlink: %v, want an error naming the symlink", err)
	}

	moving := filepath.Join(base, "moving")
	if err := os.Symlink(target, moving); err != nil {
		t.Fatal(err)
	}
	msrc, err := arkfs.NewSource(moving)
	if err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(base, "fifo")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{filepath.Join(target, "sub", "f"), fifo} {
		if err := os.Remove(moving); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, moving); err != nil {
			t.Fatal(err)
		}
		err := msrc.Walk(ctx, func(fi ark.FileInfo, _ func() (io.ReadCloser, error)) error {
			t.Errorf("walk of a directory link retargeted to %s yielded %q", to, fi.Path)
			return nil
		})
		if err == nil {
			t.Errorf("walk of a directory link retargeted to %s succeeded", to)
		}
	}
}
