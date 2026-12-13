package ark

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/alexjoedt/ark/internal/chunker"
)

// treeNode is a directory node in the snapshot Merkle tree. It lives in the
// trees namespace, named by the HMAC of its stored bytes, which treenode.go
// defines.
type treeNode struct {
	Entries []treeEntry
}

// treeEntry is one child inside a treeNode.
type treeEntry struct {
	Name string
	Type FileType
	// Mode is mode_t & 07777: the permission bits with setuid 04000, setgid
	// 02000 and sticky 01000. The file type is in Type, never here.
	Mode    uint32
	UID     int
	GID     int
	ModTime time.Time
	// Size is the sum of the chunk lengths and is not stored; a hardlink's is
	// its target's, which Walk and Restore fill in.
	Size     int64
	LinkDest string
	TreeHash string
	Chunks   []chunkRef

	// Xattrs maps an extended attribute name to its value.
	Xattrs map[string][]byte

	// Extra maps a key to its value: what a later build stored in the entry
	// for itself. This build writes none and gives none a meaning. It is
	// held so that the node encodes back to the bytes it was read from, and
	// has no place in a FileInfo.
	Extra map[string][]byte

	// ChangeTime and Inode are what a later backup compares to skip the
	// file; tar sources carry neither.
	ChangeTime time.Time
	Inode      uint64

	// DevMajor and DevMinor are the device numbers of a character or block
	// device.
	DevMajor uint32
	DevMinor uint32
}

// storedModeMask is every bit a stored mode may carry.
const storedModeMask = 0o7777

// UnixMode returns m as mode_t & 07777, the form a snapshot stores and a tar
// header holds: the permission bits plus setuid, setgid and sticky. Type bits
// and every other bit of m are dropped.
func UnixMode(m os.FileMode) uint32 {
	mode := uint32(m.Perm())
	if m&os.ModeSetuid != 0 {
		mode |= 0o4000
	}
	if m&os.ModeSetgid != 0 {
		mode |= 0o2000
	}
	if m&os.ModeSticky != 0 {
		mode |= 0o1000
	}
	return mode
}

// goMode is the inverse of UnixMode: the permission bits plus ModeSetuid,
// ModeSetgid and ModeSticky, and no type bit.
func goMode(mode uint32) os.FileMode {
	m := os.FileMode(mode).Perm()
	if mode&0o4000 != 0 {
		m |= os.ModeSetuid
	}
	if mode&0o2000 != 0 {
		m |= os.ModeSetgid
	}
	if mode&0o1000 != 0 {
		m |= os.ModeSticky
	}
	return m
}

// fileInfo is the entry as a FileInfo under path.
func (e treeEntry) fileInfo(path string) FileInfo {
	return FileInfo{
		Path:     path,
		Type:     e.Type,
		Mode:     goMode(e.Mode),
		UID:      e.UID,
		GID:      e.GID,
		ModTime:  e.ModTime,
		Size:     e.Size,
		LinkDest: e.LinkDest,
		Xattrs:   e.Xattrs,

		ChangeTime: e.ChangeTime,
		Inode:      e.Inode,
		DevMajor:   e.DevMajor,
		DevMinor:   e.DevMinor,
	}
}

// marshalTreeNode is the stored form of the node of dir holding children, the
// bytes buildTree stores and the input of the node's name. Sorting here rather
// than at every call site keeps the canonical form an invariant of the write
// path. Two children of one name are an error: a node holds a name once, and
// leaving one of them out would drop an entry the source yielded. A node too
// long to be stored as one blob is refused here, naming dir, rather than by
// the pack writer, which knows no directory.
func marshalTreeNode(dir string, children []fileEntry, hashes map[string]string) ([]byte, error) {
	node := treeNode{Entries: make([]treeEntry, 0, len(children))}
	for _, child := range children {
		te, err := newTreeEntry(child, hashes)
		if err != nil {
			return nil, err
		}
		node.Entries = append(node.Entries, te)
	}
	slices.SortFunc(node.Entries, func(a, b treeEntry) int { return strings.Compare(a.Name, b.Name) })
	for i := 1; i < len(node.Entries); i++ {
		if name := node.Entries[i].Name; name == node.Entries[i-1].Name {
			return nil, fmt.Errorf("tree: the source yielded %q more than once", path.Join(dir, name))
		}
	}
	shown := cmp.Or(dir, ".") // the root, as a source names it
	data, err := encodeTreeNode(&node)
	if err != nil {
		return nil, fmt.Errorf("tree: directory %q: %w", shown, err)
	}
	if !sealedBlobFits(int64(len(data)) + sealOverhead) {
		return nil, fmt.Errorf("tree: directory %q: its node is %d bytes, over the limit of %d bytes for a stored blob",
			shown, len(data), maxSealedBlob-sealOverhead)
	}
	return data, nil
}

