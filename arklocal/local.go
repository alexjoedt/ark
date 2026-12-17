// Package arklocal implements ark.Backend on the local filesystem.
//
// Objects live under <dir>/<namespace>/<name>, where the namespace is
// ark.HandleType.String(). Packs are sharded one level deep by the first two
// characters of their name, 256 directories created on first use:
// datapacks/aa/<name>.
package arklocal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/internal/rangeread"
)

// tmpPrefix marks in-flight objects written by Put. List skips them, as it
// skips every name ark.CheckName refuses.
const tmpPrefix = ".ark-tmp-"

// Compile-time check that *Backend satisfies ark.Backend.
var _ ark.Backend = (*Backend)(nil)

// Backend implements ark.Backend backed by a directory tree. It is safe for
// concurrent use, and the [ark.Repository] it is opened in closes it.
type Backend struct {
	basePath string
	root     *os.File    // the root directory, open for Sync
	rootInfo fs.FileInfo // of root, for checkRoot
	written  written     // what Put and Delete touched since the last Sync, with trackWrites
}

// Option configures New. No option exists yet; the parameter is there so one
// can be added without breaking a caller.
type Option func(*config)

type config struct{}

// New opens the local backend rooted at dir. A missing dir is an error
// wrapping [fs.ErrNotExist]: the caller creates a new repository directory
// (os.MkdirAll), so a path on an unmounted volume never fills the root disk.
// A dir that is no directory is an error too.
func New(dir string, opts ...Option) (*Backend, error) {
	root, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("arklocal: open backend directory: %w", err)
	}
	fi, err := root.Stat()
	if err != nil || !fi.IsDir() {
		_ = root.Close()
		if err == nil {
			err = syscall.ENOTDIR
		}
		return nil, fmt.Errorf("arklocal: open backend directory %s: %w", dir, err)
	}
	return &Backend{basePath: dir, root: root, rootInfo: fi}, nil
}

// checkRoot fails when the path of the backend no longer names the directory
// New opened, as after an unmount. Put, Delete and Sync ask it first: Put
// would create the repository anew on the disk below the mountpoint, and Sync
// would flush the filesystem that is gone. The reads ask it before they call
// an object or a namespace missing: a prune that found no snapshot while the
// disk was away would delete every pack once it is back.
func (b *Backend) checkRoot() error {
	now, err := os.Stat(b.basePath)
	if err != nil {
		return fmt.Errorf("arklocal: stat backend directory: %w", err)
	}
	return b.sameRoot(now)
}

func (b *Backend) sameRoot(now fs.FileInfo) error {
	if !os.SameFile(b.rootInfo, now) {
		return fmt.Errorf("arklocal: %s is no longer the backend directory opened by New", b.basePath)
	}
	return nil
}

// namespace returns the directory holding objects of type t.
func (b *Backend) namespace(t ark.HandleType) (string, error) {
	ns := t.String()
	if ns == ark.UnknownNamespace {
		return "", fmt.Errorf("arklocal: unknown handle type %d", t)
	}
	return filepath.Join(b.basePath, ns), nil
}

// path maps a handle to its absolute file path. Names are opaque object names,
// never paths, so anything that could escape the namespace is rejected.
func (b *Backend) path(h ark.Handle) (string, error) {
	dir, err := b.namespace(h.Type)
	if err != nil {
		return "", err
	}
	if err := ark.CheckName(h.Name); err != nil {
		return "", fmt.Errorf("arklocal: %s: %w", h.Type, err)
	}
	if (h.Type == ark.DataPackFile || h.Type == ark.TreePackFile) && len(h.Name) >= 2 {
		return filepath.Join(dir, h.Name[:2], h.Name), nil
	}
	return filepath.Join(dir, h.Name), nil
}

