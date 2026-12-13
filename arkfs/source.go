// Package arkfs implements ark.Source and ark.Sink for local filesystem
// directories. It is the filesystem counterpart to arkdocker.
//
// Usage with the path convenience functions:
//
//	snap, err := arkfs.Backup(ctx, repo, "/data/myapp")
//	result, err := arkfs.Restore(ctx, repo, snap.ID, "/tmp/restore")
//
// Usage with raw Source/Sink (for use with repo.Backup / repo.Restore):
//
//	src, err := arkfs.NewSource("/data/myapp",
//		arkfs.WithExclude("*.tmp", "/cache"),
//		arkfs.WithExcludeFile("/data/myapp.excludes"))
//	snap, err := repo.Backup(ctx, src)
//
// The exclude patterns follow restic's rules, see package arkglob, and are
// matched against the path relative to the source root. The snapshot records
// them.
//
//	sink, err := arkfs.NewSink("/tmp/restore")
//	result, err := repo.Restore(ctx, snap.ID, sink)
package arkfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkglob"
)

// fileSource implements ark.Source by walking a local directory tree.
type fileSource struct {
	root string
	// file reports a root that is a regular file, link one that is a symlink.
	file    bool
	link    bool
	meta    ark.SourceMeta
	exclude *arkglob.Matcher

	skipDirs  []string
	skipCloud bool
	// dataless is the per-OS check, nil where none exists; a test swaps it.
	dataless func(os.FileInfo) bool
}

// SourceOption configures NewSource.
type SourceOption func(*fileSource) error

// WithName sets the source name the snapshot is labelled with, instead of the
// absolute path of the root. An empty name keeps the path.
func WithName(name string) SourceOption {
	return func(s *fileSource) error {
		if name != "" {
			s.meta.Name = name
		}
		return nil
	}
}

// WithExclude leaves out every path that matches one of patterns, and
// everything below a matched directory. Repeated options append.
func WithExclude(patterns ...string) SourceOption {
	return func(s *fileSource) error {
		s.meta.Excludes = append(s.meta.Excludes, patterns...)
		return nil
	}
}

// WithExcludeFile reads exclude patterns from the file at path, one per line.
// A leading UTF-8 byte order mark is dropped, surrounding whitespace is
// trimmed, blank lines and lines starting with "#" are skipped, and "$" stays
// literal. A bad pattern fails with an error that names the file and line,
// and so does a file that is not UTF-8 text, such as a UTF-16 one.
func WithExcludeFile(path string) SourceOption {
	return func(s *fileSource) error {
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("arkfs: exclude file: %w", err)
		}
		n := 0
		for line := range strings.Lines(strings.TrimPrefix(string(data), "\ufeff")) {
			n++
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if _, err := arkglob.New(line); err != nil {
				return fmt.Errorf("arkfs: exclude file %s line %d: %w", path, n, err)
			}
			s.meta.Excludes = append(s.meta.Excludes, line)
		}
		return nil
	}
}

// WithExcludeDir leaves out each of dirs and everything below it. A directory
// is matched by device and inode, so it is skipped when the walk reaches it
// through another path, and a directory of the same name elsewhere is kept.
// The use is a source that holds a local repository: name the repository
// directory so the backup does not store itself. A directory that does not
// exist or lies outside the root has no effect and is no error, and the root
// itself is never skipped. A relative dir is made absolute when the option is
// applied. A directory that cannot be examined, for lack of permission say,
// fails the walk. The snapshot does not record the option. It does
// not see the repository behind SFTP to localhost or a second mount of the
// same file system. Repeated options append.
func WithExcludeDir(dirs ...string) SourceOption {
	return func(s *fileSource) error {
		for _, d := range dirs {
			abs, err := filepath.Abs(d)
			if err != nil {
				return fmt.Errorf("arkfs: exclude dir %s: %w", d, err)
			}
			s.skipDirs = append(s.skipDirs, abs)
		}
		return nil
	}
}

