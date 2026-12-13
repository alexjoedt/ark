package arkfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/iotest"

	"golang.org/x/sys/unix"

	"github.com/alexjoedt/ark"
)

// TestCopyFallbackSetsTheOwnerBeforeTheMode: chown clears setuid and setgid,
// so the copy that stands in for a hardlink sets the mode last, as Receive
// does for a regular file.
func TestCopyFallbackSetsTheOwnerBeforeTheMode(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "dst")
	if err := os.WriteFile(filepath.Join(dir, "src"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fd := int(d.Fd())
	mode := os.ModeSetuid | 0o755
	entry := ark.FileInfo{Mode: mode, UID: os.Getuid(), GID: os.Getgid()}
	if err := copyFile(fd, "src", fd, "dst", dst, entry); err != nil {
		t.Fatalf("copyFile: %v", err)
	}
	fi, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if got := fi.Mode() &^ os.ModeType; got != mode {
		t.Errorf("the copy has mode %v, want %v", got, mode)
	}
}

// TestSinkDropsSetuidAndSetgidWithoutTheOwner: an unprivileged restore cannot
// give an entry to another user, and a setuid file left behind would run as
// whoever restored it. The sticky bit names no owner and stays, and a
// directory keeps all three: nothing runs as it.
func TestSinkDropsSetuidAndSetgidWithoutTheOwner(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can set any owner")
	}
	ctx := context.Background()
	root := t.TempDir()
	sink, err := NewSink(root)
	if err != nil {
		t.Fatalf("NewSink: %v", err)
	}
	if err := sink.Open(ctx, ark.SourceMeta{Type: ark.SourceTypeFile}); err != nil {
		t.Fatalf("Open: %v", err)
	}
	special := os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	for _, e := range []ark.FileInfo{
		{Path: "dir", Type: ark.FileTypeDirectory, Mode: special | 0o775, UID: 12345, GID: 12345},
		{Path: "file", Type: ark.FileTypeRegular, Mode: os.ModeSetuid | os.ModeSetgid | 0o755, UID: 12345, GID: 12345},
	} {
		if err := sink.Receive(ctx, e, nil); err != nil {
			t.Fatalf("Receive(%s): %v", e.Path, err)
		}
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for name, want := range map[string]os.FileMode{"dir": special | 0o775, "file": 0o755} {
		fi, err := os.Lstat(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("lstat: %v", err)
		}
		if got := fi.Mode() &^ os.ModeType; got != want {
			t.Errorf("%s of root restored with mode %v, want %v", name, got, want)
		}
		// Receive and Close reported nothing: a foreign owner is no failure.
		if uid, _ := fileOwner(fi); uid != os.Getuid() {
			t.Errorf("%s belongs to uid %d, want the restoring user %d", name, uid, os.Getuid())
		}
	}
}

// TestSinkGivesAFileToASupplementaryGroupWithoutRoot: a user may give a file
// of theirs to a group they are in, so the sink does, and the file keeps
// setuid and setgid, as v0.5.0 restored it.
func TestSinkGivesAFileToASupplementaryGroupWithoutRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root sets every owner")
	}
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	other := slices.IndexFunc(groups, func(g int) bool { return g != os.Getegid() })
	if other < 0 {
		t.Skip("the user is in no second group")
	}
	gid := groups[other]
	for _, e := range []ark.FileInfo{
		{Path: "f", Type: ark.FileTypeRegular, Mode: os.ModeSetuid | os.ModeSetgid | 0o755},
		{Path: "d", Type: ark.FileTypeDirectory, Mode: 0o755},
		{Path: "l", Type: ark.FileTypeSymlink, LinkDest: "f", Mode: 0o777},
		{Path: "p", Type: ark.FileTypeFifo, Mode: os.ModeSetgid | 0o644},
	} {
		e.UID, e.GID = os.Getuid(), gid
		got := receiveAll(t, t.TempDir(), e)
		fi, err := os.Lstat(got[e.Path])
		if err != nil {
			t.Fatal(err)
		}
		if _, g := fileOwner(fi); g != gid {
			t.Errorf("%s has the group %d, want %d", e.Path, g, gid)
		}
		if e.Type == ark.FileTypeRegular || e.Type == ark.FileTypeFifo {
			if want := e.Mode &^ os.ModeType; fi.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModePerm) != want {
				t.Errorf("%s has mode %v, want %v", e.Path, fi.Mode(), want)
			}
		}
	}
}