// sourcePaths holds the path and type of every entry a backup or an import
// took from its source, and the entry itself for a symlink, a fifo or a
// device node. add refuses, before any data of the entry is read and stored,
// what a restore could not rebuild: a path that is absolute or not clean, a
// path a second time, a link without a target, and a hardlink whose target
// the source has not yielded before it as a regular file or as a hardlink to
// one, and a root that is no directory or comes a second time. An entry of a
// type that is skipped is not looked at.
type sourcePaths map[string]sourceEntry

type sourceEntry struct {
	typ     FileType
	special *FileInfo // the entry, for a symlink, fifo or device node
	link    string    // the regular file a hardlink names
}

// checkEntryPath refuses a path that is not relative and clean: after one
// trailing "/" is trimmed it must equal [path.Clean] of itself and hold no ".."
// component. The root is "", "." or "./".
func checkEntryPath(p string) error {
	trimmed := strings.TrimSuffix(p, "/")
	if p == "" || trimmed == "." {
		return nil
	}
	if trimmed == "" || path.IsAbs(trimmed) || path.Clean(trimmed) != trimmed ||
		slices.Contains(strings.Split(trimmed, "/"), "..") {
		return fmt.Errorf("the source yielded the path %q, which is not a clean relative path", p)
	}
	return nil
}

// unreadable records the path of an entry the source reported through open
// instead of yielding it, and returns the error that open gives: one wrapping
// ErrEntryUnreadable or ErrEntryChanged. Anything else open returns, a reader
// included, fails the backup, and so does the root or a path named before:
// such an entry is not stored, so a source cannot take one back.
func (s sourcePaths) unreadable(p string, open func() (io.ReadCloser, error)) (reason, err error) {
	if err := checkEntryPath(p); err != nil {
		return nil, err
	}
	norm := normEntryPath(p)
	if _, ok := s[norm]; ok || norm == "" {
		return nil, fmt.Errorf("the source reported %q as unreadable, which is its root or a path it yielded before", p)
	}
	s[norm] = sourceEntry{typ: FileTypeUnsupported}
	rc, err := open()
	switch {
	case dropReason(err) != nil:
		return err, nil
	case err != nil:
		return nil, fmt.Errorf("failed to read %s: %w", p, err)
	}
	if rc != nil {
		_ = rc.Close()
	}
	return nil, fmt.Errorf("the source yielded a reader for %q, which is not a regular file", p)
}