// skippedDirs returns the inode keys of the directories WithExcludeDir named
// that exist now. A directory that is missing is left out; any other stat
// error fails, so a repository that cannot be identified is never backed up.
func (s *fileSource) skippedDirs() (map[inodeKey]bool, error) {
	var keys map[inodeKey]bool
	for _, d := range s.skipDirs {
		fi, err := os.Stat(d)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("arkfs: exclude dir: %w", err)
		}
		if !fi.IsDir() {
			continue
		}
		if key, _, ok := fileID(fi); ok {
			if keys == nil {
				keys = make(map[inodeKey]bool)
			}
			keys[key] = true
		}
	}
	return keys, nil
}

// WithExcludeCloudFiles leaves out files that exist only in the cloud, because
// reading one makes the system download it and a backup would pull a whole
// cloud share onto the disk. It skips regular files named like ".name.icloud"
// (the iCloud Drive placeholders) on Linux and macOS and, on macOS, every
// entry whose st_flags carry SF_DATALESS (File Provider shares). A dataless
// directory is skipped with its subtree and never listed. Skipped entries
// appear in no stats counter and the snapshot does not record the option.
func WithExcludeCloudFiles() SourceOption {
	return func(s *fileSource) error {
		s.skipCloud = true
		return nil
	}
}

// cloudOnly reports whether the entry is a cloud-only placeholder. It returns
// the entry's info when it had to read it, so the caller reads it only once.
func (s *fileSource) cloudOnly(d os.DirEntry) (os.FileInfo, bool, error) {
	if !s.skipCloud {
		return nil, false, nil
	}
	name := d.Name()
	// ".<stem>.icloud" with a non-empty stem, so a real ".icloud" is kept.
	placeholder := len(name) > len("..icloud") &&
		strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".icloud")
	if placeholder && d.Type().IsRegular() {
		return nil, true, nil
	}
	if s.dataless == nil {
		return nil, false, nil
	}
	fi, err := d.Info()
	if err != nil {
		return nil, false, err
	}
	return fi, s.dataless(fi), nil
}

// leftOut reports whether an exclude pattern or the cloud option leaves out
// the entry at rel, and returns the entry's info when it had to read it. The
// patterns come before any stat or xattr read, and before the hardlink map
// learns the entry, so a later name of an excluded file is stored as content.
func (s *fileSource) leftOut(rel string, d os.DirEntry) (os.FileInfo, bool, error) {
	if s.exclude != nil && s.exclude.Match(rel) {
		return nil, true, nil
	}
	return s.cloudOnly(d)
}

// NewSource creates an ark.Source that walks the directory tree rooted at root.
// The directory must exist. Its own mode, owner, mtime and extended attributes
// are part of the snapshot, whatever is excluded below it. A bad exclude
// pattern fails with an error that wraps [path.ErrBadPattern].
//
// A root that is a regular file yields that file as the only entry, under its
// base name and with no root entry, so a restore writes it as dest/name. Its
// name and ark/path label are its absolute path, as for a directory. Exclude
// patterns on a file root fail, the cloud option does not leave it out, and
// WithExcludeDir has no effect on it.
//
// A root that is a symlink is followed, to a directory or a regular file, as
// tar -H does; symlinks below the root stay links. The name and the ark/path
// label are the path of the link, not of its target, and a file root is named
// after the link. The target is resolved at every walk. A symlink whose target
// does not exist fails with an error that says so.
func NewSource(root string, opts ...SourceOption) (ark.Source, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("arkfs: resolve path %q: %w", root, err)
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return nil, fmt.Errorf("arkfs: stat %q: %w", abs, err)
	}
	link := info.Mode()&os.ModeSymlink != 0
	if link {
		if info, err = os.Stat(abs); err != nil {
			return nil, fmt.Errorf("arkfs: %q is a symlink whose target cannot be examined: %w", abs, err)
		}
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("arkfs: %q is neither a directory nor a regular file", abs)
	}
	s := &fileSource{
		root: abs,
		file: !info.IsDir(),
		link: link,
		meta: ark.SourceMeta{
			Name:   abs,
			Type:   ark.SourceTypeFile,
			Labels: map[string]string{ark.ReservedLabelPrefix + "path": abs},
		},
		dataless: dataless,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(s); err != nil {
			return nil, err
		}
	}
	if s.file && len(s.meta.Excludes) > 0 {
		return nil, fmt.Errorf("arkfs: %q is a file, exclude patterns apply only below a directory", abs)
	}
	if len(s.meta.Excludes) > 0 {
		if s.exclude, err = arkglob.New(s.meta.Excludes...); err != nil {
			return nil, fmt.Errorf("arkfs: %w", err)
		}
	}
	return s, nil
}

