package arkfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alexjoedt/ark"
)

// fileSink implements ark.Sink by writing entries to a local directory.
//
// It hands the kernel no path to resolve below the root. An entry is reached
// from the descriptor of the root one component at a time, each opened with
// O_NOFOLLOW|O_DIRECTORY, and is created or changed by an *at call on the
// descriptor of its parent or through its own descriptor. A symlink on the
// way, whether the snapshot brought it or the target held it, fails the entry
// instead of leading it out of the root, also where the filesystem folds the
// name of a directory onto the name of that symlink.
type fileSink struct {
	root string
	dir  *os.File  // the root, open from Open to Close
	dirs []dirMeta // deferred directory mode and mtime restoration
}

type dirMeta struct {
	path    string // slash path from the root
	mode    os.FileMode
	modTime time.Time
}

// NewSink creates an ark.Sink that writes restored entries under root.
// The directory is created (along with parents) when Open is called. root may
// be or run through a symlink, which is followed; below root the sink follows
// none: an entry whose path runs through a symlink fails.
//
// Owners are restored best effort, which takes root. An entry whose owner
// could not be set is restored without its setuid and setgid bits.
func NewSink(root string) (ark.Sink, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("arkfs: resolve path %q: %w", root, err)
	}
	return &fileSink{root: abs}, nil
}

// Open creates the root directory. The filesystem sink accepts snapshots from
// any source type — it is a universal output target (useful for inspecting
// docker-volume snapshots on disk, for example).
func (s *fileSink) Open(_ context.Context, meta ark.SourceMeta) error {
	// A directory holds a filesystem backup and nothing else. Restoring another
	// medium's snapshot here would silently reinterpret what it means.
	if meta.Type != ark.SourceTypeFile {
		return fmt.Errorf("%w: expected %q, got %q",
			ark.ErrIncompatibleSourceType, ark.SourceTypeFile, meta.Type)
	}
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		return err
	}
	dir, err := os.Open(s.root)
	if err != nil {
		return err
	}
	s.dir = dir
	return nil
}