// add records fi and returns the entry to store for it. A hardlink comes back
// with its target as a path from the root, without a trailing "/", and one
// that names another hardlink with the regular file that one names; one to a
// symlink, a fifo or a device node comes back as a copy of that entry under
// its own path: a hardlink in the tree names a regular file.
func (s sourcePaths) add(fi FileInfo) (FileInfo, error) {
	if err := checkEntryPath(fi.Path); err != nil {
		return fi, err
	}
	if storedType(fi.Type) {
		if _, ok := id32(fi.UID); !ok {
			return fi, fmt.Errorf("the source yielded %q with uid %d, which does not fit 32 bits", fi.Path, fi.UID)
		}
		if _, ok := id32(fi.GID); !ok {
			return fi, fmt.Errorf("the source yielded %q with gid %d, which does not fit 32 bits", fi.Path, fi.GID)
		}
	}
	norm := normEntryPath(fi.Path)
	if norm == "" {
		// The root's own entry: it gets the root node, not a place in a node.
		if fi.Type != FileTypeDirectory {
			return fi, fmt.Errorf("the source yielded its root as a %s entry, not a directory", fi.Type)
		}
		if _, ok := s[""]; ok {
			return fi, errors.New("the source yielded its root more than once")
		}
		s[""] = sourceEntry{typ: FileTypeDirectory}
		return fi, nil
	}
	if !storedType(fi.Type) {
		return fi, nil
	}
	if _, ok := s[norm]; ok {
		return fi, fmt.Errorf("the source yielded %q more than once", norm)
	}
	if (fi.Type == FileTypeSymlink || fi.Type == FileTypeHardlink) && fi.LinkDest == "" {
		return fi, fmt.Errorf("the source yielded the link %q without a target", norm)
	}
	if fi.Type == FileTypeHardlink {
		if err := checkEntryPath(fi.LinkDest); err != nil {
			return fi, fmt.Errorf("hardlink %q: %w", norm, err)
		}
		fi.LinkDest = normEntryPath(fi.LinkDest)
		target, ok := s[fi.LinkDest]
		switch {
		case !ok:
			return fi, fmt.Errorf("the source yielded the hardlink %q before its target %q, or the target is missing",
				norm, fi.LinkDest)
		case target.special != nil:
			path := fi.Path
			fi = *target.special
			fi.Path = path
		case target.typ == FileTypeHardlink:
			fi.LinkDest = target.link
		case target.typ != FileTypeRegular:
			return fi, fmt.Errorf("the source yielded the hardlink %q to %q, which is a %s, not a regular file",
				norm, fi.LinkDest, target.typ)
		}
	}
	entry := sourceEntry{typ: fi.Type}
	switch fi.Type {
	case FileTypeSymlink, FileTypeFifo, FileTypeCharDevice, FileTypeBlockDevice:
		entry.special = &fi
	case FileTypeHardlink:
		entry.link = fi.LinkDest
	case FileTypeRegular, FileTypeDirectory, FileTypeUnsupported:
	}
	s[norm] = entry
	return fi, nil
}

// storedType reports whether a tree stores an entry of type t; a backup drops
// the others.
func storedType(t FileType) bool {
	switch t {
	case FileTypeRegular, FileTypeDirectory, FileTypeSymlink, FileTypeHardlink,
		FileTypeFifo, FileTypeCharDevice, FileTypeBlockDevice:
		return true
	case FileTypeUnsupported:
	}
	return false
}

func loadTreeNode(ctx context.Context, trees *objectStore, hash string) (*treeNode, error) {
	data, err := trees.Get(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("tree: failed to load node %s: %w", hash, err)
	}
	node, err := decodeTreeNode(data)
	if err != nil {
		return nil, fmt.Errorf("tree: node %s: %w", hash, err)
	}
	return node, nil
}

// linkTarget is the regular file a hardlink at link names. A tree that holds
// no entry there, or one that is not a regular file, is corrupt; a node on the
// way that does not load keeps its own error. No extra check of link is
// needed: no node holds the name "", "." or "..", so the lookup finds nothing
// at an absolute or unclean path, and resolves only what a sink can restore,
// a leading "./" and a trailing "/" included.
func linkTarget(load func(hash string) (*treeNode, error), root, link string) (treeEntry, error) {
	target, err := lookupTreeEntry(load, root, link)
	switch {
	case errors.Is(err, errNoTreeEntry):
		err = fmt.Errorf("%w: %w", ErrCorruptTree, err)
	case err == nil && target.Type != FileTypeRegular:
		err = fmt.Errorf("%w: target is not a regular file", ErrCorruptTree)
	}
	return target, err
}

// linkSize is the size of the file a hardlink at link names.
func linkSize(load func(hash string) (*treeNode, error), root, link string) (int64, error) {
	target, err := linkTarget(load, root, link)
	return target.Size, err
}