func (s *fileSource) Meta() ark.SourceMeta {
	m := s.meta
	m.Excludes = slices.Clone(m.Excludes)
	m.Labels = maps.Clone(m.Labels)
	return m
}

// ConcurrentOpen reports that the open functions Walk passes stay valid after
// fn returns: each opens its file by path, so a backup reads files in parallel.
func (s *fileSource) ConcurrentOpen() bool { return true }

// Rewalk walks the tree as Walk does, with the same excludes and hardlink
// detection, but stops at the lstat: no xattrs, no readlink, no open. Each
// walk keeps its own state, so it runs beside a Walk.
func (s *fileSource) Rewalk(ctx context.Context, fn func(ark.FileInfo) error) error {
	return s.walk(ctx, func(_ string, _ os.FileInfo, e ark.FileInfo) error { return fn(e) }, nil)
}

// leftOutError wraps err, which op returned for the entry at path, with the
// sentinel that makes a backup leave the entry out with a warning:
// ark.ErrEntryUnreadable when the entry may not be read (EACCES, EPERM),
// ark.ErrEntryChanged when it is gone (ENOENT, ENOTDIR). It returns nil for
// every other error, a nil one included: such an error is no property of the
// one entry and fails the backup.
func leftOutError(op, path string, err error) error {
	var reason error
	switch {
	case errors.Is(err, fs.ErrPermission):
		reason = ark.ErrEntryUnreadable
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		reason = ark.ErrEntryChanged
	default:
		return nil
	}
	// The message names the path once.
	if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
		err = pe.Err
	}
	return fmt.Errorf("arkfs: %s %s: %w: %w", op, path, err, reason)
}

var (
	_ ark.ConcurrentSource = (*fileSource)(nil)
	_ ark.RewalkSource     = (*fileSource)(nil)
)