// Put writes r to a temporary file in the target directory and renames it into
// place, so a reader never sees a partial object. Nothing is flushed to disk:
// the object becomes durable with the next Sync. It fails when the backend
// directory was unmounted or replaced since New.
func (b *Backend) Put(ctx context.Context, h ark.Handle, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := b.path(h)
	if err != nil {
		return err
	}
	if err := b.checkRoot(); err != nil {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("arklocal: mkdir %s: %w", dir, err)
	}

	f, err := os.CreateTemp(dir, tmpPrefix+"*")
	if err != nil {
		return fmt.Errorf("arklocal: create temp in %s: %w", dir, err)
	}
	tmp := f.Name()
	defer func() {
		_ = f.Close()
		_ = os.Remove(tmp) // no-op once the rename succeeded
	}()

	if _, err := io.Copy(f, r); err != nil {
		return fmt.Errorf("arklocal: write %s: %w", h.Name, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("arklocal: close %s: %w", h.Name, err)
	}
	// No chmod: CreateTemp already made the file 0600, and mounts without
	// unix permissions (cifs, vfat) reject the call.
	if err := os.Rename(tmp, p); err != nil {
		return fmt.Errorf("arklocal: rename %s: %w", h.Name, err)
	}
	if trackWrites {
		b.written.record(b.basePath, p, dir)
	}
	return nil
}

// Sync makes every Put and Delete that returned before the call durable and
// returns the first failure. On Linux that is syncfs on the root directory,
// whose error is returned; only a filesystem without syncfs falls back to the
// global sync. On macOS it fsyncs every file and directory written since the
// last Sync, then issues one F_FULLFSYNC on the root; after a failure the next
// Sync flushes them again. It fails when the backend directory was unmounted
// or replaced since New.
func (b *Backend) Sync(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.checkRoot(); err != nil {
		return err
	}
	files, dirs, err := b.written.flush()
	if err != nil {
		return err
	}
	if err := syncFS(b.root); err != nil {
		return err
	}
	b.written.forget(files, dirs)
	return nil
}

// Get opens the object stored under h.
func (b *Backend) Get(ctx context.Context, h ark.Handle) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := b.open(h)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// GetRange reads length bytes of the object stored under h at offset.
func (b *Backend) GetRange(ctx context.Context, h ark.Handle, offset, length int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := b.path(h); err != nil {
		return nil, err
	}
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("arklocal: invalid range %d+%d of %s", offset, length, h.Name)
	}
	f, err := b.open(h)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf, err := rangeread.Read(f, offset, length)
	if err != nil {
		return nil, fmt.Errorf("arklocal: range %d+%d of %s: %w", offset, length, h.Name, err)
	}
	return buf, nil
}

// open opens the object stored under h for reading.
func (b *Backend) open(h ark.Handle) (*os.File, error) {
	p, err := b.path(h)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if err := b.checkRoot(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %s", ark.ErrObjectNotFound, h.Name)
		}
		return nil, fmt.Errorf("arklocal: open %s: %w", h.Name, err)
	}
	return f, nil
}

// Exists reports whether the object identified by h is present.
func (b *Backend) Exists(ctx context.Context, h ark.Handle) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	p, err := b.path(h)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(p); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, b.checkRoot()
		}
		return false, fmt.Errorf("arklocal: stat %s: %w", h.Name, err)
	}
	return true, nil
}

// Delete removes the object identified by h. A missing object is not an error.
// The removal becomes durable with the next Sync. It fails when the backend
// directory was unmounted or replaced since New.
func (b *Backend) Delete(ctx context.Context, h ark.Handle) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := b.path(h)
	if err != nil {
		return err
	}
	if err := b.checkRoot(); err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("arklocal: remove %s: %w", h.Name, err)
	}
	if trackWrites {
		b.written.record(b.basePath, "", filepath.Dir(p))
	}
	return nil
}