// buildTree organises the flat fileEntry list into a Merkle directory tree,
// seals every treeNode into the tree packs with at most workers at work, and
// returns the root tree hash.
func buildTree(ctx context.Context, trees *objectStore, entries []fileEntry, workers int) (string, error) {
	dirChildren := treeChildren(entries)

	// Every directory reachable from the root, by depth. A directory held by
	// a non-directory entry is not reachable and is not stored.
	levels := [][]string{{""}}
	seen := map[string]struct{}{"": {}}
	for {
		var next []string
		for _, dir := range levels[len(levels)-1] {
			for _, child := range dirChildren[dir] {
				norm := normEntryPath(child.Path)
				if _, ok := seen[norm]; ok || child.Type != FileTypeDirectory {
					continue
				}
				seen[norm] = struct{}{}
				next = append(next, norm)
			}
		}
		if len(next) == 0 {
			break
		}
		levels = append(levels, next)
	}

	// The deepest level is stored first, so every node is stored after its
	// children and the root last. Within a level the nodes are independent.
	hashes := make(map[string]string, len(seen))
	for _, level := range slices.Backward(levels) {
		if err := storeTreeLevel(ctx, trees, level, dirChildren, hashes, workers); err != nil {
			return "", err
		}
	}
	return hashes[""], nil
}

// rootEntryName is the name of the one entry a root node holds.
const rootEntryName = "root"

// storeSnapshotTree stores the tree of entries and returns the one name a
// manifest records for it. A source that yielded its root, an entry at the
// path ".", gets a root node: one directory entry named rootEntryName that
// carries the root's metadata and the hash of the node of the top-level
// entries. Its name is root. A source that yielded none has no root to
// describe, and rootTree names the node of the top-level entries itself.
func storeSnapshotTree(
	ctx context.Context, trees *objectStore, entries []fileEntry, workers int,
) (root, rootTree string, err error) {
	tree, err := buildTree(ctx, trees, entries, workers)
	if err != nil {
		return "", "", err
	}
	i := slices.IndexFunc(entries, func(e fileEntry) bool { return normEntryPath(e.Path) == "" })
	if i < 0 {
		return "", tree, nil
	}
	e := entries[i]
	e.Path = rootEntryName
	data, err := marshalTreeNode("", []fileEntry{e}, map[string]string{rootEntryName: tree})
	if err != nil {
		return "", "", err
	}
	root = trees.name(data)
	if _, err := trees.putNamed(ctx, root, data); err != nil {
		return "", "", fmt.Errorf("tree: failed to store the root node: %w", err)
	}
	return root, "", nil
}

// snapshotRoot returns the root directory of the snapshot m, with the node of
// the top-level entries as its TreeHash. stored reports whether the snapshot
// holds the root's metadata; without it only Type and TreeHash are set. A
// root node that is not one directory entry named rootEntryName is corrupt.
func snapshotRoot(load func(hash string) (*treeNode, error), m *manifest) (root treeEntry, stored bool, err error) {
	if m.Root == "" {
		return treeEntry{Type: FileTypeDirectory, TreeHash: m.RootTree}, false, nil
	}
	node, err := load(m.Root)
	if err != nil {
		return treeEntry{}, false, err
	}
	if len(node.Entries) != 1 || node.Entries[0].Type != FileTypeDirectory || node.Entries[0].Name != rootEntryName {
		return treeEntry{}, false, fmt.Errorf("%w: root node %s does not hold exactly one directory entry named %q",
			ErrCorruptTree, m.Root, rootEntryName)
	}
	return node.Entries[0], true, nil
}

// rootPath is the path the root directory's own entry carries to a Sink, the
// name io/fs gives it.
const rootPath = "."

// walkRootPath is the path Repository.Walk gives the root directory's own
// entry: "." in the form every directory has there.
const walkRootPath = "./"

// treeChildren groups entries by their parent directory, "" for the root,
// and adds the directories a source left out.
func treeChildren(entries []fileEntry) map[string][]fileEntry {
	present := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if norm := normEntryPath(e.Path); norm != "" {
			present[norm] = struct{}{}
		}
	}

	dirChildren := make(map[string][]fileEntry, 64)
	for _, e := range entries {
		norm := normEntryPath(e.Path)
		if norm == "" {
			continue
		}
		parent := normParent(norm)
		dirChildren[parent] = append(dirChildren[parent], e)

		// A source may yield an entry without its directories, as many tar
		// archives do. The missing ones are created, or the entry would be
		// unreachable from the root. A path held by a non-directory is left
		// alone.
		for dir := parent; dir != ""; dir = normParent(dir) {
			if _, ok := present[dir]; ok {
				break
			}
			present[dir] = struct{}{}
			up := normParent(dir)
			dirChildren[up] = append(dirChildren[up], fileEntry{
				Path:    dir,
				Type:    FileTypeDirectory,
				Mode:    0o755,
				UID:     e.UID,
				GID:     e.GID,
				ModTime: e.ModTime,
			})
		}
	}
	return dirChildren
}