// Walk visits every entry under the source root that no exclude pattern
// matches; an excluded directory is not read. Regular files, directories,
// symlinks, hardlinks, fifos and device nodes are yielded; sockets are
// yielded as ark.FileTypeUnsupported so the core can count them. A fifo and a
// device node carry no xattrs.
//
// A file with more than one name reaches fn as a regular file under the name
// the walk sees first and as ark.FileTypeHardlink under every later one. A
// fifo or device node with more than one name is yielded as its own node
// under each name: a restore recreates them unlinked.
//
// A regular file is opened after the walk saw it, without following a symlink
// and without waiting on a fifo. When the name then holds a symlink, a special
// file, another file or nothing, open returns an error wrapping
// ark.ErrEntryChanged and reads none of it, so the backup leaves the entry out
// with a warning. A file whose size, mtime or ctime differs from the walk's
// when its reader is closed, or that cannot be examined then, is stored as far
// as it was read, with a warning. The ctime of a file the walk saw dataless is
// not compared: the read downloads it, which is no change to its content.
//
// An entry below the root that the walk is not allowed to read is reported
// with an open that returns an error wrapping ark.ErrEntryUnreadable, so the
// backup leaves it out with a warning: a file that cannot be opened, a
// directory that cannot be opened for listing, with everything below it, a
// symlink that cannot be read, and each name in a directory that lists but
// cannot be searched. Only EACCES and EPERM count. A name that is gone when
// the walk comes to its lstat is reported the same way with
// ark.ErrEntryChanged. Every other error fails the walk, and so does a root
// that cannot be listed, or a directory that loses its permission between its
// open and its listing. An excluded path is never looked at. Rewalk passes
// over what it cannot stat or list.
// Extended attributes are read from the name itself, never
// through a symlink under that name.
//
// The walk resolves every path by name. A directory above an entry that is
// swapped for a symlink while the walk is in it, or before the walk reads it,
// is followed: the walk then lists the files behind the link, and the
// attribute read of an entry goes there too. Neither is detected.
func (s *fileSource) Walk(ctx context.Context, fn ark.WalkFunc) error {
	// leave reports an entry the walk cannot read, in place of yielding it.
	leave := func(entry ark.FileInfo, reason error) error {
		return fn(entry, func() (io.ReadCloser, error) { return nil, reason })
	}
	return s.walk(ctx, func(path string, fi os.FileInfo, entry ark.FileInfo) error {
		var err error
		switch entry.Type {
		case ark.FileTypeSymlink:
			if entry.LinkDest, err = os.Readlink(path); err != nil {
				if reason := leftOutError("readlink", path, err); reason != nil {
					return leave(entry, reason)
				}
				return fmt.Errorf("arkfs: readlink %s: %w", path, err)
			}
			return fn(entry, nil)
		case ark.FileTypeDirectory:
			// A path is named once, as an entry or as unreadable, so a
			// directory is opened before it is yielded: the walk lists it
			// only afterwards. The root has to be listed in any case.
			if entry.Path != "." {
				d, err := os.Open(path)
				if reason := leftOutError("open", path, err); reason != nil {
					if err := leave(entry, reason); err != nil {
						return err
					}
					return filepath.SkipDir
				}
				if err != nil {
					return fmt.Errorf("arkfs: open %s: %w", path, err)
				}
				_ = d.Close()
			}
			if entry.Xattrs, err = readXattrs(path); err != nil {
				return err
			}
			return fn(entry, nil)
		case ark.FileTypeHardlink, ark.FileTypeFifo, ark.FileTypeCharDevice, ark.FileTypeBlockDevice,
			ark.FileTypeUnsupported:
			return fn(entry, nil)
		case ark.FileTypeRegular:
		}

		// Only a file with content uses them, so only it carries them.
		entry.ChangeTime, entry.Inode = changeID(fi)

		if entry.Xattrs, err = readXattrs(path); err != nil {
			return err
		}

		// The file is opened only when the core reads it, which it skips
		// for a file the parent snapshot holds unchanged, and possibly after
		// fn returned (ConcurrentOpen), so the caller owns the close.
		return fn(entry, func() (io.ReadCloser, error) {
			f, err := openWalked(ctx, path, fi)
			if err != nil {
				return nil, err
			}
			return &walkedFile{
				Reader:   io.LimitReader(f, entry.Size),
				f:        f,
				walked:   fi,
				dataless: s.dataless != nil && s.dataless(fi),
			}, nil
		})
	}, leave)
}

// walkedFile is the reader of one regular file. Its Close compares the open
// file with the walk's lstat and reports a change as ark.ErrEntryChanged, which
// the core records as a warning for the bytes it kept.
type walkedFile struct {
	io.Reader

	f      *os.File
	walked os.FileInfo
	// dataless reports that the walk saw the file without its content.
	dataless bool
}

func (w *walkedFile) Close() error {
	now, statErr := w.f.Stat()
	closeErr := w.f.Close()
	switch {
	case statErr != nil:
		return fmt.Errorf("arkfs: read %s: it cannot be compared with what the walk saw (%w): %w",
			w.f.Name(), statErr, ark.ErrEntryChanged)
	case changedSince(w.walked, now, !w.dataless):
		return fmt.Errorf("arkfs: read %s: it changed while it was read: %w", w.f.Name(), ark.ErrEntryChanged)
	}
	return closeErr
}

