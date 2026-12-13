package arkfs

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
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
//
// The exception is a fifo or device node on darwin, which has no mknodat in
// x/sys/unix: mknodAt makes it by its path. A symlink that takes the place of
// a directory on that path between the walk and the call leads the node out
// of the root; the entry then fails, and the node stays where it went.
type fileSink struct {
	root  string
	dir   *os.File  // the root, open from Open to Close
	owned bool      // Open made the root, so the restore sets its metadata
	dirs  []dirMeta // deferred directory mode and mtime restoration
}

type dirMeta struct {
	path    string // slash path from the root
	mode    os.FileMode
	modTime time.Time
	unset   unset // what Receive could not set, reported with the rest in Close
}

// unset collects what the sink could not set on one entry, so that it reports
// the entry once, whatever failed.
type unset []string

// add notes what with the error err, nothing when err is nil.
func (u *unset) add(what string, err error) {
	if err != nil {
		*u = append(*u, what+" ("+err.Error()+")")
	}
}

// owner notes a failed chown. A restore without root sets no owner
// (errNoRoot), which is no failure.
func (u *unset) owner(err error) {
	if !errors.Is(err, errNoRoot) {
		u.add("owner", err)
	}
}

// ownedMode notes the result owner of a chown and returns the mode the entry
// other than a directory gets with it (ownedMode). As root, setuid and setgid
// it drops are noted next to the owner.
func (u *unset) ownedMode(owner error, mode os.FileMode) os.FileMode {
	u.owner(owner)
	m := ownedMode(owner, mode)
	if m != mode && !errors.Is(owner, errNoRoot) {
		*u = append(*u, "setuid/setgid")
	}
	return m
}

// err returns the warning for the entry at path, nil when all was set.
func (u *unset) err(path string) error {
	if len(*u) == 0 {
		return nil
	}
	return fmt.Errorf("arkfs: not set on %s: %s: %w", path, strings.Join(*u, ", "), ark.ErrEntryMetadata)
}

// SinkOption configures NewSink. No option exists yet; the parameter is there
// so one can be added without breaking a caller.
type SinkOption func(*sinkConfig)

type sinkConfig struct{}

// NewSink creates an ark.Sink that writes restored entries under root.
// The directory is created (along with parents) when Open is called. root may
// be or run through a symlink, which is followed; below root the sink follows
// none: an entry whose path runs through a symlink fails. A regular file is
// written to a temp file `.ark-tmp-<name>-<random>` next to it and renamed onto
// its name when whole, never written through what holds the name; a hardlink
// is made under such a name and renamed likewise. A restore that dies can
// leave the temp file behind, and the sink never cleans it up. Until the
// rename a file the target already holds stays, so the filesystem needs room
// for both. Nothing is synced: after a power loss a name can hold an empty or
// short file.
//
// A directory of the snapshot that the target already holds gets read, write
// and search permission for its owner until Close sets its mode.
//
// The root directory of the snapshot, its owner, mode, mtime and extended
// attributes, is restored onto root only when Open made root: a directory
// that was there before, "/" included, keeps its own. Parents that Open makes
// on the way get the mode 0755 under the umask.
//
// A run of zeros that fills a block of 4096 bytes is not written, so the file
// system leaves a hole there: a snapshot stores the content of a sparse file,
// not where its holes were. A file that had none and holds such zeros, a swap
// file or a preallocated image, comes back with holes too.
//
// An entry whose mode, times, a symlink's own included, or extended
// attributes could not be set is still restored: Receive returns an error
// wrapping ark.ErrEntryMetadata that names the entry and what was not set,
// once per entry. For a directory, whose mode and mtime are set last, Close
// reports it. A target without extended attributes reports every entry that
// has some.
//
// Owners are restored as root, that is with the effective uid 0, and a failed
// chown is reported the same way. Without root the sink sets an owner only
// for the user's own uid and a group the user is in, and leaves any other
// alone; it also leaves out the extended attributes only root writes
// (security.*, trusted.*); neither is reported. An entry other than a directory that does
// not end up with its stored owner and group is restored without its setuid
// and setgid bits; as root, the report names them next to the owner. On
// Linux before 6.6 without /proc the mode of a fifo or device node cannot be
// set without following a symlink, and is reported.
func NewSink(root string, opts ...SinkOption) (ark.Sink, error) {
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
	if err := os.MkdirAll(filepath.Dir(s.root), 0o755); err != nil {
		return err
	}
	// Mkdir and not a stat before MkdirAll: only the call that made the
	// directory knows that nobody else did. When it fails, what the target is
	// decides and not the errno, which for "/" is EISDIR on darwin.
	err := os.Mkdir(s.root, 0o755)
	if err != nil {
		if fi, statErr := os.Stat(s.root); statErr != nil || !fi.IsDir() {
			return err
		}
	}
	s.owned = err == nil
	dir, err := openRoot(s.root, s.owned)
	if err != nil {
		return err
	}
	if s.dir != nil {
		_ = s.dir.Close()
	}
	s.dir = dir
	return nil
}

