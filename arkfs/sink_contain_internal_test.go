package arkfs

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alexjoedt/ark"
)

// openSink returns a sink on root that the test closes.
func openSink(t *testing.T, root string) ark.Sink {
	t.Helper()
	sink, err := NewSink(root)
	if err != nil {
		t.Fatalf("NewSink: %v", err)
	}
	if err := sink.Open(context.Background(), ark.SourceMeta{Type: ark.SourceTypeFile}); err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = sink.Close() })
	return sink
}

// names lists what dir holds.
func names(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

// TestSinkKeepsAHostileTreeInsideRoot: a snapshot holds the directory A, the
// symlink a to a place outside and a hardlink A/x, which a restore creates
// last. On a filesystem that folds A onto a, the symlink takes the place of
// the still empty directory, and a sink that compares names as bytes writes
// A/x through it. The entry has to fail there, and land in A where the names
// are two.
func TestSinkKeepsAHostileTreeInsideRoot(t *testing.T) {
	ctx := context.Background()
	root, outside := t.TempDir(), t.TempDir()
	sink := openSink(t, root)
	var linkErr error
	for _, e := range []ark.FileInfo{
		{Path: "A", Type: ark.FileTypeDirectory, Mode: 0o755},
		{Path: "a", Type: ark.FileTypeSymlink, LinkDest: outside},
		{Path: "f", Type: ark.FileTypeRegular, Mode: 0o644},
		{Path: "A/x", Type: ark.FileTypeHardlink, Mode: 0o644, LinkDest: "f"},
	} {
		err := sink.Receive(ctx, e, nil)
		if e.Path == "A/x" {
			linkErr = err
		} else if err != nil {
			t.Fatalf("Receive(%s): %v", e.Path, err)
		}
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := names(t, outside); len(got) > 0 {
		t.Fatalf("the restore wrote %v outside its root", got)
	}
	fi, err := os.Lstat(filepath.Join(root, "A"))
	if err != nil {
		t.Fatal(err)
	}
	switch folded := fi.Mode()&os.ModeSymlink != 0; {
	case folded && (linkErr == nil || !strings.Contains(linkErr.Error(), `"A/x"`)):
		t.Errorf("A is the symlink a here, and Receive(A/x) = %v, want an error naming the entry", linkErr)
	case !folded && linkErr != nil:
		t.Errorf("Receive(A/x) = %v with A and a as two names", linkErr)
	case !folded:
		if _, err := os.Lstat(filepath.Join(root, "A", "x")); err != nil {
			t.Errorf("A/x is not in A: %v", err)
		}
	}
}

// TestSinkFailsAnEntryThroughASymlink: no entry is created, linked from or
// changed through a symlink below the root, whether the snapshot brought the
// symlink or the target held it, and the error names the entry.
func TestSinkFailsAnEntryThroughASymlink(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry ark.FileInfo
	}{
		{"file", ark.FileInfo{Path: "a/x", Type: ark.FileTypeRegular, Mode: 0o644}},
		{"directory", ark.FileInfo{Path: "a/d", Type: ark.FileTypeDirectory, Mode: 0o755}},
		{"symlink", ark.FileInfo{Path: "a/l", Type: ark.FileTypeSymlink, LinkDest: "f"}},
		{"hardlink", ark.FileInfo{Path: "a/h", Type: ark.FileTypeHardlink, Mode: 0o644, LinkDest: "f"}},
		{"fifo", ark.FileInfo{Path: "a/p", Type: ark.FileTypeFifo, Mode: 0o644}},
		{"hardlink target", ark.FileInfo{Path: "h", Type: ark.FileTypeHardlink, Mode: 0o644, LinkDest: "a/victim"}},
		{"hardlink to a symlink", ark.FileInfo{Path: "h", Type: ark.FileTypeHardlink, Mode: 0o644, LinkDest: "a"}},
		{"deeper", ark.FileInfo{Path: "d/a/sub/x", Type: ark.FileTypeRegular, Mode: 0o644}},
		{"the target's symlink", ark.FileInfo{Path: "u/x", Type: ark.FileTypeRegular, Mode: 0o644}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root, outside := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(outside, "victim"), []byte("v"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, "u")); err != nil {
				t.Fatal(err)
			}
			sink := openSink(t, root)
			for _, e := range []ark.FileInfo{
				{Path: "f", Type: ark.FileTypeRegular, Mode: 0o644},
				{Path: "a", Type: ark.FileTypeSymlink, LinkDest: outside},
				{Path: "d", Type: ark.FileTypeDirectory, Mode: 0o755},
				{Path: "d/a", Type: ark.FileTypeSymlink, LinkDest: outside},
			} {
				if err := sink.Receive(ctx, e, nil); err != nil {
					t.Fatalf("Receive(%s): %v", e.Path, err)
				}
			}
			named := tc.entry.Path
			if named == "h" {
				named = tc.entry.LinkDest
			}
			err := sink.Receive(ctx, tc.entry, nil)
			if err == nil || !strings.Contains(err.Error(), `"`+named+`"`) {
				t.Errorf("Receive(%s) = %v, want an error naming %s", tc.entry.Path, err, named)
			}
			if got := names(t, outside); len(got) != 1 {
				t.Errorf("outside holds %v after the restore, want victim alone", got)
			}
			if _, err := os.Lstat(filepath.Join(root, "h")); err == nil {
				t.Error("h was created from a symlink or a file outside the root")
			}
		})
	}
}