// storeTreeLevel stores the nodes of dirs through a chunkWriter, which bounds
// the nodes being sealed, stores identical nodes once and stops the rest on
// the first error. The hashes of their child directories must be in hashes
// already; the level's own hashes land there once every node is stored.
func storeTreeLevel(
	ctx context.Context,
	trees *objectStore,
	dirs []string,
	dirChildren map[string][]fileEntry,
	hashes map[string]string,
	workers int,
) error {
	w := newChunkWriter(ctx, trees, workers)
	stored := make(map[string]string, len(dirs))
	for _, dir := range dirs {
		data, err := marshalTreeNode(dir, dirChildren[dir], hashes)
		if err == nil {
			name := trees.name(data)
			stored[dir] = name
			err = w.put(chunker.Chunk{Hash: name, Data: data})
		}
		if err != nil {
			_ = w.fail(err)
			break
		}
	}
	if err := w.wait(); err != nil {
		return fmt.Errorf("tree: failed to store node: %w", err)
	}
	maps.Copy(hashes, stored)
	return nil
}

// newTreeEntry is the tree entry of child. A directory gets the hash of its
// node from hashes; a directory without one would leave an empty TreeHash in
// the snapshot, so it is an error here rather than a finding at restore time.
func newTreeEntry(child fileEntry, hashes map[string]string) (treeEntry, error) {
	norm := normEntryPath(child.Path)
	te := treeEntry{
		Name:    filepath.Base(norm),
		Type:    child.Type,
		Mode:    UnixMode(child.Mode),
		UID:     child.UID,
		GID:     child.GID,
		ModTime: child.ModTime,
		Xattrs:  child.Xattrs,
		Extra:   child.Extra,

		ChangeTime: child.ChangeTime,
		Inode:      child.Inode,
	}
	// What the type has no place for is left out, as a directory's size is.
	switch child.Type {
	case FileTypeRegular:
		te.Chunks = child.Chunks
		te.Size = refsSize(child.Chunks)
	case FileTypeSymlink, FileTypeHardlink:
		te.LinkDest = child.LinkDest
	case FileTypeCharDevice, FileTypeBlockDevice:
		te.DevMajor, te.DevMinor = child.DevMajor, child.DevMinor
	case FileTypeDirectory, FileTypeFifo, FileTypeUnsupported:
	}
	if child.Type == FileTypeDirectory {
		hash, ok := hashes[norm]
		if !ok {
			return treeEntry{}, fmt.Errorf("tree: directory %s has no stored node", norm)
		}
		te.TreeHash = hash
	}
	return te, nil
}

// pathFilter restricts a tree walk to a set of path prefixes. The zero value
// matches everything.
type pathFilter struct{ prefixes []string }

func newPathFilter(paths []string) pathFilter {
	if len(paths) == 0 {
		return pathFilter{}
	}
	prefixes := make([]string, 0, len(paths))
	for _, p := range paths {
		if p = normEntryPath(p); p != "" {
			prefixes = append(prefixes, p)
		}
	}
	return pathFilter{prefixes: prefixes}
}

func (f pathFilter) all() bool { return len(f.prefixes) == 0 }

