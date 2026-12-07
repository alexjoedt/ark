package ark

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// treeFixture is a three level directory tree of 84 directories with a file
// in each, four empty directories whose nodes are byte-identical, an entry
// without its parents and a directory held by a file.
func treeFixture() []fileEntry {
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	entry := func(path string, typ FileType) fileEntry {
		e := fileEntry{FileInfo: FileInfo{Path: path, Type: typ, Mode: 0o644, ModTime: mtime}}
		if typ == FileTypeRegular {
			e.Size = int64(len(path))
			e.Chunks = []chunkRef{{ID: keyedName([]byte("fixture"), []byte(path)), Length: int64(len(path))}}
		}
		return e
	}
	var entries []fileEntry
	var add func(dir string, depth int)
	add = func(dir string, depth int) {
		entries = append(entries, entry(dir+"/file", FileTypeRegular))
		if depth == 3 {
			return
		}
		for i := range 4 {
			sub := fmt.Sprintf("%s/d%d", dir, i)
			entries = append(entries, entry(sub, FileTypeDirectory))
			add(sub, depth+1)
		}
	}
	add(".", 0)
	for i := range 4 {
		entries = append(entries, entry(fmt.Sprintf("e%d", i), FileTypeDirectory))
	}
	return append(entries,
		entry("x/y/z.txt", FileTypeRegular),
		entry("f", FileTypeRegular),
		entry("f/g", FileTypeDirectory),
		entry("f/g/h", FileTypeRegular),
	)
}

// buildTreeSequential is the depth-first build buildTree replaced: each node
// is stored right after its children, one at a time.
func buildTreeSequential(ctx context.Context, trees *objectStore, entries []fileEntry) (string, error) {
	dirChildren := treeChildren(entries)
	hashes := make(map[string]string)
	var build func(dir string) (string, error)
	build = func(dir string) (string, error) {
		for _, child := range dirChildren[dir] {
			if child.Type == FileTypeDirectory {
				norm := normEntryPath(child.Path)
				hash, err := build(norm)
				if err != nil {
					return "", err
				}
				hashes[norm] = hash
			}
		}
		data, err := marshalTreeNode(dir, dirChildren[dir], hashes)
		if err != nil {
			return "", err
		}
		hash := trees.name(data)
		_, err = trees.putNamed(ctx, hash, data)
		return hash, err
	}
	return build("")
}

// 84 fixture directories, one node for the 4 empty ones, x, x/y and f/g,
// plus the root. f/g is held by a file and is not reachable, so it is not
// stored.
const treeFixtureNodes = 88

// storedNodes finishes session and returns the name of every tree node in
// the tree packs of b, one per copy.
func storedNodes(t *testing.T, b *stubBackend, session *packSession) []string {
	t.Helper()
	if err := session.finish(context.Background()); err != nil {
		t.Fatalf("finish: %v", err)
	}
	var names []string
	for key, pack := range b.objects {
		if !strings.HasPrefix(key, TreePackFile.String()+"/") {
			continue
		}
		entries, err := session.trees.space.parse(pack)
		if err != nil {
			t.Fatalf("parse %s: %v", key, err)
		}
		for _, e := range entries {
			names = append(names, hex.EncodeToString(e.name[:]))
		}
	}
	slices.Sort(names)
	return names
}

func TestBuildTreeMatchesSequential(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	key := newMasterKey("repo")

	seqBackend := newStubBackend()
	session := testSession(seqBackend, codec, key)
	want, err := buildTreeSequential(ctx, session.trees, treeFixture())
	if err != nil {
		t.Fatalf("sequential build: %v", err)
	}
	seq := storedNodes(t, seqBackend, session)
	if len(seq) != treeFixtureNodes {
		t.Fatalf("sequential build stored %d tree nodes, want %d", len(seq), treeFixtureNodes)
	}

	for _, workers := range []int{1, 8} {
		b := newStubBackend()
		session := testSession(b, codec, key)
		got, err := buildTree(ctx, session.trees, treeFixture(), workers)
		if err != nil {
			t.Fatalf("workers %d: %v", workers, err)
		}
		if got != want {
			t.Errorf("workers %d: root %s, sequential root %s", workers, got, want)
		}
		// Same nodes, so a check of either repository reports the same, and
		// each once: identical nodes of one level or of two go into a pack
		// one time.
		if par := storedNodes(t, b, session); !slices.Equal(seq, par) {
			t.Errorf("workers %d: stored %d tree nodes, sequential build stored %d", workers, len(par), len(seq))
		}
	}
}