// TestSinkRefusesAPathOutOfRoot: the walk takes no ".." from a snapshot.
func TestSinkRefusesAPathOutOfRoot(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	if err := os.WriteFile(filepath.Join(parent, "victim"), []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	sink := openSink(t, filepath.Join(parent, "root"))
	for _, e := range []ark.FileInfo{
		{Path: "../x", Type: ark.FileTypeRegular, Mode: 0o644},
		{Path: "d/../../x", Type: ark.FileTypeDirectory, Mode: 0o755},
		{Path: "..", Type: ark.FileTypeDirectory, Mode: 0o700},
		{Path: "h", Type: ark.FileTypeHardlink, Mode: 0o644, LinkDest: "../victim"},
	} {
		if err := sink.Receive(ctx, e, nil); err == nil {
			t.Errorf("Receive(%s) of a %s passed", e.Path, e.Type)
		}
	}
	if got := names(t, parent); len(got) != 2 {
		t.Errorf("the directory above the root holds %v, want root and victim", got)
	}
	if got := names(t, filepath.Join(parent, "root")); len(got) > 0 {
		t.Errorf("the root holds %v, want nothing", got)
	}
}

// TestSinkWritesNoFileThroughWhatItCannotRemove: in a directory that refuses
// the unlink, the stale entry stays, and the create fails on it instead of
// writing what a symlink points at, a file that has a link outside the root,
// or a fifo, which no reader would ever open.
func TestSinkWritesNoFileThroughWhatItCannotRemove(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root removes an entry of a read-only directory")
	}
	for _, tc := range []struct {
		name  string
		stale func(victim, name string) error
	}{
		{"symlink", os.Symlink},
		{"hardlink", os.Link},
		{"fifo", func(_, name string) error { return syscall.Mkfifo(name, 0o600) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			victim := filepath.Join(outside, "victim")
			if err := os.WriteFile(victim, []byte("kept"), 0o600); err != nil {
				t.Fatal(err)
			}
			ro := filepath.Join(root, "ro")
			if err := os.Mkdir(ro, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := tc.stale(victim, filepath.Join(ro, "f")); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(ro, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
			sink := openSink(t, root)
			file := ark.FileInfo{Path: "ro/f", Type: ark.FileTypeRegular, Mode: 0o644}
			if err := sink.Receive(context.Background(), file, strings.NewReader("restored")); err == nil {
				t.Errorf("Receive passed with a %s under the name of the file", tc.name)
			}
			if got, err := os.ReadFile(victim); err != nil || string(got) != "kept" {
				t.Errorf("the file outside the root holds %q, %v", got, err)
			}
		})
	}
}

// TestSinkRestoresAgainIntoADirectoryWithoutOwnerAccess: a directory of an
// earlier restore that its owner cannot read, or cannot write, takes the next
// one, and ends with the mode of the snapshot.
func TestSinkRestoresAgainIntoADirectoryWithoutOwnerAccess(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root needs no permission")
	}
	for _, mode := range []os.FileMode{0o311, 0o555} {
		t.Run(mode.String(), func(t *testing.T) {
			root := t.TempDir()
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "d"), 0o755) })
			var paths map[string]string
			for range 2 {
				paths = receiveAll(t, root,
					ark.FileInfo{Path: "d", Type: ark.FileTypeDirectory, Mode: os.ModeDir | mode},
					ark.FileInfo{Path: "d/f", Type: ark.FileTypeRegular, Mode: 0o444},
					ark.FileInfo{Path: "d/l", Type: ark.FileTypeSymlink, LinkDest: "f"})
			}
			if got := mustStat(t, paths["d"]).Mode().Perm(); got != mode {
				t.Errorf("d has mode %v after the second restore, want %v", got, mode)
			}
			mustStat(t, paths["d/f"])
		})
	}
}