// openRoot opens the target directory root. One that Open made is opened
// without following a symlink: the path may name something else since the
// Mkdir, and the root's owner, mode and extended attributes must not land on
// what a symlink put there points at. A target that was there before may be
// a symlink to a directory.
func openRoot(root string, made bool) (*os.File, error) {
	nofollow := 0
	if made {
		nofollow = unix.O_NOFOLLOW
	}
	dir, err := os.OpenFile(root, os.O_RDONLY|unix.O_DIRECTORY|nofollow, 0)
	if errors.Is(err, unix.EACCES) {
		// A root to search and not to read, which is all the walk takes of it.
		if fd, searchErr := openat(unix.AT_FDCWD, root, searchOnly|unix.O_DIRECTORY|nofollow, 0); searchErr == nil {
			return os.NewFile(uintptr(fd), root), nil
		}
	}
	return dir, err
}

// Receive writes one filesystem entry to disk.
func (s *fileSink) Receive(_ context.Context, entry ark.FileInfo, r io.Reader) error {
	if entry.Type == ark.FileTypeUnsupported {
		return nil // the core drops these during backup; nothing reaches a sink
	}
	if path.Clean(entry.Path) == "." {
		// The root's own entry. A target that was there before the restore
		// keeps its metadata.
		if !s.owned || entry.Type != ark.FileTypeDirectory {
			return nil
		}
		fd := int(s.dir.Fd())
		var u unset
		u.owner(fchown(fd, entry.UID, entry.GID))
		writeXattrs(fd, entry.Xattrs, &u)
		// First in, so Close sets its mode and mtime last, after its children.
		s.dirs = append(s.dirs, dirMeta{path: ".", mode: entry.Mode, modTime: entry.ModTime, unset: u})
		return nil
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
		ownerAccess(parent, name)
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
		var u unset
		u.owner(fchown(fd, entry.UID, entry.GID))
		writeXattrs(fd, entry.Xattrs, &u)
		// Defer mode and mtime: the dir must stay writable for its children,
		// and creating them updates its mtime.
		s.dirs = append(s.dirs, dirMeta{
			path: path.Clean("./" + entry.Path), mode: entry.Mode, modTime: entry.ModTime, unset: u,
		})

	case ark.FileTypeSymlink:
		removeAt(parent, name) // remove stale entry if present
		if err := unix.Symlinkat(entry.LinkDest, parent, name); err != nil {
			return fmt.Errorf("arkfs: symlink %s -> %s: %w", target, entry.LinkDest, err)
		}
		var u unset
		u.owner(fchownat(parent, name, entry.UID, entry.GID))
		// The link's own time, never its target's.
		u.add("times", setTimes(parent, name, entry.ModTime, unix.AT_SYMLINK_NOFOLLOW))
		return u.err(target)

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
		// Linked under a temp name and renamed, as writeFile does: what holds
		// name stays until its replacement exists.
		tmp := tmpName(name)
		linkErr := unix.Linkat(from, fromName, parent, tmp, 0)
		if linkErr == nil {
			linkErr = renameOnto(parent, tmp, name)
			// A failed rename leaves tmp, and so does one onto a name that
			// is a link to the target already, which rename leaves alone.
			_ = unix.Unlinkat(parent, tmp, 0)
		}
		if linkErr != nil {
			// A target filesystem without hardlinks, or a restore split
			// across devices: a copy keeps the content, not the sharing.
			copyErr := copyFile(from, fromName, parent, name, target, entry)
			if errors.Is(copyErr, ark.ErrEntryMetadata) {
				return copyErr // the copy is there
			}
			if copyErr != nil {
				return fmt.Errorf("arkfs: hardlink %s -> %s: %w (copy fallback: %w)",
					target, entry.LinkDest, linkErr, copyErr)
			}
		}

	case ark.FileTypeFifo, ark.FileTypeCharDevice, ark.FileTypeBlockDevice:
		removeAt(parent, name) // remove stale entry if present
		if err := makeNode(parent, name, target, entry); err != nil {
			return err
		}
		var u unset
		mode := u.ownedMode(fchownat(parent, name, entry.UID, entry.GID), entry.Mode)
		u.add("mode", chmodAt(parent, name, ark.UnixMode(mode)))
		u.add("times", setTimes(parent, name, entry.ModTime, unix.AT_SYMLINK_NOFOLLOW))
		return u.err(target)

	case ark.FileTypeUnsupported:
	}
	return nil
}