// Receive writes one filesystem entry to disk.
func (s *fileSink) Receive(_ context.Context, entry ark.FileInfo, r io.Reader) error {
	if entry.Type == ark.FileTypeUnsupported {
		return nil // the core drops these during backup; nothing reaches a sink
	}
	parent, name, err := s.parent(entry.Path, true)
	if err != nil {
		return fmt.Errorf("arkfs: %w", err)
	}
	defer unix.Close(parent)
	target := filepath.Join(s.root, filepath.FromSlash(entry.Path))

	switch entry.Type {
	case ark.FileTypeDirectory:
		perm := uint32(entry.Mode.Perm()) | 0o700
		fd, err := openDir(parent, name, true, perm)
		// Anything but a directory at target is replaced: a symlink left
		// there would lead the restore out of root.
		if err != nil && unix.Unlinkat(parent, name, 0) == nil {
			fd, err = openDir(parent, name, true, perm)
		}
		if err != nil {
			return fmt.Errorf("arkfs: mkdir %s: %w", target, err)
		}
		defer unix.Close(fd)
		_ = unix.Fchown(fd, entry.UID, entry.GID)
		writeXattrs(fd, entry.Xattrs)
		// Defer mode and mtime: the dir must stay writable for its children,
		// and creating them updates its mtime.
		s.dirs = append(s.dirs, dirMeta{path: path.Clean("./" + entry.Path), mode: entry.Mode, modTime: entry.ModTime})

	case ark.FileTypeSymlink:
		removeAt(parent, name) // remove stale entry if present
		if err := unix.Symlinkat(entry.LinkDest, parent, name); err != nil {
			return fmt.Errorf("arkfs: symlink %s -> %s: %w", target, entry.LinkDest, err)
		}
		_ = unix.Fchownat(parent, name, entry.UID, entry.GID, unix.AT_SYMLINK_NOFOLLOW)

	case ark.FileTypeRegular:
		return writeFile(parent, name, target, entry, r)

	case ark.FileTypeHardlink:
		// LinkDest names another entry of this snapshot, already restored:
		// the core hands hardlinks to the sink after their target.
		from, fromName, err := s.parent(entry.LinkDest, false)
		if err != nil {
			return fmt.Errorf("arkfs: hardlink %s: target %w", target, err)
		}
		defer unix.Close(from)
		// A hardlink names a regular file. linkat would link a symlink as
		// such on linux and may follow it on darwin.
		var st unix.Stat_t
		if err := unix.Fstatat(from, fromName, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("arkfs: hardlink %s: target %q: %w", target, entry.LinkDest, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return fmt.Errorf("arkfs: hardlink %s: target %q is not a regular file", target, entry.LinkDest)
		}
		removeAt(parent, name) // remove stale entry if present
		if linkErr := unix.Linkat(from, fromName, parent, name, 0); linkErr != nil {
			// A target filesystem without hardlinks, or a restore split
			// across devices: a copy keeps the content, not the sharing.
			if copyErr := copyFile(from, fromName, parent, name, target, entry); copyErr != nil {
				return fmt.Errorf("arkfs: hardlink %s -> %s: %w (copy fallback: %w)",
					target, entry.LinkDest, linkErr, copyErr)
			}
		}

	case ark.FileTypeFifo, ark.FileTypeCharDevice, ark.FileTypeBlockDevice:
		removeAt(parent, name) // remove stale entry if present
		if err := makeNode(parent, name, target, entry); err != nil {
			return err
		}
		owner := unix.Fchownat(parent, name, entry.UID, entry.GID, unix.AT_SYMLINK_NOFOLLOW)
		_ = chmodAt(parent, name, ark.UnixMode(ownedMode(owner, entry.Mode)))
		setTimes(parent, name, entry.ModTime, unix.AT_SYMLINK_NOFOLLOW)

	case ark.FileTypeUnsupported:
	}
	return nil
}

// writeFile creates the regular file name in the directory dirfd with the
// content of r and the metadata of entry. path names it in errors.
func writeFile(dirfd int, name, path string, entry ark.FileInfo, r io.Reader) error {
	removeAt(dirfd, name) // replace, never write through, a stale entry
	// O_NOFOLLOW: a symlink that took the name since is not written through.
	fd, err := openat(dirfd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_TRUNC|unix.O_NOFOLLOW,
		uint32(entry.Mode.Perm())|0o600)
	if err != nil {
		return fmt.Errorf("arkfs: create %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	if r != nil {
		if _, err := io.Copy(f, r); err != nil {
			_ = f.Close()
			return fmt.Errorf("arkfs: write %s: %w", path, err)
		}
	}
	// The mode comes after the owner: chown clears setuid and setgid, and
	// after the xattrs: a read-only mode refuses them. fchmod knows no umask.
	mode := ownedMode(f.Chown(entry.UID, entry.GID), entry.Mode)
	writeXattrs(fd, entry.Xattrs)
	_ = f.Chmod(mode)
	if err := f.Close(); err != nil {
		return fmt.Errorf("arkfs: close %s: %w", path, err)
	}
	setTimes(dirfd, name, entry.ModTime, unix.AT_SYMLINK_NOFOLLOW)
	return nil
}

// copyFile duplicates the file srcName of the directory srcDir as name in
// dirfd and applies the entry's metadata. It is the fallback when linkat
// fails.
func copyFile(srcDir int, srcName string, dirfd int, name, path string, entry ark.FileInfo) error {
	fd, err := openat(srcDir, srcName, unix.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", srcName, err)
	}
	in := os.NewFile(uintptr(fd), srcName)
	defer in.Close()
	return writeFile(dirfd, name, path, entry, in)
}

// Close applies deferred directory modes and mtimes in reverse order (deepest
// first) so that parent directories are not affected by child writes.
func (s *fileSink) Close() error {
	for _, d := range slices.Backward(s.dirs) {
		fd, err := s.walk(d.path, false)
		if err != nil {
			continue // no longer a directory: a later entry took its name
		}
		_ = unix.Fchmod(fd, ark.UnixMode(d.mode))
		setTimes(fd, ".", d.modTime, 0)
		_ = unix.Close(fd)
	}
	if s.dir != nil {
		_ = s.dir.Close()
		s.dir = nil
	}
	return nil
}

// parent opens the directory that holds the entry at the slash path p of the
// snapshot and returns it with the name of the entry in it. With create it
// makes the directories that are missing on the way. The caller closes the
// descriptor.
func (s *fileSink) parent(p string, create bool) (int, string, error) {
	// A leading slash counts from the root, as filepath.Join took it.
	rel := path.Clean("./" + p)
	if !filepath.IsLocal(rel) {
		return -1, "", fmt.Errorf("path %q escapes root directory", p)
	}
	dir, name := path.Split(rel)
	fd, err := s.walk(dir, create)
	if err != nil {
		return -1, "", fmt.Errorf("path %q %w", p, err)
	}
	return fd, name, nil
}

// walk opens the directory at the slash path dir below the root, one
// component at a time and none of them through a symlink, so that the
// descriptor it returns is a directory inside the root whatever the target
// holds. With create a missing component is made.
//
// ponytail: every entry walks from the root again, which cost 4% on a restore
// of 36,000 small files six directories deep; keep the descriptor of the last
// parent when a restore of many small files has to be faster.
func (s *fileSink) walk(dir string, create bool) (int, error) {
	if s.dir == nil {
		return -1, errors.New("is restored by a sink that is not open")
	}
	fd, err := openat(int(s.dir.Fd()), ".", dirFlags, 0)
	if err != nil {
		return -1, fmt.Errorf("has no root: %w", err)
	}
	walked := ""
	for name := range strings.FieldsFuncSeq(dir, func(r rune) bool { return r == '/' }) {
		walked = path.Join(walked, name)
		next, err := openDir(fd, name, create, 0o755)
		if err != nil {
			var st unix.Stat_t
			link := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK
			_ = unix.Close(fd)
			if link {
				return -1, fmt.Errorf("runs through the symlink %q", walked)
			}
			return -1, fmt.Errorf("runs through %q: %w", walked, err)
		}
		_ = unix.Close(fd)
		fd = next
	}
	return fd, nil
}

const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW

// openDir opens the directory name in the directory dirfd, never a symlink
// to one. With create a missing one is made with perm.
func openDir(dirfd int, name string, create bool, perm uint32) (int, error) {
	fd, err := openat(dirfd, name, dirFlags, 0)
	if create && errors.Is(err, unix.ENOENT) {
		if err = unix.Mkdirat(dirfd, name, perm); err == nil || errors.Is(err, unix.EEXIST) {
			fd, err = openat(dirfd, name, dirFlags, 0)
		}
	}
	return fd, err
}

// openat is unix.Openat with O_CLOEXEC that starts over when a signal
// interrupts it, as the os package does for its opens.
func openat(dirfd int, name string, flags int, perm uint32) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, flags|unix.O_CLOEXEC, perm)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

// removeAt removes name from the directory dirfd as [os.Remove] would: a file,
// a symlink itself or an empty directory. Whatever stays fails the create
// that follows.
func removeAt(dirfd int, name string) {
	if unix.Unlinkat(dirfd, name, 0) != nil {
		_ = unix.Unlinkat(dirfd, name, unix.AT_REMOVEDIR)
	}
}

// setTimes sets atime and mtime of name in the directory dirfd to t, best
// effort. The zero time leaves them alone, as [os.Chtimes] does.
func setTimes(dirfd int, name string, t time.Time, flags int) {
	if t.IsZero() {
		return
	}
	if ts, err := unix.TimeToTimespec(t); err == nil {
		_ = unix.UtimesNanoAt(dirfd, name, []unix.Timespec{ts, ts}, flags)
	}
}
