package ark

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// OpenObject returns the raw content of an object of r for the tests in
// package ark_test, which cannot unseal an object themselves. A chunk or tree
// is read through the index from its pack, and also fails when its content
// does not hash to name.
func OpenObject(ctx context.Context, r *Repository, typ HandleType, name string) ([]byte, error) {
	chunks, trees := r.stores()
	//nolint:exhaustive // the other handle types share the sealed path
	switch typ {
	case BlobFile:
		return chunks.verifying().Get(ctx, name)
	case TreeFile:
		return trees.verifying().Get(ctx, name)
	}
	return r.getSealed(ctx, Handle{Type: typ, Name: name})
}

// PutObject seals data and stores it under h, the way r writes manifests and
// locks. It also seals under a pack namespace, which putSealed refuses.
func PutObject(ctx context.Context, r *Repository, h Handle, data []byte) error {
	obj := r.codec.seal((*[32]byte)(&r.key.DataKey), objectAAD(h), data)
	return r.backend.Put(ctx, h, bytes.NewReader(obj))
}

// UnsealObject opens obj as r would read it back from h.
func UnsealObject(r *Repository, h Handle, obj []byte) ([]byte, error) {
	return r.codec.open((*[32]byte)(&r.key.DataKey), objectAAD(h), obj)
}

// PackTableName is the name the blob table of every pack is sealed under.
const PackTableName = packTableName

// LostPackMarker returns the handle of the lost-pack marker of r.
func LostPackMarker(r *Repository) Handle { return r.lostPacksMarker() }

// SealOverhead is what sealing adds to the payload of an object.
const SealOverhead = sealOverhead

// ObjectName returns the name r stores a chunk or tree of this content under.
func ObjectName(r *Repository, data []byte) string { return keyedName(r.key.IDKey[:], data) }

// RootTree returns the name of the node of the top-level entries of snapshot
// id, whether its manifest names that node or a root node above it.
func RootTree(ctx context.Context, r *Repository, id SnapshotID) (string, error) {
	m, err := r.loadManifest(ctx, id)
	if err != nil {
		return "", err
	}
	return topTree(ctx, r, m)
}

// RootNode returns the name of the root node of snapshot id, "" for a
// snapshot that stores no root directory.
func RootNode(ctx context.Context, r *Repository, id SnapshotID) (string, error) {
	m, err := r.loadManifest(ctx, id)
	if err != nil {
		return "", err
	}
	return m.Root, nil
}

func topTree(ctx context.Context, r *Repository, m *manifest) (string, error) {
	_, trees := r.stores()
	root, _, err := snapshotRoot(func(hash string) (*treeNode, error) { return loadTreeNode(ctx, trees, hash) }, m)
	return root.TreeHash, err
}

// SetPrefetchBytes lowers the floor of the restore prefetch budget of r for
// a test.
func SetPrefetchBytes(r *Repository, n int64) { r.prefetchBytes = n }

// LockClass names the class of a lock as lock errors do.
func LockClass(exclusive bool) string { return lockClass(exclusive) }

// WriteSyntheticIndex stores data index objects that list blobs blobs of
// random names, perPack to a pack, and an empty object under the name of
// every pack: a load finds each listed pack stored, as in a whole repository.
func WriteSyntheticIndex(ctx context.Context, r *Repository, blobs, perPack int) error {
	rng := rand.NewChaCha8([32]byte{13})
	packs := make([]indexedPack, 0, blobs/perPack+1)
	for left := blobs; left > 0; left -= perPack {
		var name [sha256.Size]byte
		_, _ = rng.Read(name[:])
		p := indexedPack{name: hex.EncodeToString(name[:]), entries: make([]packEntry, min(perPack, left))}
		for i := range p.entries {
			_, _ = rng.Read(p.entries[i].name[:])
			p.entries[i].length = 1 << 20
		}
		place(p.entries)
		packs = append(packs, p)
		if err := r.backend.Put(ctx, Handle{Type: DataPackFile, Name: p.name}, bytes.NewReader(nil)); err != nil {
			return err
		}
	}
	_, err := newPackIndex(r.backend, newPackSpace(r.codec, r.key, BlobFile), r.logger).write(ctx, packs)
	return err
}

// LoadDataIndex loads the data index of r from the backend, as the first
// lookup of a run does, and returns the number of blobs it lists with the
// table, for a caller that measures what the table keeps alive.
func LoadDataIndex(ctx context.Context, r *Repository) (int, any, error) {
	t, err := newPackIndex(r.backend, newPackSpace(r.codec, r.key, BlobFile), r.logger).load(ctx)
	if err != nil {
		return 0, nil, err
	}
	return t.count(), t, nil
}