// TestSinkWalksDirectoriesItCannotRead: a root and a directory of the target
// that the user may search and not read lead to an entry, as they do on a
// path, and keep their mode.
func TestSinkWalksDirectoriesItCannotRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root needs no permission")
	}
	root := t.TempDir()
	sub := filepath.Join(root, "u")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{sub, root} {
		if err := os.Chmod(dir, 0o311); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = os.Chmod(root, 0o755)
		_ = os.Chmod(sub, 0o755)
	})
	paths := receiveAll(t, root,
		ark.FileInfo{Path: "u/f", Type: ark.FileTypeRegular, Mode: 0o644},
		ark.FileInfo{Path: "u/new/p", Type: ark.FileTypeFifo, Mode: 0o644, UID: os.Getuid(), GID: os.Getgid()})
	mustStat(t, paths["u/f"])
	mustStat(t, paths["u/new/p"])
	for _, dir := range []string{sub, root} {
		if got := mustStat(t, dir).Mode().Perm(); got != 0o311 {
			t.Errorf("%s has mode %v after the restore, want 0311", dir, got)
		}
	}
}

// TestSinkCloseReportsADirectoryItCannotReach: a directory that keeps the
// mode of its creation because the walk to it failed fails the Close.
func TestSinkCloseReportsADirectoryItCannotReach(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root needs no permission")
	}
	root := t.TempDir()
	sink := openSink(t, root)
	dir := ark.FileInfo{Path: "a/d", Type: ark.FileTypeDirectory, Mode: 0o700}
	if err := sink.Receive(context.Background(), dir, nil); err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := os.Chmod(filepath.Join(root, "a"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "a"), 0o755) })
	if err := sink.Close(); err == nil || !strings.Contains(err.Error(), `"a/d"`) {
		t.Errorf("Close = %v, want an error naming a/d", err)
	}
}

