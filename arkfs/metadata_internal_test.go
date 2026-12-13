package arkfs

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
)

// refusedXattr is an attribute name the target refuses to its owner: Linux
// knows no system.* attribute of that name.
const refusedXattr = "system.ark-refused"

// fail swaps the call *call for one that fails with EPERM until the test ends.
func fail[F any](t *testing.T, call *F, failing F) {
	t.Helper()
	orig := *call
	*call = failing
	t.Cleanup(func() { *call = orig })
}

func failMode(t *testing.T) {
	fail(t, &setMode, func(int, uint32) error { return unix.EPERM })
}

func failTimes(t *testing.T) {
	fail(t, &setTimesAt, func(int, string, []unix.Timespec, int) error { return unix.EPERM })
}

// refusesXattr skips the test unless the target refuses refusedXattr.
func refusesXattr(t *testing.T, root string) {
	t.Helper()
	probe := filepath.Join(root, "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(probe)
	if unix.Setxattr(probe, refusedXattr, []byte("v"), 0) == nil {
		t.Skipf("the file system takes %s", refusedXattr)
	}
}

// receiveReporting restores entries into root and returns what Receive and
// Close reported, keyed by the entry's path; Close's errors go under "close".
// Any error that does not wrap ark.ErrEntryMetadata fails the test.
func receiveReporting(t *testing.T, root string, entries ...ark.FileInfo) map[string]error {
	t.Helper()
	ctx := context.Background()
	sink, err := NewSink(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := sink.Open(ctx, ark.SourceMeta{Type: ark.SourceTypeFile}); err != nil {
		t.Fatal(err)
	}
	got := map[string]error{}
	for _, e := range entries {
		var r io.Reader
		if e.Type == ark.FileTypeRegular {
			r = strings.NewReader("content")
		}
		if err := sink.Receive(ctx, e, r); err != nil {
			got[e.Path] = err
		}
	}
	if err := sink.Close(); err != nil {
		got["close"] = err
	}
	for path, err := range got {
		var leaves []error
		if j, ok := err.(interface{ Unwrap() []error }); ok && path == "close" {
			leaves = j.Unwrap()
		} else {
			leaves = []error{err}
		}
		for _, leaf := range leaves {
			if !errors.Is(leaf, ark.ErrEntryMetadata) {
				t.Fatalf("%s: %v, want an error wrapping ErrEntryMetadata", path, leaf)
			}
		}
	}
	return got
}

// TestSinkReportsMetadataItCannotSet: the entry is restored with its content,
// and the sink reports it once, naming it and each thing it could not set; a
// directory's in Close, where its mode and mtime are set.
func TestSinkReportsMetadataItCannotSet(t *testing.T) {
	mtime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	file := ark.FileInfo{Path: "f", Type: ark.FileTypeRegular, Mode: 0o640, ModTime: mtime,
		UID: os.Getuid(), GID: os.Getgid(), Size: int64(len("content"))}
	dir := ark.FileInfo{Path: "d", Type: ark.FileTypeDirectory, Mode: 0o750, ModTime: mtime,
		UID: os.Getuid(), GID: os.Getgid()}
	link := ark.FileInfo{Path: "l", Type: ark.FileTypeSymlink, Mode: 0o777, LinkDest: "f", ModTime: mtime,
		UID: os.Getuid(), GID: os.Getgid()}
	withXattr := func(e ark.FileInfo) ark.FileInfo {
		e.Xattrs = map[string][]byte{refusedXattr: []byte("v")}
		return e
	}

	for _, c := range []struct {
		name  string
		setup func(t *testing.T, root string)
		entry ark.FileInfo
		at    string   // "f" from Receive, "close" from Close
		want  []string // what the one report names
	}{
		{name: "mode of a file", setup: func(t *testing.T, _ string) { failMode(t) },
			entry: file, at: "f", want: []string{"mode"}},
		{name: "times of a file", setup: func(t *testing.T, _ string) { failTimes(t) },
			entry: file, at: "f", want: []string{"times"}},
		{name: "xattrs of a file", setup: refusesXattr,
			entry: withXattr(file), at: "f", want: []string{"xattr " + refusedXattr}},
		{name: "mode and times of a file, once", setup: func(t *testing.T, _ string) { failMode(t); failTimes(t) },
			entry: file, at: "f", want: []string{"mode", "times"}},
		{name: "times of a symlink, a warning", setup: func(t *testing.T, _ string) { failTimes(t) },
			entry: link, at: "l", want: []string{"times"}},
		{name: "mode of a directory", setup: func(t *testing.T, _ string) { failMode(t) },
			entry: dir, at: "close", want: []string{"mode"}},
		{name: "mtime of a directory", setup: func(t *testing.T, _ string) { failTimes(t) },
			entry: dir, at: "close", want: []string{"times"}},
		{name: "xattrs of a directory, with its mode in close", setup: func(t *testing.T, root string) {
			refusesXattr(t, root)
			failMode(t)
		}, entry: withXattr(dir), at: "close", want: []string{"xattr " + refusedXattr, "mode"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			c.setup(t, root)
			got := receiveReporting(t, root, c.entry)
			if len(got) != 1 || got[c.at] == nil {
				t.Fatalf("reported %v, want one report from %s", got, c.at)
			}
			msg := got[c.at].Error()
			if c.at == "close" && !strings.HasPrefix(msg, c.entry.Path+": ") {
				t.Errorf("%q does not start with the snapshot path %q, as from Receive", msg, c.entry.Path)
			}
			if strings.Count(msg, ark.ErrEntryMetadata.Error()) != 1 {
				t.Errorf("%q reports more than once", msg)
			}
			for _, w := range append(c.want, filepath.Join(root, c.entry.Path)) {
				if !strings.Contains(msg, w) {
					t.Errorf("%q does not name %q", msg, w)
				}
			}
			fi, err := os.Lstat(filepath.Join(root, c.entry.Path))
			if err != nil {
				t.Fatalf("the entry was not restored: %v", err)
			}
			switch c.entry.Type { //nolint:exhaustive // the types of the cases
			case ark.FileTypeRegular:
				if b, err := os.ReadFile(filepath.Join(root, c.entry.Path)); err != nil || string(b) != "content" {
					t.Errorf("content %q, %v, want it restored", b, err)
				}
			case ark.FileTypeSymlink:
				if fi.Mode()&os.ModeSymlink == 0 {
					t.Errorf("restored a %v, want a symlink", fi.Mode())
				}
			default:
				if !fi.IsDir() {
					t.Errorf("restored a %v, want a directory", fi.Mode())
				}
			}
		})
	}
}

// TestSinkReportsNothingWhenAllIsSet: entries the restoring user owns, with
// times and a mode, come back without a report.
func TestSinkReportsNothingWhenAllIsSet(t *testing.T) {
	mtime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	got := receiveReporting(
		t,
		t.TempDir(),
		ark.FileInfo{
			Path:    "d",
			Type:    ark.FileTypeDirectory,
			Mode:    0o750,
			ModTime: mtime,
			UID:     os.Getuid(),
			GID:     os.Getgid(),
		},
		ark.FileInfo{Path: "d/f", Type: ark.FileTypeRegular, Mode: 0o600, ModTime: mtime, Size: 7,
			UID: os.Getuid(), GID: os.Getgid()},
		ark.FileInfo{
			Path:     "d/l",
			Type:     ark.FileTypeSymlink,
			LinkDest: "f",
			ModTime:  mtime,
			UID:      os.Getuid(),
			GID:      os.Getgid(),
		},
		ark.FileInfo{
			Path:    "d/p",
			Type:    ark.FileTypeFifo,
			Mode:    0o600,
			ModTime: mtime,
			UID:     os.Getuid(),
			GID:     os.Getgid(),
		},
	)
	if len(got) != 0 {
		t.Errorf("reported %v, want nothing", got)
	}
}

// TestSinkReportsAFailedChownAsRoot: as root a chown that fails is reported
// like any other metadata; without root only an allowed one is tried.
func TestSinkReportsAFailedChownAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root sets owners")
	}
	fail(t, &setOwner, func(int, int, int) error { return unix.EPERM })
	got := receiveReporting(t, t.TempDir(), ark.FileInfo{Path: "f", Type: ark.FileTypeRegular, Mode: 0o644,
		UID: 472, GID: 473, Size: 7})
	if err := got["f"]; err == nil || !strings.Contains(err.Error(), "owner") {
		t.Errorf("reported %v, want the owner of f", got)
	}
}