// gatedBackend counts tree Puts in flight and runs hook on each before it
// stores.
type gatedBackend struct {
	*stubBackend
	inFlight, calls atomic.Int32
	hook            func(ctx context.Context, call int32) error

	mu   sync.Mutex
	peak int32
}

func (b *gatedBackend) Put(ctx context.Context, h Handle, r io.Reader) error {
	n := b.inFlight.Add(1)
	defer b.inFlight.Add(-1)
	b.mu.Lock()
	b.peak = max(b.peak, n)
	b.mu.Unlock()
	if err := b.hook(ctx, b.calls.Add(1)); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.stubBackend.Put(ctx, h, r)
}

// failListBackend fails every List, which is the first request a tree build
// issues: the lookup of its first node loads the index.
type failListBackend struct {
	Backend
	err error
}

func (b failListBackend) List(context.Context, HandleType, func(BlobInfo) error) error { return b.err }

func TestBuildTreeStopsOnFirstError(t *testing.T) {
	codec := newObjectCodec()
	defer codec.Close()
	key := newMasterKey("repo")
	errList := errors.New("list failed")

	t.Run("backend error", func(t *testing.T) {
		b := failListBackend{Backend: newStubBackend(), err: errList}
		_, err := buildTree(context.Background(), testSession(b, codec, key).trees, treeFixture(), 4)
		if !errors.Is(err, errList) {
			t.Fatalf("buildTree returned %v, want %v", err, errList)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b := newIndexBackend(newStubBackend())
		b.onList = func(HandleType) { cancel() }
		_, err := buildTree(ctx, testSession(b, codec, key).trees, treeFixture(), 4)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("buildTree returned %v, want %v", err, context.Canceled)
		}
		if _, _, total := b.calls(TreePackFile); total != 1 {
			t.Errorf("%d requests after the cancel, want the one List", total)
		}
	})
}