// keep reports whether an entry at path was asked for.
func (f pathFilter) keep(path string) bool {
	if f.all() {
		return true
	}
	for _, p := range f.prefixes {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// descend reports whether a directory can still lead to a wanted path. It is
// what prunes whole subtrees before a single chunk is fetched, and it is also
// why a directory on the way to a wanted path is restored itself: the sink
// needs the parents before the children.
func (f pathFilter) descend(dir string) bool {
	if f.all() {
		return true
	}
	for _, p := range f.prefixes {
		if p == dir || strings.HasPrefix(p, dir+"/") || strings.HasPrefix(dir, p+"/") {
			return true
		}
	}
	return false
}

// walkTree visits every fileEntry in the Merkle tree rooted at rootHash.
func walkTree(load func(hash string) (*treeNode, error), rootHash string, fn func(fileEntry) error) error {
	return walkTreeWithPrefix(load, rootHash, "", pathFilter{}, fn)
}

func walkTreeWithPrefix(
	load func(hash string) (*treeNode, error),
	hash, prefix string,
	filter pathFilter,
	fn func(fileEntry) error,
) error {
	node, err := load(hash)
	if err != nil {
		return err
	}
	for _, e := range node.Entries {
		fullPath := e.Name
		if prefix != "" {
			fullPath = prefix + "/" + e.Name
		}
		if err := visitTreeEntry(load, e, fullPath, filter, fn); err != nil {
			return err
		}
	}
	return nil
}

// visitTreeEntry hands one tree entry to fn, or skips it when the filter does
// not want it, and descends into a directory's own node.
func visitTreeEntry(
	load func(hash string) (*treeNode, error),
	e treeEntry,
	fullPath string,
	filter pathFilter,
	fn func(fileEntry) error,
) error {
	info := e.fileInfo(fullPath)

	switch e.Type {
	case FileTypeDirectory:
		if !filter.descend(fullPath) {
			return nil
		}
		info.Path += "/"
		info.Size = 0
		if err := fn(fileEntry{FileInfo: info}); err != nil {
			return err
		}
		if e.TreeHash == "" {
			return nil
		}
		return walkTreeWithPrefix(load, e.TreeHash, fullPath, filter, fn)

	case FileTypeSymlink, FileTypeHardlink, FileTypeFifo, FileTypeCharDevice, FileTypeBlockDevice:
		if !filter.keep(fullPath) {
			return nil
		}
		return fn(fileEntry{FileInfo: info})

	case FileTypeRegular:
		if !filter.keep(fullPath) {
			return nil
		}
		return fn(fileEntry{FileInfo: info, Chunks: e.Chunks, Extra: e.Extra})

	case FileTypeUnsupported:
		// Never stored: no type byte stands for it.
	}
	return nil
}

// errNoTreeEntry marks a lookup that found no entry, as opposed to one whose
// node failed to load, whatever that error wraps.
var errNoTreeEntry = fmt.Errorf("%w", os.ErrNotExist)

// lookupTreeEntry returns the entry at path, a slash path relative to the
// tree rooted at rootHash, loading each node with load. A missing entry wraps
// [os.ErrNotExist] and errNoTreeEntry; a node that does not load wraps neither.
func lookupTreeEntry(load func(hash string) (*treeNode, error), rootHash, path string) (treeEntry, error) {
	hash := rootHash
	parts := strings.Split(normEntryPath(path), "/")
	for i, name := range parts {
		node, err := load(hash)
		if err != nil {
			return treeEntry{}, err
		}
		idx, found := slices.BinarySearchFunc(node.Entries, name, func(e treeEntry, n string) int {
			return strings.Compare(e.Name, n)
		})
		if !found {
			break
		}
		e := node.Entries[idx]
		if i == len(parts)-1 {
			return e, nil
		}
		if e.Type != FileTypeDirectory || e.TreeHash == "" {
			break
		}
		hash = e.TreeHash
	}
	return treeEntry{}, fmt.Errorf("tree: no entry at %s: %w", path, errNoTreeEntry)
}

func normEntryPath(path string) string {
	path = strings.TrimPrefix(path, "./")
	path = strings.TrimSuffix(path, "/")
	if path == "." {
		return ""
	}
	return path
}

func normParent(path string) string {
	dir := filepath.Dir(path)
	if dir == "." {
		return ""
	}
	return dir
}

// collectLiveObjects walks the tree rooted at hash and records every object it
// reaches, trees and chunks in their own set because they live in separate
// namespaces.
func collectLiveObjects(
	ctx context.Context,
	trees *objectStore,
	hash string,
	liveTrees, liveChunks map[string]struct{},
) error {
	if _, seen := liveTrees[hash]; seen {
		return nil
	}
	liveTrees[hash] = struct{}{}
	node, err := loadTreeNode(ctx, trees, hash)
	if err != nil {
		return err
	}
	for _, e := range node.Entries {
		for _, c := range e.Chunks {
			liveChunks[c.ID] = struct{}{}
		}
		if e.TreeHash != "" {
			if err := collectLiveObjects(ctx, trees, e.TreeHash, liveTrees, liveChunks); err != nil {
				return err
			}
		}
	}
	return nil
}