// tmpPrefix starts the name of the file a regular file is written to before
// it takes its final name. A restore that dies leaves such a file behind.
const tmpPrefix = ".ark-tmp-"

// tmpName returns a name for the temp file of name, cut to fit a file name.
func tmpName(name string) string {
	name = strings.ToValidUTF8(name[:min(len(name), 100)], "")
	return tmpPrefix + name + "-" + rand.Text()
}

// writeFile creates the regular file name in the directory dirfd with the
// content of r and the metadata of entry. path names it in errors. The file
// is written under a temp name in dirfd and renamed onto name once it is
// whole, so name never holds a part of it; a failure removes the temp file.
// The rename replaces, never writes through, what holds name. Metadata it
// could not set comes back wrapping ark.ErrEntryMetadata, with the file in
// place.
func writeFile(dirfd int, name, path string, entry ark.FileInfo, r io.Reader) error {
	var u unset
	if err := createFile(dirfd, name, path, entry, r, &u); err != nil {
		return err
	}
	return u.err(path)
}

// createFile is writeFile, with what it could not set noted in u.
func createFile(dirfd int, name, path string, entry ark.FileInfo, r io.Reader, u *unset) (err error) {
	tmp := tmpName(name)
	// O_EXCL: what took the temp name fails the entry. A symlink, a fifo or a
	// file with links outside the root is not written.
	fd, err := openat(dirfd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW,
		uint32(entry.Mode.Perm())|0o600)
	if err != nil {
		return fmt.Errorf("arkfs: create %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() {
		if err != nil {
			_ = unix.Unlinkat(dirfd, tmp, 0)
		}
	}()
	if r != nil {
		w := sparseWriter{f: f}
		_, err := io.Copy(&w, r)
		if err = cmp.Or(err, w.finish()); err != nil {
			_ = f.Close()
			return fmt.Errorf("arkfs: write %s: %w", path, err)
		}
	}
	// The mode comes after the owner: chown clears setuid and setgid, and
	// after the xattrs: a read-only mode refuses them. fchmod knows no umask.
	mode := u.ownedMode(fchown(fd, entry.UID, entry.GID), entry.Mode)
	writeXattrs(fd, entry.Xattrs, u)
	u.add("mode", setMode(fd, ark.UnixMode(mode)))
	if err := f.Close(); err != nil {
		return fmt.Errorf("arkfs: close %s: %w", path, err)
	}
	u.add("times", setTimes(dirfd, tmp, entry.ModTime, unix.AT_SYMLINK_NOFOLLOW))
	if err := renameOnto(dirfd, tmp, name); err != nil {
		return fmt.Errorf("arkfs: rename %s: %w", path, err)
	}
	return nil
}

// holeBlock is the unit the content is checked in for zeros, the block size
// of most file systems: a shorter run of zeros takes up its block anyway.
const holeBlock = 4096

var zeroBlock [holeBlock]byte

// sparseWriter writes the content of a new, empty file and leaves a hole
// where the content has a block of zeros: it writes none of them, only what
// lies between, at its offset. What a file was never given reads as zeros, so
// the content is the same, and a file system without holes stores the zeros
// itself. A snapshot stores no holes; this finds them again.
type sparseWriter struct {
	f    *os.File
	off  int64 // where the next byte of the content goes
	hole bool  // the content so far ends in zeros that were not written
}

func (w *sparseWriter) Write(p []byte) (int, error) {
	data := 0 // start of the blocks seen and not yet written
	flush := func(end int) error {
		if end == data {
			return nil
		}
		_, err := w.f.WriteAt(p[data:end], w.off+int64(data))
		return err
	}
	// The blocks are those of the file, not of p: a write may start and end
	// anywhere in one, and a hole is only where a whole block stays unwritten.
	for i := 0; i < len(p); {
		n := min(holeBlock-int((w.off+int64(i))%holeBlock), len(p)-i)
		if b := p[i : i+n]; b[0] == 0 && bytes.Equal(b, zeroBlock[:n]) {
			if err := flush(i); err != nil {
				return data, err
			}
			data = i + n
		}
		i += n
	}
	if err := flush(len(p)); err != nil {
		return data, err
	}
	if len(p) > 0 {
		w.hole = data == len(p)
	}
	w.off += int64(len(p))
	return len(p), nil
}

// finish gives the file its size when the content ends in a hole, with the
// last zero written: a write past the end extends a file on every system.
func (w *sparseWriter) finish() error {
	if !w.hole {
		return nil
	}
	_, err := w.f.WriteAt([]byte{0}, w.off-1)
	return err
}

// renameOnto gives the file tmp of the directory dirfd the name name and
// replaces what holds it, an empty directory included.
func renameOnto(dirfd int, tmp, name string) error {
	err := unix.Renameat(dirfd, tmp, dirfd, name)
	if err != nil && unix.Unlinkat(dirfd, name, unix.AT_REMOVEDIR) == nil {
		// An empty directory of an earlier restore stood in the way.
		err = unix.Renameat(dirfd, tmp, dirfd, name)
	}
	return err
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
//
// It returns the first error that kept a directory from being reached, joined
// with one error wrapping ark.ErrEntryMetadata per directory whose metadata
// was not all set.
func (s *fileSink) Close() error {
	var failed error
	var warnings []error
	for _, d := range slices.Backward(s.dirs) {
		fd, err := s.walk(d.path, false)
		if err != nil {
			// No longer a directory: a later entry took its name. walk names a
			// symlink there without an errno. Anything else is a failure.
			var errno unix.Errno
			gone := !errors.As(err, &errno) || errno == unix.ENOENT || errno == unix.ENOTDIR || errno == unix.ELOOP
			if !gone && failed == nil {
				failed = fmt.Errorf("arkfs: set mode and mtime of the directory %q: path %w", d.path, err)
			}
			continue
		}
		d.unset.add("mode", setMode(fd, ark.UnixMode(d.mode)))
		d.unset.add("times", setTimes(fd, ".", d.modTime, 0))
		_ = unix.Close(fd)
		// Named by its path in the snapshot first, as the restore names an
		// entry Receive reports.
		if err := d.unset.err(filepath.Join(s.root, filepath.FromSlash(d.path))); err != nil {
			warnings = append(warnings, fmt.Errorf("%s: %w", d.path, err))
		}
	}
	s.dirs = nil
	s.owned = false
	if s.dir != nil {
		_ = s.dir.Close()
		s.dir = nil
	}
	return errors.Join(append(warnings, failed)...)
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
// holds. With create a missing component is made. A directory on the way
// needs search permission and no more, as it did on a path.
//
// ponytail: every entry walks from the root again, which cost 4% on a restore
// of 36,000 small files six directories deep; keep the descriptor of the last
// parent when a restore of many small files has to be faster.
func (s *fileSink) walk(dir string, create bool) (int, error) {
	if s.dir == nil {
		return -1, errors.New("is restored by a sink that is not open")
	}
	fd, err := searchDir(int(s.dir.Fd()), ".", false, 0)
	if err != nil {
		return -1, fmt.Errorf("has no root: %w", err)
	}
	walked := ""
	for name := range strings.FieldsFuncSeq(dir, func(r rune) bool { return r == '/' }) {
		walked = path.Join(walked, name)
		next, err := searchDir(fd, name, create, 0o755)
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

// searchDir is openDir for a directory that only leads to an entry: one the
// user may search and not read is opened for search alone. Such a descriptor
// serves the *at calls and nothing else.
func searchDir(dirfd int, name string, create bool, perm uint32) (int, error) {
	fd, err := openDir(dirfd, name, create, perm)
	if errors.Is(err, unix.EACCES) {
		if sfd, searchErr := openat(dirfd, name, searchOnly|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0); searchErr == nil {
			return sfd, nil
		}
	}
	return fd, err
}

// ownerAccess gives the owner of the directory name in the directory dirfd
// read, write and search permission where one is missing, best effort, as a
// directory the sink makes has them: the restore opens it and creates and
// replaces entries in it. Close sets the mode of the snapshot.
func ownerAccess(dirfd int, name string) {
	var st unix.Stat_t
	if unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Mode&0o700 != 0o700 {
		_ = chmodAt(dirfd, name, uint32(st.Mode)&0o7777|0o700) //nolint:unconvert // uint16 on darwin
	}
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

// The calls that set an entry's metadata, which a test swaps for one that
// fails.
var (
	setOwner   = unix.Fchown
	setMode    = unix.Fchmod
	setTimesAt = unix.UtimesNanoAt
)

// setTimes sets atime and mtime of name in the directory dirfd to t. The zero
// time leaves them alone, as [os.Chtimes] does.
func setTimes(dirfd int, name string, t time.Time, flags int) error {
	if t.IsZero() {
		return nil
	}
	ts, err := unix.TimeToTimespec(t)
	if err != nil {
		return err
	}
	return setTimesAt(dirfd, name, []unix.Timespec{ts, ts}, flags)
}