// TestMarshalTreeNodeStoresTheBinaryNode: what the write path stores decodes
// with the node codec, sorted by name, and a regular file's size is that of
// its chunks whatever the source reported.
func TestMarshalTreeNodeStoresTheBinaryNode(t *testing.T) {
	entries := []fileEntry{
		{Path: "d/z", Type: FileTypeSymlink, LinkDest: "f"},
		{
			Path: "d/f", Type: FileTypeRegular, Size: 99, LinkDest: "stray",
			Chunks: []chunkRef{{ID: nodeID(1), Length: 3}, {ID: nodeID(2), Length: 4}},
		},
	}
	data, err := marshalTreeNode("d", entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	node, err := decodeTreeNode(data)
	if err != nil {
		t.Fatalf("decodeTreeNode: %v", err)
	}
	if len(node.Entries) != 2 || node.Entries[0].Name != "f" || node.Entries[1].Name != "z" {
		t.Fatalf("entries %+v, want f before z", node.Entries)
	}
	f := node.Entries[0]
	if f.Size != 7 || f.Chunks[1].Offset != 3 || f.LinkDest != "" {
		t.Errorf("file reads back as %+v, want size 7, second offset 3, no link target", f)
	}
}

// TestMarshalTreeNodeRefusesANodeOverTheBlobLimit: a node too long for a pack
// is refused when it is encoded, with the directory and the limit named.
func TestMarshalTreeNodeRefusesANodeOverTheBlobLimit(t *testing.T) {
	entries := []fileEntry{{Path: "d/f", Type: FileTypeRegular}}
	data, err := marshalTreeNode("d", entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := maxSealedBlob
	t.Cleanup(func() { maxSealedBlob = old })

	maxSealedBlob = int64(len(data)) + sealOverhead
	if _, err := marshalTreeNode("d", entries, nil); err != nil {
		t.Fatalf("a node that just fits: %v", err)
	}
	maxSealedBlob--
	_, err = marshalTreeNode("d", entries, nil)
	want := fmt.Sprintf("over the limit of %d bytes", len(data)-1)
	if err == nil || !strings.Contains(err.Error(), `directory "d"`) || !strings.Contains(err.Error(), want) {
		t.Errorf("marshalTreeNode = %v, want an error naming directory d and %q", err, want)
	}
	_, err = marshalTreeNode("", []fileEntry{{Path: "f", Type: FileTypeRegular}}, nil)
	if err == nil || !strings.Contains(err.Error(), `directory "."`) {
		t.Errorf("marshalTreeNode of the root = %v, want an error naming directory .", err)
	}
}

// TestMarshalTreeNodeRefusesANameTwice: a node holds a name once, whatever
// the two entries are, and the error names the path.
func TestMarshalTreeNodeRefusesANameTwice(t *testing.T) {
	for name, twice := range map[string][]fileEntry{
		"two files": {
			{Path: "d/a", Type: FileTypeRegular},
			{Path: "d/b", Type: FileTypeRegular},
			{Path: "./d/a", Type: FileTypeRegular},
		},
		"file and directory": {
			{Path: "d/a", Type: FileTypeRegular},
			{Path: "d/a/", Type: FileTypeDirectory},
		},
	} {
		_, err := marshalTreeNode("d", twice, map[string]string{"d/a": nodeID(1)})
		if err == nil || !strings.Contains(err.Error(), `"d/a" more than once`) {
			t.Errorf("%s: marshalTreeNode returned %v, want an error naming d/a", name, err)
		}
	}
}

// TestTreeNodeModeIsModeTAnd07777 pins the meaning of mode in a node: the
// permission bits with setuid 04000, setgid 02000 and sticky 01000, whatever
// else the source left in FileInfo.Mode, and the same bits in Go's form on
// the way back out.
func TestTreeNodeModeIsModeTAnd07777(t *testing.T) {
	for _, tc := range []struct {
		in   fs.FileMode
		want uint32
		back fs.FileMode
	}{
		{0o644, 0o644, 0o644},
		{fs.ModeSetuid | 0o755, 0o4755, fs.ModeSetuid | 0o755},
		{fs.ModeSetgid | 0o775, 0o2775, fs.ModeSetgid | 0o775},
		{fs.ModeSticky | 0o777, 0o1777, fs.ModeSticky | 0o777},
		{fs.ModeDir | fs.ModeSetgid | 0o775, 0o2775, fs.ModeSetgid | 0o775},
		{fs.ModeSymlink | 0o777, 0o777, 0o777},
		{fs.ModeDevice | fs.ModeCharDevice | fs.ModeAppend | fs.ModeTemporary | 0o600, 0o600, 0o600},
	} {
		typ := FileTypeRegular
		if tc.in.IsDir() {
			typ = FileTypeDirectory
		}
		entry := fileEntry{Path: "e", Type: typ, Mode: tc.in}
		te, err := newTreeEntry(entry, map[string]string{"e": "hash"})
		if err != nil {
			t.Fatal(err)
		}
		if te.Mode != tc.want {
			t.Errorf("mode %v is stored as %#o, want %#o", tc.in, te.Mode, tc.want)
		}
		if got := te.fileInfo("e").Mode; got != tc.back {
			t.Errorf("stored mode %#o reads as %v, want %v", te.Mode, got, tc.back)
		}
	}
}

func TestLinkTargetRefusesWhatIsNotAFile(t *testing.T) {
	t.Parallel()
	nodes := map[string]*treeNode{
		"root": {Entries: []treeEntry{
			{Name: "dir", Type: FileTypeDirectory, TreeHash: "dir"},
			{Name: "file", Type: FileTypeRegular, Chunks: []chunkRef{{ID: "c", Length: 4}}, Size: 4},
			{Name: "sym", Type: FileTypeSymlink},
		}},
		"dir": {},
	}
	load := func(hash string) (*treeNode, error) {
		if n, ok := nodes[hash]; ok {
			return n, nil
		}
		return nil, fmt.Errorf("get %s: %w", hash, os.ErrNotExist)
	}
	if size, err := linkSize(load, "root", "file"); err != nil || size != 4 {
		t.Errorf("linkSize(file) = %d, %v, want 4", size, err)
	}
	for _, link := range []string{"missing", "dir/missing", "sym", "dir"} {
		if _, err := linkSize(load, "root", link); !errors.Is(err, ErrCorruptTree) {
			t.Errorf("linkSize(%q) = %v, want ErrCorruptTree", link, err)
		}
	}
	if _, err := linkSize(load, "gone", "file"); errors.Is(err, ErrCorruptTree) || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a node that does not load = %v, want its own error", err)
	}
}

// downBackend fails every read once down is set.
type downBackend struct {
	*stubBackend
	down atomic.Bool
}

var errBackendDown = errors.New("backend down")

func (b *downBackend) Get(ctx context.Context, h Handle) (io.ReadCloser, error) {
	if b.down.Load() {
		return nil, errBackendDown
	}
	return b.stubBackend.Get(ctx, h)
}

func (b *downBackend) GetRange(ctx context.Context, h Handle, offset, length int64) ([]byte, error) {
	if b.down.Load() {
		return nil, errBackendDown
	}
	return b.stubBackend.GetRange(ctx, h, offset, length)
}

// TestWalkSnapshotReturnsALinkTargetThatFailsToLoad: a hardlink whose target
// does not load is not a broken link. The walk ends with the read error
// instead of handing it to badLink, which gets the link without a target.
func TestWalkSnapshotReturnsALinkTargetThatFailsToLoad(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	b := &downBackend{stubBackend: newStubBackend()}
	session := testSession(b, codec, newMasterKey("repo"))
	entry := func(p string, typ FileType, dest string) fileEntry {
		e := fileEntry{}
		e.Path, e.Type, e.Mode, e.LinkDest = p, typ, 0o644, dest
		return e
	}
	root, err := buildTree(ctx, session.trees, []fileEntry{
		entry("d", FileTypeDirectory, ""),
		entry("d/a", FileTypeRegular, ""),
		entry("k", FileTypeRegular, ""),
		entry("l", FileTypeHardlink, "d/a"),
		entry("m", FileTypeHardlink, "gone"),
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.finish(ctx); err != nil {
		t.Fatal(err)
	}

	// The filter keeps d out of the first pass, so the node of d is first
	// read for the target of l, after k took the backend down. Without the
	// cache of whole packs that read reaches the backend.
	trees := *session.trees
	trees.packs = nil
	var bad []error
	err = walkSnapshot(ctx, &trees, &manifest{RootTree: root}, newPathFilter([]string{"k", "l", "m"}),
		func(err error) { bad = append(bad, err) },
		func(fe fileEntry) error {
			b.down.Store(true)
			return nil
		})
	if !errors.Is(err, errBackendDown) || len(bad) != 0 {
		t.Errorf("walk with the backend down = %v, bad links %v, want the read error and none", err, bad)
	}

	b.down.Store(false)
	bad = nil
	err = walkSnapshot(ctx, &trees, &manifest{RootTree: root}, newPathFilter([]string{"k", "l", "m"}),
		func(err error) { bad = append(bad, err) }, func(fileEntry) error { return nil })
	if err != nil || len(bad) != 1 || !errors.Is(bad[0], ErrCorruptTree) ||
		!strings.Contains(bad[0].Error(), "hardlink m:") {
		t.Errorf("walk = %v, bad links %v, want m alone", err, bad)
	}
}