// BlobNames returns the name of every chunk (BlobFile) or tree node
// (TreeFile) the index of r lists, sorted and each once.
func BlobNames(ctx context.Context, r *Repository, typ HandleType) ([]string, error) {
	t, err := newPackIndex(r.backend, newPackSpace(r.codec, r.key, typ), r.logger).load(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, records := range &t.records {
		for _, rec := range records {
			names = append(names, hex.EncodeToString(rec.name[:]))
		}
	}
	return slices.Compact(names), nil
}

// BlobPlace returns the pack that holds a chunk or tree node of r, and the
// offset and length of its sealed bytes in that pack.
func BlobPlace(ctx context.Context, r *Repository, typ HandleType, name string) (Handle, int64, int64, error) {
	space := newPackSpace(r.codec, r.key, typ)
	pack, e, ok, err := newPackIndex(r.backend, space, r.logger).lookup(ctx, name)
	if err == nil && !ok {
		err = fmt.Errorf("%w: %s", ErrObjectNotFound, name)
	}
	return Handle{Type: space.packs, Name: pack}, int64(e.offset), int64(e.length), err
}

// SetClock replaces the clock of r, which times its locks and the index
// checkpoints of a backup.
func SetClock(r *Repository, now func() time.Time) { r.clock = now }

// IndexedPacks returns the names of the packs the index object under h lists
// and the number of blobs it lists in them.
func IndexedPacks(ctx context.Context, r *Repository, h Handle) ([]string, int, error) {
	typ := BlobFile
	if h.Type == TreeIndexFile {
		typ = TreeFile
	}
	var t indexTable
	if err := newPackIndex(r.backend, newPackSpace(r.codec, r.key, typ), r.logger).read(ctx, h.Name, &t); err != nil {
		return nil, 0, err
	}
	names := make([]string, len(t.packs))
	for i, p := range t.packs {
		names[i] = hex.EncodeToString(p[:])
	}
	return names, t.count(), nil
}

// SetLockRefreshInterval sets how often a held lock is rewritten, for every
// lock taken until the returned func restores the old interval.
func SetLockRefreshInterval(d time.Duration) (restore func()) {
	old := lockRefreshInterval
	lockRefreshInterval = d
	return func() { lockRefreshInterval = old }
}

// SetSalvageTimeout sets how long the last flush of a failed backup may take,
// until the returned func restores the old timeout.
func SetSalvageTimeout(d time.Duration) (restore func()) {
	old := salvageTimeout
	salvageTimeout = d
	return func() { salvageTimeout = old }
}

// SetPackLimits lowers the size that closes a pack of r and the number of
// blobs a run of r stores before it lists them in an index object, so a small
// source fills several packs and several index objects.
func SetPackLimits(r *Repository, packBytes, checkpointBlobs int) {
	r.packTarget, r.checkpointBlobs = packBytes, checkpointBlobs
}

// WriteSnapshotCopy stores a copy of snapshot id under name, sealed for that
// name as a build that names snapshots otherwise would store it.
func WriteSnapshotCopy(ctx context.Context, r *Repository, id, name SnapshotID) error {
	m, err := r.loadManifest(ctx, id)
	if err != nil {
		return err
	}
	m.ID = name
	return r.saveManifest(ctx, m)
}

// ChunkOffsets returns where each chunk of the regular file name of s starts,
// for tests that read across chunk boundaries.
func ChunkOffsets(s *SnapshotFS, name string) ([]int64, error) {
	if err := s.rd.enter(); err != nil {
		return nil, err
	}
	defer s.rd.leave()
	e, err := s.find(name)
	if err != nil {
		return nil, err
	}
	offsets := make([]int64, len(e.chunks))
	for i, c := range e.chunks {
		offsets[i] = c.Offset
	}
	return offsets, nil
}

// DecodeTreeNode reports whether data is a tree node as this build stores it.
func DecodeTreeNode(data []byte) error {
	_, err := decodeTreeNode(data)
	return err
}

// ReencodeTreeNode decodes a stored tree node and returns what this build
// stores for the node it read.
func ReencodeTreeNode(data []byte) ([]byte, error) {
	node, err := decodeTreeNode(data)
	if err != nil {
		return nil, err
	}
	return encodeTreeNode(node)
}

// ReplaceRootTree stores data as the node of the top-level entries of
// snapshot id and points its manifest at it, through a root node that carries
// the stored root on when the snapshot has one.
func ReplaceRootTree(ctx context.Context, r *Repository, id SnapshotID, data []byte) error {
	m, err := r.loadManifest(ctx, id)
	if err != nil {
		return err
	}
	session := r.writeSession()
	top := session.trees.name(data)
	if _, err := session.trees.putNamed(ctx, top, data); err != nil {
		return err
	}
	if m.Root == "" {
		m.RootTree = top
	} else {
		_, trees := r.stores()
		node, err := loadTreeNode(ctx, trees, m.Root)
		if err != nil {
			return err
		}
		node.Entries[0].TreeHash = top
		if data, err = encodeTreeNode(node); err != nil {
			return err
		}
		m.Root = session.trees.name(data)
		if _, err := session.trees.putNamed(ctx, m.Root, data); err != nil {
			return err
		}
	}
	if err := session.finish(ctx); err != nil {
		return err
	}
	return r.saveManifest(ctx, m)
}

// RetypeEntry stores the root tree node of snapshot id again with its entry
// name turned into one without content under the type byte typ, and points
// the manifest at it: the snapshot a build that knows typ would have written.
func RetypeEntry(ctx context.Context, r *Repository, id SnapshotID, name string, typ byte) error {
	return patchEntryHead(ctx, r, id, name, func(t, _ *byte) { *t = typ })
}

// FlagEntry is RetypeEntry with the type of a fifo kept and flag bit set on
// the entry: the snapshot a build that knows that bit would have written.
func FlagEntry(ctx context.Context, r *Repository, id SnapshotID, name string, bit uint) error {
	return patchEntryHead(ctx, r, id, name, func(_, flags *byte) { *flags |= 1 << bit })
}

// patchEntryHead turns entry name of the root tree node of snapshot id into a
// fifo, lets patch change its type and flags bytes and stores the node again.
func patchEntryHead(
	ctx context.Context, r *Repository, id SnapshotID, name string, patch func(typ, flags *byte),
) error {
	m, err := r.loadManifest(ctx, id)
	if err != nil {
		return err
	}
	top, err := topTree(ctx, r, m)
	if err != nil {
		return err
	}
	_, trees := r.stores()
	node, err := loadTreeNode(ctx, trees, top)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(node.Entries, func(e treeEntry) bool { return e.Name == name })
	if i < 0 {
		return fmt.Errorf("%w: root entry %s", ErrObjectNotFound, name)
	}
	// A fifo holds nothing behind its head, so its type byte is the only one
	// to change. The head has to be in the node once: the same bytes in a
	// chunk id, a link target or an xattr of another entry would be patched
	// in its place.
	node.Entries[i] = treeEntry{Name: name, Type: FileTypeFifo}
	data, err := encodeTreeNode(node)
	if err != nil {
		return err
	}
	head := append(appendNodeBytes(nil, name), byte(slices.Index(nodeTypes[:], FileTypeFifo)))
	if n := bytes.Count(data, head); n != 1 {
		return fmt.Errorf("the head of entry %s is in its node %d times, want once", name, n)
	}
	at := bytes.Index(data, head) + len(head) - 1
	patch(&data[at], &data[at+1])
	return ReplaceRootTree(ctx, r, id, data)
}

// PointLinkAt stores the root tree node of snapshot id again with the target
// of its hardlink name set to dest, which no backup stores when dest is missing,
// and points the manifest at it.
func PointLinkAt(ctx context.Context, r *Repository, id SnapshotID, name, dest string) error {
	m, err := r.loadManifest(ctx, id)
	if err != nil {
		return err
	}
	top, err := topTree(ctx, r, m)
	if err != nil {
		return err
	}
	_, trees := r.stores()
	node, err := loadTreeNode(ctx, trees, top)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(node.Entries, func(e treeEntry) bool { return e.Name == name && e.Type == FileTypeHardlink })
	if i < 0 {
		return fmt.Errorf("%w: root hardlink %s", ErrObjectNotFound, name)
	}
	node.Entries[i].LinkDest = dest
	data, err := encodeTreeNode(node)
	if err != nil {
		return err
	}
	return ReplaceRootTree(ctx, r, id, data)
}

// Retag returns obj, an object of r sealed under h, sealed again under the
// format byte format with the same nonce and payload: what a later build
// with a codec of that byte stores. A blob table is sealed under
// PackTableName in its pack namespace.
func Retag(r *Repository, h Handle, obj []byte, format byte) ([]byte, error) {
	return retag((*[32]byte)(&r.key.DataKey), objectAAD(h), obj, format)
}

func retag(key *[32]byte, aad string, obj []byte, format byte) ([]byte, error) {
	payload, err := unseal(key, aad, obj)
	if err != nil {
		return nil, err
	}
	aead, _ := chacha20poly1305.NewX(key[:])
	const hdr = 1 + chacha20poly1305.NonceSizeX
	out := append([]byte{format}, obj[1:hdr]...)
	return aead.Seal(out, obj[1:hdr], payload, sealAAD(format, aad)), nil
}

// ManifestRoots returns the root and root_tree keys of the manifest of
// snapshot id.
func ManifestRoots(ctx context.Context, r *Repository, id SnapshotID) (root, rootTree string, err error) {
	m, err := r.loadManifest(ctx, id)
	if err != nil {
		return "", "", err
	}
	return m.Root, m.RootTree, nil
}

// SetManifestRoots stores the manifest of snapshot id again with these root
// and root_tree keys.
func SetManifestRoots(ctx context.Context, r *Repository, id SnapshotID, root, rootTree string) error {
	m, err := r.loadManifest(ctx, id)
	if err != nil {
		return err
	}
	m.Root, m.RootTree = root, rootTree
	return r.saveManifest(ctx, m)
}