// walk visits the entries Walk yields, under the excludes and with hardlink
// detection, and passes each with only the fields its lstat gives. Every read
// past the lstat belongs in Walk, so Rewalk never pays for it.
//
// An entry below the root whose lstat fails because it may not be read or is
// gone (leftOutError) goes to leave with its path alone, and a directory
// among them is not entered. Rewalk passes no leave: it passes over such an
// entry, and over a directory it cannot list, without a word. Walk fails on
// that directory, which it opened and yielded before.
func (s *fileSource) walk(
	ctx context.Context,
	fn func(path string, fi os.FileInfo, entry ark.FileInfo) error,
	leave func(entry ark.FileInfo, reason error) error,
) error {
	linked := make(map[inodeKey]string)
	skipDirs, err := s.skippedDirs()
	if err != nil {
		return err
	}

	root := s.root
	if s.link {
		if root, err = filepath.EvalSymlinks(s.root); err != nil {
			return fmt.Errorf("arkfs: resolve source root %s: %w", s.root, err)
		}
	}

	return filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if leave == nil && path != root && leftOutError("list", path, walkErr) != nil {
				return filepath.SkipDir
			}
			return fmt.Errorf("arkfs: walk error at %s: %w", path, walkErr)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return fmt.Errorf("arkfs: relative path for %s: %w", path, err)
		}
		// Normalize to forward slashes for consistent snapshot format.
		rel = filepath.ToSlash(rel)
		// The root must still be what NewSource accepted: a directory, or a
		// regular file. A link retargeted since, or a path replaced, would
		// otherwise yield a root of the wrong type.
		if path == root {
			switch {
			case s.file && d.IsDir():
				return fmt.Errorf("arkfs: source root %s is a directory now, was a file", s.root)
			case !s.file && !d.IsDir():
				return fmt.Errorf("arkfs: source root %s is not a directory now, was one", s.root)
			case !d.IsDir() && !d.Type().IsRegular():
				return fmt.Errorf("arkfs: source root %s is neither a directory nor a regular file now", s.root)
			}
		}
		// A file root is the one entry, under its own name.
		if s.file {
			rel = filepath.Base(s.root)
		}

		// The root itself is yielded as ".", whatever the options leave out
		// below it: no pattern matches it, and it is listed in any case.
		isRoot := path == root
		var fi os.FileInfo
		var skip bool
		if !isRoot {
			fi, skip, err = s.leftOut(rel, d)
		}
		if err == nil && !skip && fi == nil {
			// An lstat: WalkDir does not follow symlinks.
			fi, err = d.Info()
		}
		if err != nil {
			reason := leftOutError("lstat", path, err)
			if reason == nil || isRoot {
				return fmt.Errorf("arkfs: info %s: %w", path, err)
			}
			if leave != nil {
				if err := leave(ark.FileInfo{Path: rel}, reason); err != nil {
					return err
				}
			}
			skip = true
		}
		if !skip && len(skipDirs) > 0 && !isRoot && fi.IsDir() {
			if key, _, ok := fileID(fi); ok && skipDirs[key] {
				return filepath.SkipDir
			}
		}
		if skip {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		uid, gid := fileOwner(fi)
		entry := ark.FileInfo{
			Path:    rel,
			Type:    ark.FileTypeRegular,
			Size:    fi.Size(),
			Mode:    fi.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky),
			ModTime: fi.ModTime(),
			UID:     uid,
			GID:     gid,
		}

		switch {
		case d.Type()&os.ModeSymlink != 0:
			entry.Type, entry.Size = ark.FileTypeSymlink, 0
			return fn(path, fi, entry)
		case d.IsDir():
			entry.Type, entry.Size = ark.FileTypeDirectory, 0
			return fn(path, fi, entry)
		case !fi.Mode().IsRegular():
			entry.Size = 0
			// Sockets: the core counts them and drops them.
			entry.Type = ark.FileTypeUnsupported
			if t := fi.Mode().Type(); t == os.ModeNamedPipe {
				entry.Type = ark.FileTypeFifo
			} else if t&os.ModeDevice != 0 {
				entry.Type = ark.FileTypeBlockDevice
				if t&os.ModeCharDevice != 0 {
					entry.Type = ark.FileTypeCharDevice
				}
				entry.DevMajor, entry.DevMinor = deviceNumbers(fi)
			}
			return fn(path, fi, entry)
		}

		// A second name for an inode already yielded stores no content again.
		if key, nlink, ok := fileID(fi); ok && nlink > 1 {
			if first, seen := linked[key]; seen {
				entry.Type = ark.FileTypeHardlink
				entry.LinkDest = first
				return fn(path, fi, entry)
			}
			linked[key] = rel
		}
		return fn(path, fi, entry)
	})
}
