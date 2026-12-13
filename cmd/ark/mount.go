//go:build !(linux && (386 || arm || mips || mipsle))

package main

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/unix"

	ark "github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkuri"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
)

// mountCacheTimeout is how long the kernel may cache entries and attributes:
// a snapshot never changes and the snapshot list is fixed at mount start.
const mountCacheTimeout = time.Hour

func mountCommand() *cli.Command {
	return &cli.Command{
		Name:      "mount",
		Usage:     "serve every snapshot read-only through FUSE",
		ArgsUsage: "<dir>",
		UsageText: `ark mount [options] <dir>

   Mounts the repository's snapshots read-only at dir until Ctrl-C:
   ids/<id>/, tags/<tag>/<time>/ and sources/<type>/<host>/<source>/<time>/
   with a latest link to the newest snapshot of that source. A type dir is
   the type name plus s (files, docker-volumes, streams); an empty host is _.
   A source path such as /home/alex nests as home/alex/, so /home and
   /home/alex share home/. A host or path element that is empty, latest,
   shaped like a time or starts with . or _ gets a _ in front, and a relative
   source that clashes with an absolute one gets a -1 suffix. The snapshot
   list is the one at mount start. The mount holds a shared lock, so prune waits
   until it is unmounted.`,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() != 1 {
				return exitcode.Usagef("usage: ark mount [options] <dir>")
			}
			dir := cmd.Args().First()
			uri, err := repoURI(ctx, cmd)
			if err != nil {
				return err
			}
			if err := checkMountpoint(dir, uri); err != nil {
				return err
			}

			repo, err := openRepo(ctx, cmd)
			if err != nil {
				return err
			}
			defer repo.Close()
			// ctx ends on Ctrl-C, which only starts the unmount: reads keep
			// running until the kernel lets go of the mount.
			rd, err := repo.OpenReader(context.WithoutCancel(ctx))
			if err != nil {
				return err
			}
			defer rd.Close()

			snaps, err := rd.Snapshots(ctx, ark.SnapshotFilter{})
			if err != nil {
				return err
			}
			root := &mountRoot{layout: buildLayout(snaps), fsys: map[ark.SnapshotID]*lazyFS{}}
			for _, s := range snaps {
				root.fsys[s.ID] = &lazyFS{rd: rd, id: s.ID, created: s.CreatedAt}
			}

			p := printer(cmd)
			p.Notef("the mount holds a shared lock: prune is blocked until %s is unmounted", dir)
			timeout := mountCacheTimeout
			opts := []string{"ro"}
			if runtime.GOOS == "linux" {
				// A device node of a snapshot must never open the host's device,
				// and a setuid bit or a file capability of one must never give a
				// program of the snapshot a privilege on the host.
				opts = append(opts, "nodev", "nosuid")
			}
			srv, err := gofs.Mount(dir, root, &gofs.Options{
				FsName:          "ark",
				Name:            "ark",
				Options:         opts,
				EntryTimeout:    &timeout,
				AttrTimeout:     &timeout,
				NegativeTimeout: &timeout,
				NullPermissions: true,
			})
			if err != nil {
				return fmt.Errorf("mount %s: %w", dir, err)
			}

			served := make(chan struct{})
			go func() {
				srv.Wait()
				close(served)
			}()
			select {
			case <-served:
			case <-ctx.Done():
				return unmount(srv, served, p.Notef, dir)
			}
			return nil
		},
	}
}

// unmount ends the mount after Ctrl-C. A busy mount keeps serving and the
// unmount is retried until it succeeds or someone else unmounts: exiting
// would leave a dead mountpoint behind. A second SIGINT or SIGTERM gives up
// and returns an error; a second SIGHUP does not, a dropped ssh session sends
// two. The signal is caught here rather than left to the runtime: a process
// started with SIGINT ignored, as a background job of a script is, gets
// SIG_IGN back once main's NotifyContext stops.
func unmount(srv *fuse.Server, served <-chan struct{}, notef func(string, ...any), dir string) error {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, quitSignals...)
	defer signal.Stop(sig)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for warned := false; ; warned = true {
		err := srv.Unmount()
		if err == nil {
			<-served
			return nil
		}
		if !warned {
			notef("unmount %s: %v: still serving until it is no longer in use, Ctrl-C again to quit anyway", dir, err)
		}
		select {
		case <-served:
			return nil
		case <-sig:
			return fmt.Errorf("unmount %s: quit while still in use, unmount it by hand", dir)
		case <-tick.C:
		}
	}
}