// TestSinkForgetsTheDirectoriesOfARestoreItClosed: a sink that is opened
// again sets no mode of the restore before.
func TestSinkForgetsTheDirectoriesOfARestoreItClosed(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	sink := openSink(t, root)
	dir := ark.FileInfo{Path: "d", Type: ark.FileTypeDirectory, Mode: 0o700}
	if err := sink.Receive(ctx, dir, nil); err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := os.Chmod(filepath.Join(root, "d"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := sink.Open(ctx, ark.SourceMeta{Type: ark.SourceTypeFile}); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := mustStat(t, filepath.Join(root, "d")).Mode().Perm(); got != 0o750 {
		t.Errorf("the second Close set the mode of d to %v, want 0750 as it was left", got)
	}
}

// TestSinkLeavesTheTimesOfAnEntryWithoutModTime: the zero time is no time to
// set.
func TestSinkLeavesTheTimesOfAnEntryWithoutModTime(t *testing.T) {
	paths := receiveAll(t, t.TempDir(), ark.FileInfo{Path: "f", Type: ark.FileTypeRegular, Mode: 0o644})
	if fi := mustStat(t, paths["f"]); time.Since(fi.ModTime()) > time.Hour {
		t.Errorf("f restored with mtime %v", fi.ModTime())
	}
}

// TestSinkSetsTheMTimeOfASymlink: a symlink gets its own stored mtime, to the
// nanosecond, whatever it points at, and what it points at keeps its time.
func TestSinkSetsTheMTimeOfASymlink(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	targetTime, linkTime := time.Unix(15e8, 0), time.Unix(1e9, 123456789)
	if err := os.Chtimes(outside, targetTime, targetTime); err != nil {
		t.Fatal(err)
	}
	link := func(name, dest string) ark.FileInfo {
		return ark.FileInfo{Path: name, Type: ark.FileTypeSymlink, Mode: 0o777, LinkDest: dest, ModTime: linkTime,
			UID: os.Getuid(), GID: os.Getgid()}
	}
	paths := receiveAll(t, t.TempDir(),
		ark.FileInfo{Path: "d", Type: ark.FileTypeDirectory, Mode: 0o755, ModTime: targetTime},
		ark.FileInfo{Path: "f", Type: ark.FileTypeRegular, Mode: 0o644, ModTime: targetTime},
		link("to-file", "f"), link("to-dir", "d"), link("dangling", "nowhere"), link("out", outside),
	)
	for _, name := range []string{"to-file", "to-dir", "dangling", "out"} {
		if got := mustStat(t, paths[name]).ModTime(); !got.Equal(linkTime) {
			t.Errorf("the symlink %s restored with mtime %v, want %v", name, got, linkTime)
		}
	}
	for _, target := range []string{paths["f"], paths["d"], outside} {
		if got := mustStat(t, target).ModTime(); !got.Equal(targetTime) {
			t.Errorf("%s has the mtime %v after the restore of a link to it, want %v", target, got, targetTime)
		}
	}
}

// TestSinkGivesAFifoItsModePastTheUmask: mknod cuts the mode by the umask.
func TestSinkGivesAFifoItsModePastTheUmask(t *testing.T) {
	paths := receiveAll(t, t.TempDir(), ark.FileInfo{Path: "p", Type: ark.FileTypeFifo, Mode: 0o666,
		UID: os.Getuid(), GID: os.Getgid()})
	if got := mustStat(t, paths["p"]).Mode().Perm(); got != 0o666 {
		t.Errorf("the fifo restored with mode %v, want 0666", got)
	}
}

// TestSinkCloseLeavesASymlinkedDirectoryAlone: the deferred mode and mtime of
// a directory go to the directory, not through a symlink that holds its name
// by the time the sink closes.
func TestSinkCloseLeavesASymlinkedDirectoryAlone(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	before, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	sink := openSink(t, root)
	dir := ark.FileInfo{Path: "d", Type: ark.FileTypeDirectory, Mode: 0o751, ModTime: time.Unix(1e9, 0)}
	if err := sink.Receive(context.Background(), dir, nil); err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	after, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("Close changed the directory outside: %v %v, was %v %v",
			after.Mode(), after.ModTime(), before.Mode(), before.ModTime())
	}
}

// TestSinkFollowsItsRoot: the root is the caller's path, and a symlink that
// names it or leads to it is followed.
func TestSinkFollowsItsRoot(t *testing.T) {
	realDir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	receiveAll(t, filepath.Join(link, "sub"),
		ark.FileInfo{Path: "d", Type: ark.FileTypeDirectory, Mode: 0o755},
		ark.FileInfo{Path: "d/f", Type: ark.FileTypeRegular, Mode: 0o644})
	if _, err := os.Lstat(filepath.Join(realDir, "sub", "d", "f")); err != nil {
		t.Errorf("the entry did not land behind the symlinked root: %v", err)
	}
}

// TestSinkOpensTheRootItMadeWithoutFollowing: between the Mkdir in Open and
// the open after it, the path can come to name a symlink. The root's owner,
// mode and extended attributes must not reach what it points at, so that open
// fails. A symlink that was there before the restore is the caller's root.
func TestSinkOpensTheRootItMadeWithoutFollowing(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if dir, err := openRoot(link, true); err == nil {
		_ = dir.Close()
		t.Error("openRoot followed a symlink in the place of the directory Open made")
	}
	dir, err := openRoot(link, false)
	if err != nil {
		t.Fatalf("a symlink that was there before: %v", err)
	}
	_ = dir.Close()
}

// TestSinkRestoresIntoTheRootDirectory: with / as its root the sink has no
// prefix to compare a path with, and reaches an entry from the descriptor of
// / like from any other. The entries name a temporary directory by its path
// from /, so nothing else is written.
func TestSinkRestoresIntoTheRootDirectory(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rel := strings.TrimPrefix(filepath.ToSlash(tmp), "/")
	mtime := time.Unix(1e9, 0)
	ctx := context.Background()
	sink := openSink(t, "/")
	if sink.(*fileSink).owned {
		t.Fatal("the sink takes / for a directory it made, and would set its metadata")
	}
	for _, e := range []struct {
		ark.FileInfo
		content string
	}{
		{ark.FileInfo{Path: "./", Type: ark.FileTypeDirectory, Mode: 0o700, ModTime: mtime}, ""},
		{ark.FileInfo{Path: rel + "/d", Type: ark.FileTypeDirectory, Mode: 0o750, ModTime: mtime}, ""},
		{ark.FileInfo{Path: rel + "/d/f", Type: ark.FileTypeRegular, Mode: 0o640, ModTime: mtime}, "content"},
		{ark.FileInfo{Path: rel + "/d/l", Type: ark.FileTypeSymlink, LinkDest: "f"}, ""},
		{ark.FileInfo{Path: rel + "/h", Type: ark.FileTypeHardlink, Mode: 0o640, LinkDest: rel + "/d/f"}, ""},
	} {
		e.UID, e.GID = os.Getuid(), os.Getgid()
		var r io.Reader
		if e.Type == ark.FileTypeRegular {
			r = strings.NewReader(e.content)
		}
		err := sink.Receive(ctx, e.FileInfo, r)
		if err != nil {
			t.Fatalf("Receive(%s): %v", e.Path, err)
		}
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, name := range []string{"d/f", "d/l", "h"} {
		got, err := os.ReadFile(filepath.Join(tmp, name))
		if err != nil || string(got) != "content" {
			t.Errorf("%s holds %q, %v, want content", name, got, err)
		}
	}
	d, err := os.Stat(filepath.Join(tmp, "d"))
	if err != nil {
		t.Fatal(err)
	}
	if d.Mode().Perm() != 0o750 || !d.ModTime().Equal(mtime) {
		t.Errorf("d restored with %v %v, want 0750 %v", d.Mode().Perm(), d.ModTime(), mtime)
	}
	f, h := mustStat(t, filepath.Join(tmp, "d", "f")), mustStat(t, filepath.Join(tmp, "h"))
	if !os.SameFile(f, h) || f.Mode().Perm() != 0o640 || !f.ModTime().Equal(mtime) {
		t.Errorf("d/f restored with %v %v, same file as h: %v", f.Mode().Perm(), f.ModTime(), os.SameFile(f, h))
	}
}

func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

// TestSinkOwnsTheRootOnlyWhenItsOwnMkdirMadeIt: the restore sets the mode and
// times of the root entry on a directory Open created and leaves a target that
// was there alone. This is confirmed and frozen with the CLI contract.
func TestSinkOwnsTheRootOnlyWhenItsOwnMkdirMadeIt(t *testing.T) {
	mtime := time.Unix(1e9, 0)
	root := ark.FileInfo{Path: ".", Type: ark.FileTypeDirectory, Mode: 0o700, ModTime: mtime,
		UID: os.Getuid(), GID: os.Getgid()}
	for _, tc := range []struct {
		name     string
		existing bool
		wantMode os.FileMode
		wantTime bool
	}{
		{"made by the sink", false, 0o700, true},
		{"there before", true, 0o755, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "target")
			if tc.existing {
				if err := os.Mkdir(target, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(target, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			receiveAll(t, target, root)
			fi, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != tc.wantMode {
				t.Errorf("mode %v, want %v", fi.Mode().Perm(), tc.wantMode)
			}
			if fi.ModTime().Equal(mtime) != tc.wantTime {
				t.Errorf("mtime %v: set to the entry's %v is %v, want %v",
					fi.ModTime(), mtime, fi.ModTime().Equal(mtime), tc.wantTime)
			}
		})
	}
}