// TestSinkLeavesAnEntryOfAnotherOwnerAloneWithoutRoot: a foreign uid, or a
// group the user is not in, is no chown call: the entry keeps what it was
// created with and loses setuid and setgid.
func TestSinkLeavesAnEntryOfAnotherOwnerAloneWithoutRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root sets every owner")
	}
	groups, _ := os.Getgroups()
	foreign := 61000
	for slices.Contains(groups, foreign) || foreign == os.Getegid() {
		foreign++
	}
	for _, c := range []struct{ uid, gid int }{
		{uid: os.Getuid() + 1, gid: os.Getegid()},
		{uid: os.Getuid(), gid: foreign},
	} {
		f := ark.FileInfo{Path: "f", Type: ark.FileTypeRegular, Mode: os.ModeSetuid | os.ModeSetgid | 0o755,
			UID: c.uid, GID: c.gid}
		got := receiveReporting(t, t.TempDir(), f)
		if len(got) != 0 {
			t.Errorf("uid %d gid %d: reported %v, want nothing", c.uid, c.gid, got)
		}
		fi, err := os.Lstat(receiveAll(t, t.TempDir(), f)["f"])
		if err != nil {
			t.Fatal(err)
		}
		if uid, gid := fileOwner(fi); uid != os.Getuid() || gid == foreign {
			t.Errorf("uid %d gid %d: entry has %d:%d, want it left alone", c.uid, c.gid, uid, gid)
		}
		if got := fi.Mode() &^ os.ModeType; got != 0o755 {
			t.Errorf("mode %v, want 0755 without setuid and setgid", got)
		}
	}
}