// checkMountpoint refuses a mountpoint that is no directory, and a mountpoint and a local repository of which one
// contains the other: the mount would list itself, or hide the repository.
func checkMountpoint(dir, uri string) error {
	// A regular file is refused by the kernel only after go-fuse has mounted
	// it, which leaves a dead mount behind.
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("mount %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("mount %s: not a directory", dir)
	}
	repo, ok := arkuri.LocalPath(uri)
	if !ok {
		return nil
	}
	m, err := realPath(dir)
	if err != nil {
		return fmt.Errorf("mount %s: %w", dir, err)
	}
	r, err := realPath(repo)
	if err != nil {
		return fmt.Errorf("repository %s: %w", repo, err)
	}
	if within(m, r) || within(r, m) {
		return exitcode.Usagef("mount %s: the mountpoint and the repository %s must not contain each other", dir, repo)
	}
	return nil
}

func realPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// within reports whether p is parent or below it.
func within(p, parent string) bool {
	rel, err := filepath.Rel(parent, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// vdir is a directory of the mount's fixed layout above the snapshots.
type vdir struct {
	dirs  map[string]*vdir
	snaps map[string]ark.SnapshotID // entry name to snapshot ID
	links map[string]string         // entry name to symlink target
	time  time.Time                 // newest snapshot below
}

func newVdir() *vdir {
	return &vdir{dirs: map[string]*vdir{}, snaps: map[string]ark.SnapshotID{}, links: map[string]string{}}
}

func (d *vdir) dir(name string) *vdir {
	sub, ok := d.dirs[name]
	if !ok {
		sub = newVdir()
		d.dirs[name] = sub
	}
	return sub
}

func (d *vdir) touch(t time.Time) {
	if t.After(d.time) {
		d.time = t
	}
}

// buildLayout lays out snaps as ids/, tags/ and sources/.
func buildLayout(snaps []*ark.Snapshot) *vdir {
	root := newVdir()
	ids := root.dir("ids")
	shorts := map[string]int{}
	for _, s := range snaps {
		shorts[out.ShortID(s.ID)]++
	}
	for _, s := range snaps {
		id := out.ShortID(s.ID)
		if shorts[id] > 1 {
			id = string(s.ID)
		}
		ids.snaps[escapeName(id)] = s.ID
		ids.touch(s.CreatedAt)
		root.touch(s.CreatedAt)
	}

	top := root.dir("tags")
	byTag := map[string][]*ark.Snapshot{}
	for _, s := range snaps {
		for _, t := range slices.Compact(slices.Sorted(slices.Values(s.Tags))) {
			byTag[t] = append(byTag[t], s)
		}
	}
	for tag, name := range dirNames(slices.Sorted(maps.Keys(byTag)), escapeName) {
		d := top.dir(name)
		for _, s := range sortByTime(byTag[tag]) {
			d.snaps[timeName(d, s.CreatedAt)] = s.ID
			d.touch(s.CreatedAt)
			top.touch(s.CreatedAt)
		}
	}

	type key struct {
		typ        ark.SourceType
		name, host string
	}
	bySeries := map[key][]*ark.Snapshot{}
	for _, s := range snaps {
		k := key{s.SourceType, s.SourceName, s.Host}
		bySeries[k] = append(bySeries[k], s)
	}
	var list []series
	for k, ss := range bySeries {
		list = append(list, series{path: append([]string{string(k.typ), k.host}, sourcePath(k.name)...), snaps: ss})
	}
	sources := root.dir("sources")
	addSeries(sources, list, typeDir)
	return root
}

// series is the snapshots of one source type, host and source name, with
// the directory path below sources/ left to lay out.
type series struct {
	path  []string
	snaps []*ark.Snapshot
}

// addSeries lays out list in d. The series whose path ends here get their
// time dirs and latest in d; the others go one level down, in a directory
// named after their next path element by escape.
func addSeries(d *vdir, list []series, escape func(string) string) {
	sub := map[string][]series{}
	for _, s := range list {
		if len(s.path) > 0 {
			sub[s.path[0]] = append(sub[s.path[0]], series{s.path[1:], s.snaps})
			continue
		}
		for _, snap := range sortByTime(s.snaps) {
			name := timeName(d, snap.CreatedAt)
			d.snaps[name] = snap.ID
			d.links["latest"] = name
			d.touch(snap.CreatedAt)
		}
	}
	for k, name := range dirNames(slices.Sorted(maps.Keys(sub)), escape) {
		c := d.dir(name)
		addSeries(c, sub[k], pathDir)
		d.touch(c.time)
	}
}

// timeShaped matches the names timeName gives.
var timeShaped = regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d(-\d+)?$`)

// pathDir is the directory name of a host or a source path element, without
// the leading "/" of an absolute path. A "_" in front marks a name that is
// empty, latest, shaped like a time or starts with "." or "_", so the name
// never clashes with a snapshot or latest next to it, does not depend on
// which snapshots exist, and distinct elements without "/" stay distinct.
func pathDir(s string) string {
	s = strings.ReplaceAll(strings.TrimPrefix(s, "/"), "/", "_")
	if s == "" || s[0] == '.' || s[0] == '_' || s == "latest" || timeShaped.MatchString(s) {
		return "_" + s
	}
	return s
}

// typeDir is the directory name of a source type: its name plus s.
func typeDir(t string) string {
	return escapeName(t + "s")
}

// sourcePath splits a source name into its directory path: /home/alex is
// home/alex. A leading "/" stays on the first element, so /home and home
// stay apart.
func sourcePath(name string) []string {
	if rest, ok := strings.CutPrefix(name, "/"); ok {
		p := strings.Split(rest, "/")
		p[0] = "/" + p[0]
		return p
	}
	return strings.Split(name, "/")
}

func sortByTime(list []*ark.Snapshot) []*ark.Snapshot {
	return slices.SortedFunc(slices.Values(list), func(a, b *ark.Snapshot) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
}

// timeName is the entry name of a snapshot taken at t in d, with a -1, -2
// suffix when an older snapshot already took the same second.
func timeName(d *vdir, t time.Time) string {
	base := out.TimeLong(t)
	name := base
	for i := 1; d.snaps[name] != ""; i++ {
		name = base + "-" + strconv.Itoa(i)
	}
	return name
}

// escapeName makes s a valid, visible directory name: "/" becomes "_", a
// leading "." gets a "_" in front and the empty name is "_".
func escapeName(s string) string {
	s = strings.ReplaceAll(s, "/", "_")
	if s == "" || s[0] == '.' {
		s = "_" + s
	}
	return s
}

// dirNames maps each of the sorted keys to its directory name. A key that
// escape leaves as it is, apart from a leading "/", keeps that name, an
// absolute key ahead of a relative one; any other key, or one whose name is
// taken, gets its escaped name with a -1, -2 suffix as needed, in key order,
// so distinct keys never share a directory.
func dirNames(keys []string, escape func(string) string) map[string]string {
	names := make(map[string]string, len(keys))
	taken := map[string]bool{}
	for _, abs := range []bool{true, false} {
		for _, k := range keys {
			name := escape(k)
			if strings.HasPrefix(k, "/") == abs && name == strings.TrimPrefix(k, "/") && !taken[name] {
				names[k], taken[name] = name, true
			}
		}
	}
	for _, k := range keys {
		if _, ok := names[k]; ok {
			continue
		}
		base := escape(k)
		name := base
		for i := 1; taken[name]; i++ {
			name = base + "-" + strconv.Itoa(i)
		}
		names[k], taken[name] = name, true
	}
	return names
}

// inode derives a stable inode number from parent and name. 0 is invalid and
// 1 is the root.
func inode(parent uint64, name string) uint64 {
	h := fnv.New64a()
	var b [8]byte
	for i := range b {
		b[i] = byte(parent >> (8 * i))
	}
	_, _ = h.Write(b[:])
	_, _ = h.Write([]byte(name))
	ino := h.Sum64()
	if ino < 2 {
		ino += 2
	}
	return ino
}

// mountRoot builds the fixed layout when the mount starts.
type mountRoot struct {
	gofs.Inode
	layout *vdir
	fsys   map[ark.SnapshotID]*lazyFS
}

var (
	_ gofs.NodeOnAdder   = (*mountRoot)(nil)
	_ gofs.NodeGetattrer = (*mountRoot)(nil)
)

func (r *mountRoot) Getattr(_ context.Context, _ gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	dirAttr(&out.Attr, 0o555, r.layout.time)
	return 0
}

func (r *mountRoot) OnAdd(ctx context.Context) {
	r.add(ctx, &r.Inode, r.layout, 1)
}

func (r *mountRoot) add(ctx context.Context, parent *gofs.Inode, d *vdir, ino uint64) {
	for name, sub := range d.dirs {
		cino := inode(ino, name)
		ch := parent.NewPersistentInode(
			ctx,
			&layoutDir{time: sub.time},
			gofs.StableAttr{Mode: syscall.S_IFDIR, Ino: cino},
		)
		parent.AddChild(name, ch, false)
		r.add(ctx, ch, sub, cino)
	}
	for name, id := range d.snaps {
		cino := inode(ino, name)
		n := &snapNode{snap: r.fsys[id], name: ".", root: cino}
		ch := parent.NewPersistentInode(ctx, n, gofs.StableAttr{Mode: syscall.S_IFDIR, Ino: cino})
		parent.AddChild(name, ch, false)
	}
	for name, target := range d.links {
		l := &gofs.MemSymlink{Attr: fuse.Attr{Mode: 0o777}, Data: []byte(target)}
		ch := parent.NewPersistentInode(ctx, l, gofs.StableAttr{Mode: syscall.S_IFLNK, Ino: inode(ino, name)})
		parent.AddChild(name, ch, false)
	}
}

// layoutDir is a directory of the layout; go-fuse serves its children.
type layoutDir struct {
	gofs.Inode
	time time.Time
}

var _ gofs.NodeGetattrer = (*layoutDir)(nil)

func (d *layoutDir) Getattr(_ context.Context, _ gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	dirAttr(&out.Attr, 0o555, d.time)
	return 0
}

// dirAttr fills the attributes of a directory without a stored entry.
func dirAttr(a *fuse.Attr, perm uint32, t time.Time) {
	a.Mode = syscall.S_IFDIR | perm
	a.Nlink = 1
	a.Blksize = 4096
	a.SetTimes(&t, &t, &t)
}

// lazyFS opens a snapshot's file system at its first use, so the mount
// serves without loading every manifest first and a snapshot that fails to
// open fails alone. A failed open is retried at the next use.
type lazyFS struct {
	rd      *ark.Reader
	id      ark.SnapshotID
	created time.Time

	mu   sync.Mutex
	fsys *ark.SnapshotFS
}

func (l *lazyFS) get() (*ark.SnapshotFS, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fsys == nil {
		fsys, err := l.rd.FS(l.id)
		if err != nil {
			return nil, err
		}
		l.fsys = fsys
	}
	return l.fsys, nil
}

func (l *lazyFS) Lstat(name string) (fs.FileInfo, error) {
	fsys, err := l.get()
	if err != nil {
		return nil, err
	}
	return fsys.Lstat(name)
}

func (l *lazyFS) ReadDir(name string) ([]fs.DirEntry, error) {
	fsys, err := l.get()
	if err != nil {
		return nil, err
	}
	return fsys.ReadDir(name)
}

func (l *lazyFS) Open(name string) (fs.File, error) {
	fsys, err := l.get()
	if err != nil {
		return nil, err
	}
	return fsys.Open(name)
}

func (l *lazyFS) ReadLink(name string) (string, error) {
	fsys, err := l.get()
	if err != nil {
		return "", err
	}
	return fsys.ReadLink(name)
}

// snapNode is an entry of one snapshot, name its io/fs path. Inode numbers
// hash the snapshot root's inode and the path, so a hardlink, numbered by its
// target's path, shares its target's inode and reports its target's
// attributes.
type snapNode struct {
	gofs.Inode
	snap *lazyFS
	name string
	root uint64
}

var (
	_ gofs.NodeLookuper    = (*snapNode)(nil)
	_ gofs.NodeReaddirer   = (*snapNode)(nil)
	_ gofs.NodeGetattrer   = (*snapNode)(nil)
	_ gofs.NodeOpener      = (*snapNode)(nil)
	_ gofs.NodeReadlinker  = (*snapNode)(nil)
	_ gofs.NodeGetxattrer  = (*snapNode)(nil)
	_ gofs.NodeListxattrer = (*snapNode)(nil)
)

func (n *snapNode) child(name string) string {
	if n.name == "." {
		return name
	}
	return n.name + "/" + name
}

// ino is the inode of the entry at name with info.
func (n *snapNode) ino(name string, info fs.FileInfo) uint64 {
	if name == "." {
		return n.root
	}
	if target, ok := linkTarget(info); ok {
		name = target
	}
	return inode(n.root, name)
}

// linkTarget returns the io/fs name a hardlink's entry names.
func linkTarget(info fs.FileInfo) (string, bool) {
	fi, ok := info.Sys().(ark.FileInfo)
	if !ok || fi.Type != ark.FileTypeHardlink {
		return "", false
	}
	return path.Clean(strings.TrimPrefix(fi.LinkDest, "./")), true
}

// stat returns the entry at name, a hardlink's target in its place, and its
// inode. Both names of a hardlink are one kernel inode, so both must report
// the same attributes.
func (n *snapNode) stat(name string) (fs.FileInfo, uint64, error) {
	info, err := n.snap.Lstat(name)
	if err != nil {
		return nil, 0, err
	}
	ino := n.ino(name, info)
	if target, ok := linkTarget(info); ok {
		info, err = n.snap.Lstat(target)
	}
	return info, ino, err
}

func (n *snapNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	p := n.child(name)
	info, ino, err := n.stat(p)
	if err != nil {
		return nil, errno(p, err)
	}
	fillAttr(&out.Attr, info, ino)
	ch := &snapNode{snap: n.snap, name: p, root: n.root}
	return n.NewInode(ctx, ch, gofs.StableAttr{Mode: out.Mode & syscall.S_IFMT, Ino: ino}), 0
}

func (n *snapNode) Readdir(context.Context) (gofs.DirStream, syscall.Errno) {
	list, err := n.snap.ReadDir(n.name)
	if err != nil {
		return nil, errno(n.name, err)
	}
	entries := make([]fuse.DirEntry, 0, len(list))
	for _, e := range list {
		p := n.child(e.Name())
		ino := inode(n.root, p)
		if info, err := e.Info(); err == nil {
			ino = n.ino(p, info)
		}
		entries = append(entries, fuse.DirEntry{Name: e.Name(), Mode: fileMode(e.Type()), Ino: ino})
	}
	return gofs.NewListDirStream(entries), 0
}

// Getattr of a snapshot's directory reports the root the snapshot stores, so
// it opens the snapshot: its manifest and its root node. The kernel asks with
// every lookup, so a listing of the directory above it opens each snapshot in
// it, once per mount.
//
// A snapshot that does not open keeps its place in the layout: its directory
// reads as one without a stored root, and what is below it fails. The kernel
// caches that answer like any other.
func (n *snapNode) Getattr(ctx context.Context, _ gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	info, ino, err := n.stat(n.name)
	if err != nil && n.name == "." {
		slog.ErrorContext(ctx, "mount: snapshot does not open", "snapshot", n.snap.id, "err", err)
		dirAttr(&out.Attr, 0o755, n.snap.created)
		out.Ino = n.root
		return 0
	}
	if err != nil {
		return errno(n.name, err)
	}
	fillAttr(&out.Attr, info, ino)
	return 0
}

func (n *snapNode) Open(context.Context, uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	f, err := n.snap.Open(n.name)
	if err != nil {
		return nil, 0, errno(n.name, err)
	}
	ra, ok := f.(io.ReaderAt)
	if !ok {
		_ = f.Close()
		return nil, 0, syscall.EISDIR
	}
	return &snapFile{f: f, ra: ra, name: n.name}, fuse.FOPEN_KEEP_CACHE, 0
}

func (n *snapNode) Readlink(context.Context) ([]byte, syscall.Errno) {
	target, err := n.snap.ReadLink(n.name)
	if err != nil {
		return nil, errno(n.name, err)
	}
	return []byte(target), 0
}

// xattrs returns the extended attributes the entry stores, a hardlink's
// target's in its place. The directory of a snapshot that does not open has
// none, as Getattr serves it without a stored root.
func (n *snapNode) xattrs() (map[string][]byte, syscall.Errno) {
	info, _, err := n.stat(n.name)
	if err != nil && n.name == "." {
		return nil, 0
	}
	if err != nil {
		return nil, errno(n.name, err)
	}
	fi, _ := info.Sys().(ark.FileInfo)
	return fi.Xattrs, 0
}

func (n *snapNode) Getxattr(_ context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	x, e := n.xattrs()
	if e != 0 {
		return 0, e
	}
	v, ok := x[attr]
	if !ok {
		return 0, syscall.Errno(fuse.ENOATTR)
	}
	return xattrReply(dest, v)
}

func (n *snapNode) Listxattr(_ context.Context, dest []byte) (uint32, syscall.Errno) {
	x, e := n.xattrs()
	if e != 0 {
		return 0, e
	}
	var list []byte
	for _, name := range slices.Sorted(maps.Keys(x)) {
		list = append(append(list, name...), 0)
	}
	return xattrReply(dest, list)
}

// xattrSizeMax is the longest value and the longest name list Linux hands to
// a caller (XATTR_SIZE_MAX, XATTR_LIST_MAX).
const xattrSizeMax = 64 << 10

// xattrReply answers a getxattr or a listxattr with v: its length when dest
// is too short for it. Linux never offers more than xattrSizeMax, so a longer
// v fails for good there instead of asking for a buffer no caller can bring.
func xattrReply(dest, v []byte) (uint32, syscall.Errno) {
	if runtime.GOOS == "linux" && len(v) > xattrSizeMax {
		return 0, syscall.E2BIG
	}
	if len(dest) < len(v) {
		return uint32(len(v)), syscall.ERANGE
	}
	return uint32(copy(dest, v)), 0
}

// snapFile is an open regular file of a snapshot.
type snapFile struct {
	f    fs.File
	ra   io.ReaderAt
	name string
}

var (
	_ gofs.FileReader   = (*snapFile)(nil)
	_ gofs.FileReleaser = (*snapFile)(nil)
)

func (f *snapFile) Read(_ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	n, err := f.ra.ReadAt(dest, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, errno(f.name, err)
	}
	return fuse.ReadResultData(dest[:n]), 0
}

func (f *snapFile) Release(context.Context) syscall.Errno {
	_ = f.f.Close()
	return 0
}

func fillAttr(a *fuse.Attr, info fs.FileInfo, ino uint64) {
	a.Ino = ino
	a.Mode = fileMode(info.Mode())
	a.Size = uint64(max(info.Size(), 0))
	a.Nlink = 1
	a.Blksize = 4096
	a.Blocks = (a.Size + 511) / 512
	mtime := info.ModTime()
	a.SetTimes(&mtime, &mtime, &mtime)
	if fi, ok := info.Sys().(ark.FileInfo); ok {
		a.Uid = uint32(max(fi.UID, 0))
		a.Gid = uint32(max(fi.GID, 0))
		if info.Mode()&fs.ModeDevice != 0 {
			a.Rdev = rdev(fi.DevMajor, fi.DevMinor)
		}
		if !fi.ChangeTime.IsZero() {
			a.SetTimes(nil, nil, &fi.ChangeTime)
		}
	}
}

// fileMode converts an io/fs mode to the stat mode FUSE expects.
// rdev is the 32-bit device number FUSE carries, 0 for numbers it cannot
// hold (on Linux a major above 4095 or a minor above 20 bits) rather than
// another device's.
func rdev(major, minor uint32) uint32 {
	dev := unix.Mkdev(major, minor)
	if dev > math.MaxUint32 || unix.Major(dev) != major || unix.Minor(dev) != minor {
		return 0
	}
	return uint32(dev)
}

func fileMode(m fs.FileMode) uint32 {
	mode := ark.UnixMode(m)
	switch {
	case m.IsDir():
		mode |= syscall.S_IFDIR
	case m&fs.ModeSymlink != 0:
		mode |= syscall.S_IFLNK
	case m&fs.ModeNamedPipe != 0:
		mode |= syscall.S_IFIFO
	case m&fs.ModeCharDevice != 0:
		mode |= syscall.S_IFCHR
	case m&fs.ModeDevice != 0:
		mode |= syscall.S_IFBLK
	default:
		mode |= syscall.S_IFREG
	}
	return mode
}

// errno maps a read error to the errno the kernel gets. Anything but a
// missing or invalid entry is logged: the kernel only sees EIO.
func errno(name string, err error) syscall.Errno {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return syscall.ENOENT
	case errors.Is(err, fs.ErrInvalid):
		return syscall.EINVAL
	}
	slog.Error("mount: read failed", "path", name, "err", err)
	return syscall.EIO
}