// TestSinkStaysQuietWhenAFilesystemRefusesAChownWithoutRoot: vfat, NFS with
// root_squash and some FUSE filesystems refuse an allowed chown with EPERM;
// without root that is no warning, as when no chown was tried.
func TestSinkStaysQuietWhenAFilesystemRefusesAChownWithoutRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root a refused chown is reported")
	}
	for _, errno := range []error{unix.EPERM, unix.ENOTSUP} {
		fail(t, &setOwner, func(int, int, int) error { return errno })
		got := receiveReporting(t, t.TempDir(), ark.FileInfo{Path: "f", Type: ark.FileTypeRegular,
			Mode: os.ModeSetgid | 0o755, UID: os.Getuid(), GID: os.Getegid(), Size: 7})
		if len(got) != 0 {
			t.Errorf("%v: reported %v, want nothing", errno, got)
		}
	}
}

// TestUnsetNamesTheSetuidBitsAFailedChownCost: as root a failed chown drops
// setuid and setgid, and the report says so; without root it says nothing.
func TestUnsetNamesTheSetuidBitsAFailedChownCost(t *testing.T) {
	mode := 0o755 | os.ModeSetuid | os.ModeSetgid
	for _, c := range []struct {
		name  string
		owner error
		mode  os.FileMode
		want  []string
	}{
		{name: "chown as root failed", owner: unix.EPERM, mode: mode,
			want: []string{"owner (operation not permitted)", "setuid/setgid"}},
		{name: "chown as root failed, no setuid", owner: unix.EPERM, mode: 0o755,
			want: []string{"owner (operation not permitted)"}},
		{name: "without root", owner: errNoRoot, mode: mode},
		{name: "owner set", mode: mode},
	} {
		t.Run(c.name, func(t *testing.T) {
			var u unset
			got := u.ownedMode(c.owner, c.mode)
			if wantMode := ownedMode(c.owner, c.mode); got != wantMode {
				t.Errorf("mode %v, want %v", got, wantMode)
			}
			if strings.Join(u, ", ") != strings.Join(c.want, ", ") {
				t.Errorf("noted %q, want %q", u, c.want)
			}
		})
	}
}

// TestUnownedReturnsAFailedStat: a stat that fails is no owner left alone
// without root, and is reported.
func TestUnownedReturnsAFailedStat(t *testing.T) {
	err := unowned(unix.EIO, &unix.Stat_t{}, 0, 0)
	if !errors.Is(err, unix.EIO) || errors.Is(err, errNoRoot) {
		t.Errorf("unowned = %v, want the stat error", err)
	}
}

// TestAFailedChownDropsSetuidAndSetgid: setuid and setgid name the owner, so a
// file whose chown failed loses them and keeps the sticky bit and the
// permission bits. This is confirmed and frozen with the CLI contract.
func TestAFailedChownDropsSetuidAndSetgid(t *testing.T) {
	mode := os.ModeSetuid | os.ModeSetgid | os.ModeSticky | 0o755
	if got, want := ownedMode(unix.EPERM, mode), os.ModeSticky|0o755; got != want {
		t.Errorf("failed chown: mode %v, want %v", got, want)
	}
	if got := ownedMode(nil, mode); got != mode {
		t.Errorf("chown succeeded: mode %v, want %v", got, mode)
	}
}