// TestRootXattr: the namespaces an unprivileged restore leaves out.
func TestRootXattr(t *testing.T) {
	for name, want := range map[string]bool{
		"security.selinux": true, "security.capability": true, "trusted.overlay.opaque": true,
		"user.k": false, "system.posix_acl_access": false, "user.security.x": false, "com.apple.quarantine": false,
	} {
		if got := rootXattr(name); got != want {
			t.Errorf("rootXattr(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestSinkKeepsTheXattrsOfAReadOnlyFile: setxattr needs write permission, so
// the mode comes after the xattrs.
func TestSinkKeepsTheXattrsOfAReadOnlyFile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes xattrs to a read-only file")
	}
	root := t.TempDir()
	probe := filepath.Join(root, "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(probe, "user.k", []byte("v"), 0); err != nil {
		t.Skipf("the file system takes no user xattrs: %v", err)
	}
	f := receiveAll(t, root, ark.FileInfo{Path: "f", Type: ark.FileTypeRegular, Mode: 0o444,
		Xattrs: map[string][]byte{"user.k": []byte("v")}})
	buf := make([]byte, 8)
	n, err := unix.Getxattr(f["f"], "user.k", buf)
	if err != nil || string(buf[:n]) != "v" {
		t.Errorf("user.k of a 0444 file = %q, %v, want v", buf[:n], err)
	}
}

// TestSinkReplacesWhatRootHolds: a symlink left in root is replaced, never
// followed, whether a directory or a file is restored at its path.
func TestSinkReplacesWhatRootHolds(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	for _, name := range []string{"dir", "file"} {
		if err := os.Symlink(outside, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	receiveAll(t, root,
		ark.FileInfo{Path: "dir", Type: ark.FileTypeDirectory, Mode: 0o755},
		ark.FileInfo{Path: "dir/x", Type: ark.FileTypeRegular, Mode: 0o644},
		ark.FileInfo{Path: "file", Type: ark.FileTypeRegular, Mode: 0o644})
	if ents, err := os.ReadDir(outside); err != nil || len(ents) > 0 {
		t.Fatalf("the restore wrote %d entries through a symlink in root: %v", len(ents), err)
	}
	for _, name := range []string{"dir", "file"} {
		if fi, err := os.Lstat(filepath.Join(root, name)); err != nil || fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("%s is still a symlink: %v", name, err)
		}
	}
}

// receiveAll restores entries into root with a fresh sink and returns their
// paths on disk.
func receiveAll(t *testing.T, root string, entries ...ark.FileInfo) map[string]string {
	t.Helper()
	ctx := context.Background()
	sink, err := NewSink(root)
	if err != nil {
		t.Fatalf("NewSink: %v", err)
	}
	if err := sink.Open(ctx, ark.SourceMeta{Type: ark.SourceTypeFile}); err != nil {
		t.Fatalf("Open: %v", err)
	}
	paths := map[string]string{}
	for _, e := range entries {
		if err := sink.Receive(ctx, e, nil); err != nil {
			t.Fatalf("Receive(%s): %v", e.Path, err)
		}
		paths[e.Path] = filepath.Join(root, e.Path)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return paths
}

// TestRefusedNode: the errnos a filesystem without fifos or device nodes
// returns skip the entry; any other error still fails the restore.
func TestRefusedNode(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{unix.EPERM, true},
		{unix.EOPNOTSUPP, true},
		{unix.ENOTSUP, true},
		{&os.PathError{Op: "mkfifo", Path: "p", Err: unix.EPERM}, true},
		{unix.EACCES, false},
		{unix.ENOSPC, false},
	} {
		if got := refusedNode(tc.err); got != tc.want {
			t.Errorf("refusedNode(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// TestMakeNodeRefusesADeviceNumberMknodCannotTake: mknod would cut the
// number to 32 bits and make another device.
func TestMakeNodeRefusesADeviceNumberMknodCannotTake(t *testing.T) {
	dir := t.TempDir()
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	path := filepath.Join(dir, "dev")
	err = makeNode(int(d.Fd()), "dev", path,
		ark.FileInfo{Type: ark.FileTypeCharDevice, Mode: 0o600, DevMajor: 5000, DevMinor: 1})
	if !errors.Is(err, ark.ErrEntrySkipped) {
		t.Fatalf("makeNode = %v, want ErrEntrySkipped", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("a node is on disk: %v", err)
	}
}

// zeros reads as zeros without end.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// allocated returns the bytes the file system holds for path.
func allocated(t *testing.T, path string) int64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st.Blocks * 512
}

// skipWithoutHoles skips the test where the file system of the temp dir
// stores a hole as zeros.
func skipWithoutHoles(t *testing.T) {
	t.Helper()
	const size = 1 << 20
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(probe, size); err != nil {
		t.Fatal(err)
	}
	if allocated(t, probe) >= size {
		t.Skip("the file system of the temp dir has no holes")
	}
}

// receiveFile restores content as the file f below a new root and returns
// its path.
func receiveFile(t *testing.T, size int64, content io.Reader) string {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	sink, err := NewSink(root)
	if err != nil {
		t.Fatalf("NewSink: %v", err)
	}
	if err := sink.Open(ctx, ark.SourceMeta{Type: ark.SourceTypeFile}); err != nil {
		t.Fatalf("Open: %v", err)
	}
	entry := ark.FileInfo{Path: "f", Type: ark.FileTypeRegular, Mode: 0o644, Size: size}
	if err := sink.Receive(ctx, entry, content); err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return filepath.Join(root, "f")
}

// TestSinkRestoresAHoleAsAHole: zeros that fill whole blocks are not written,
// so a sparse file does not come back dense.
func TestSinkRestoresAHoleAsAHole(t *testing.T) {
	const size = 60 << 20
	skipWithoutHoles(t)

	path := receiveFile(t, size, io.LimitReader(zeros{}, size))
	if got := allocated(t, path); got >= 1<<20 {
		t.Errorf("a %d byte hole restored with %d bytes allocated, want under 1 MiB", size, got)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf, n := make([]byte, 1<<20), int64(0)
	for {
		m, err := f.Read(buf)
		if !bytes.Equal(buf[:m], make([]byte, m)) {
			t.Fatalf("the restored hole holds a byte that is not zero near offset %d", n)
		}
		n += int64(m)
		if err != nil {
			break
		}
	}
	if n != size {
		t.Errorf("the restored file has %d bytes, want %d", n, size)
	}
}

// TestSparseWriterFindsTheBlocksOfTheFile: a block of zeros is one of the
// file, wherever the writes that carry it start and end. Every second block
// is zeros here and no write lines up with one.
func TestSparseWriterFindsTheBlocksOfTheFile(t *testing.T) {
	skipWithoutHoles(t)
	var want []byte
	for range 256 {
		want = append(want, bytes.Repeat([]byte{1}, holeBlock)...)
		want = append(want, zeroBlock[:]...)
	}
	path := filepath.Join(t.TempDir(), "f")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := sparseWriter{f: f}
	for rest := want; len(rest) > 0; {
		n := min(6000, len(rest))
		if _, err := w.Write(rest[:n]); err != nil {
			t.Fatal(err)
		}
		rest = rest[n:]
	}
	if err := w.finish(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the file has %d bytes and differs, want %d", len(got), len(want))
	}
	if got, most := allocated(t, path), int64(len(want)/2+64<<10); got > most {
		t.Errorf("%d bytes allocated for %d of data, want at most %d", got, len(want)/2, most)
	}
}

// TestSinkKeepsTheContentAroundAHole: data, zeros and data come back byte for
// byte whatever sizes the writes arrive in, and a file that ends in zeros has
// its size.
func TestSinkKeepsTheContentAroundAHole(t *testing.T) {
	data := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(i%251 + 1)
		}
		return b
	}
	hole := make([]byte, 1<<20)
	for name, parts := range map[string][][]byte{
		"data, hole, data":       {data(10_000), hole, data(5_000)},
		"ends in a hole":         {data(10_000), hole},
		"ends in one zero":       {data(4096), {0}},
		"starts with a hole":     {hole, data(1)},
		"zeros below a block":    {data(100), make([]byte, 4000), data(100)},
		"a zero first, not all":  {{0}, data(8191)},
		"only zeros, not blocks": {make([]byte, 5000)},
	} {
		want := bytes.Join(parts, nil)
		// The writer gets the content in one write, and in writes of half
		// the buffer of io.Copy.
		for mode, r := range map[string]io.Reader{
			"whole":  bytes.NewReader(want),
			"pieces": iotest.HalfReader(bytes.NewReader(want)),
		} {
			got, err := os.ReadFile(receiveFile(t, int64(len(want)), r))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s, %s: the restored file has %d bytes and differs, want %d", name, mode, len(got), len(want))
			}
		}
	}
}

// TestSinkSetsEveryOwnerAsRoot: root gives each entry its stored owner and
// group, and a file keeps setuid with them.
func TestSinkSetsEveryOwnerAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root sets owners")
	}
	const uid, gid = 472, 473
	paths := receiveAll(t, t.TempDir(),
		ark.FileInfo{Path: "d", Type: ark.FileTypeDirectory, Mode: 0o755, UID: uid, GID: gid},
		ark.FileInfo{Path: "d/f", Type: ark.FileTypeRegular, Mode: os.ModeSetuid | 0o755, UID: uid, GID: gid},
		ark.FileInfo{Path: "d/l", Type: ark.FileTypeSymlink, LinkDest: "f", UID: uid, GID: gid},
		ark.FileInfo{Path: "d/p", Type: ark.FileTypeFifo, Mode: 0o644, UID: uid, GID: gid},
	)
	for name, path := range paths {
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if u, g := fileOwner(fi); u != uid || g != gid {
			t.Errorf("%s belongs to %d:%d, want %d:%d", name, u, g, uid, gid)
		}
		if name == "d/f" && fi.Mode()&os.ModeSetuid == 0 {
			t.Errorf("%s lost setuid, mode %v", name, fi.Mode())
		}
	}
	if len(paths) != 4 {
		t.Errorf("received %d entries, want 4", len(paths))
	}
}