// List reads the namespace of t and calls fn for every object it holds: the
// files of a flat namespace, or the files in each shard dir of a pack
// namespace. Symlinks and Windows junctions to a namespace, a shard or an
// object are followed. Entries outside that layout are skipped. An absent
// namespace is empty while the repository root is there; a dir or an entry
// that cannot be read fails the listing, so it is never partial.
func (b *Backend) List(ctx context.Context, t ark.HandleType, fn func(ark.BlobInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := b.namespace(t)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) && !dangling(dir) {
		// The namespace was never written, unless the root is gone with it,
		// as behind a link to a disk that is not mounted.
		if err = b.checkRoot(); err == nil {
			return nil
		}
	}
	if err == nil {
		err = listDir(ctx, dir, entries, t == ark.DataPackFile || t == ark.TreePackFile, "", fn)
		// Another directory at the path may hold a repository of its own.
		if err == nil {
			err = b.checkRoot()
		}
	}
	if err != nil {
		return fmt.Errorf("arklocal: list %s: %w", t, err)
	}
	return nil
}

// listDir calls fn for every object among the entries of dir. With sharded,
// dir is a pack namespace: its two-character dirs are shards, listed in turn,
// and only a name shorter than a shard is an object there (see path). An
// object in a shard starts with the shard's name.
func listDir(ctx context.Context, dir string, entries []fs.DirEntry, sharded bool, shard string,
	fn func(ark.BlobInfo) error,
) error {
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := e.Name()
		// Temporary objects and files another tool leaves, such as a
		// .DS_Store, are no objects: a caller could not read or delete them.
		if ark.CheckName(name) != nil {
			skip(dir, name)
			continue
		}
		info, err := follow(dir, e)
		switch {
		case err != nil:
			return err
		case info == nil && sharded && len(name) == 2:
			// A shard that vanished mid-listing leaves it partial: a caller
			// would take the objects it held as not stored.
			return fmt.Errorf("%s vanished while listing: %w", filepath.Join(dir, name), fs.ErrNotExist)
		case info == nil:
			// deleted since the dir was read
		case info.IsDir() && sharded && len(name) == 2:
			sub := filepath.Join(dir, name)
			objects, err := os.ReadDir(sub)
			if err != nil {
				return err
			}
			if err := listDir(ctx, sub, objects, false, name, fn); err != nil {
				return err
			}
		case info.Mode().IsRegular() && strings.HasPrefix(name, shard) && (!sharded || len(name) < 2):
			if err := fn(ark.BlobInfo{Name: name, Size: info.Size()}); err != nil {
				return err
			}
		default:
			skip(dir, name)
		}
	}
	return nil
}

// follow returns the file info of e in dir, through a symlink or a Windows
// junction (ModeIrregular since Go 1.23), or nil when the entry is gone. A link whose target is gone fails: it may lead to a disk that
// is not mounted, whose objects are stored all the same.
func follow(dir string, e fs.DirEntry) (fs.FileInfo, error) {
	p := filepath.Join(dir, e.Name())
	var info fs.FileInfo
	var err error
	if e.Type()&linkMode != 0 {
		info, err = os.Stat(p)
	} else {
		info, err = e.Info()
	}
	if errors.Is(err, fs.ErrNotExist) && !dangling(p) {
		return nil, nil //nolint:nilnil // a nil info is the entry that is gone
	}
	if err != nil {
		return nil, err // a PathError names the full path
	}
	return info, nil
}

// linkMode marks an entry List follows: a symlink, or a Windows junction.
const linkMode = fs.ModeSymlink | fs.ModeIrregular

// dangling reports whether p is a link whose target is gone.
func dangling(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&linkMode != 0
}

// skip logs an entry List passes over because it is outside the layout.
func skip(dir, name string) {
	slog.Debug("arklocal: skipping an entry outside the repository layout", "dir", dir, "name", name)
}

// Stat returns metadata for the object stored under h.
func (b *Backend) Stat(ctx context.Context, h ark.Handle) (ark.BlobInfo, error) {
	if err := ctx.Err(); err != nil {
		return ark.BlobInfo{}, err
	}
	p, err := b.path(h)
	if err != nil {
		return ark.BlobInfo{}, err
	}
	fi, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if err := b.checkRoot(); err != nil {
				return ark.BlobInfo{}, err
			}
			return ark.BlobInfo{}, fmt.Errorf("%w: %s", ark.ErrObjectNotFound, h.Name)
		}
		return ark.BlobInfo{}, fmt.Errorf("arklocal: stat %s: %w", h.Name, err)
	}
	return ark.BlobInfo{Name: h.Name, Size: fi.Size()}, nil
}

// Close releases the root directory. The backend cannot Sync afterwards.
func (b *Backend) Close() error { return b.root.Close() }

// Empty reports whether the backend directory holds no entries at all.
// [ark.Init] writes into a directory that holds unrelated files; a caller
// that must not do so asks Empty first. A path that no longer names the
// directory New opened, because it is gone, a dangling link or another
// directory such as an unmounted mountpoint, is an error, not empty; a
// missing one wraps [fs.ErrNotExist], as in New.
func (b *Backend) Empty(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	d, err := os.Open(b.basePath)
	if err != nil {
		return false, fmt.Errorf("arklocal: read %s: %w", b.basePath, err)
	}
	defer d.Close()
	now, err := d.Stat()
	if err != nil {
		return false, fmt.Errorf("arklocal: stat %s: %w", b.basePath, err)
	}
	if err := b.sameRoot(now); err != nil {
		return false, err
	}
	_, err = d.Readdirnames(1)
	switch {
	case errors.Is(err, io.EOF):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("arklocal: read %s: %w", b.basePath, err)
	}
	return false, nil
}

// asidePrefix marks an object a Put renamed aside to replace it (see
// ark.Leftovers). This backend renames over an object, so only a repository
// copied from elsewhere holds one.
const asidePrefix = ".ark-old-"

var _ ark.Leftovers = (*Backend)(nil)

// RemoveTemp deletes every temporary file a Put left in a namespace or a
// shard dir, except in the locks namespace (see [ark.Leftovers]). A file it
// may not remove, such as another user's in a shared repository, is logged
// and kept.
func (b *Backend) RemoveTemp(ctx context.Context) error {
	locks := ark.LockFile.String() + "/"
	return b.leftovers(ctx, tmpPrefix, func(rel string) error {
		if strings.HasPrefix(rel, locks) {
			return nil
		}
		err := os.Remove(filepath.Join(b.basePath, filepath.FromSlash(rel)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.WarnContext(ctx, "arklocal: cannot remove a temporary file", "path", rel, "err", err)
		}
		return nil
	})
}

// ListAside calls fn with the slash-separated path, relative to the root, of
// every aside file in a namespace or a shard dir.
func (b *Backend) ListAside(ctx context.Context, fn func(path string) error) error {
	return b.leftovers(ctx, asidePrefix, fn)
}

// leftovers calls fn with the relative path of every file whose name starts
// with prefix in a namespace dir or a shard dir, where Put writes.
func (b *Backend) leftovers(ctx context.Context, prefix string, fn func(rel string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for t := ark.ConfigFile; t.String() != ark.UnknownNamespace; t++ {
		sharded := t == ark.DataPackFile || t == ark.TreePackFile
		if err := b.leftoversIn(ctx, t.String(), prefix, sharded, fn); err != nil {
			return fmt.Errorf("arklocal: %s: %w", t, err)
		}
	}
	return nil
}

func (b *Backend) leftoversIn(ctx context.Context, rel, prefix string, sharded bool, fn func(string) error) error {
	dir := filepath.Join(b.basePath, filepath.FromSlash(rel))
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) && !dangling(dir) {
		return b.checkRoot()
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := e.Name()
		switch {
		case strings.HasPrefix(name, prefix) && !e.IsDir():
			if err := fn(rel + "/" + name); err != nil {
				return err
			}
		case sharded && len(name) == 2:
			info, err := follow(dir, e)
			if err != nil {
				return err
			}
			if info != nil && info.IsDir() {
				if err := b.leftoversIn(ctx, rel+"/"+name, prefix, false, fn); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
