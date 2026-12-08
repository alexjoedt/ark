package ark

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/chacha20poly1305"
)

// The first byte of a sealed object names the codec of what follows it: a
// nonce, then the XChaCha20-Poly1305 sealed payload. Every build reads both
// codecs. The byte is part of the associated data, so a changed one does not
// open: without that a zstd frame relabelled raw would come back as content.
const (
	// formatZstd: the payload is the zstd frame of the content.
	formatZstd byte = 0x02
	// formatRaw: the payload is the content. seal picks it when the zstd
	// frame would not be smaller.
	formatRaw byte = 0x03
)

// knownFormat reports whether b is a format byte this build opens.
func knownFormat(b byte) bool { return b == formatZstd || b == formatRaw }

// sealOverhead is what seal adds to the payload: format byte, nonce, tag.
const sealOverhead = 1 + chacha20poly1305.NonceSizeX + chacha20poly1305.Overhead

// The most bytes a lock, a manifest and an index object hold, stored and
// decompressed alike. A reader refuses a larger one as ErrUnsupportedFormat
// without holding more than the maximum: one stored larger before it checks
// the tag, one that decompresses larger after. A writer keeps the content
// sealOverhead under it, so the object fits stored raw.
// The lost-pack marker has none: it is never read, only asked for.
const (
	maxLockObject     = 64 << 10
	maxManifestObject = 1 << 20
	maxIndexObject    = 64 << 20
)

// objectMaxima holds the maximum of every kind of single object that is read.
var objectMaxima = map[HandleType]int{ //nolint:exhaustive // the other kinds are never read whole or are blobs
	LockFile:      maxLockObject,
	SnapshotFile:  maxManifestObject,
	DataIndexFile: maxIndexObject,
	TreeIndexFile: maxIndexObject,
}

// checkFits refuses content of n bytes that the object under h, sealed, could
// not hold: more than its maximum less sealOverhead.
func checkFits(h Handle, n int) error {
	if limit, ok := objectMaxima[h.Type]; ok && n > limit-sealOverhead {
		return fmt.Errorf("ark: refusing to store %s object %s of %d bytes, a reader takes at most %d",
			h.Type, h.Name, n, limit-sealOverhead)
	}
	return nil
}

var (
	// errSealBroken is returned by open when the tag does not verify.
	errSealBroken = errors.New("ark: sealed object does not authenticate")
	// errNameMismatch is returned by a verifying store when an object opens
	// but its content does not hash to its name.
	errNameMismatch = errors.New("ark: object content does not match its name")
	// errNotIndexed says why an object is missing: no index object lists it
	// in a pack that was stored when the index was loaded. A pack that holds
	// it may still be stored, unlisted.
	errNotIndexed = errors.New("no index object lists it in a stored pack")
	// errPackLost says why an object is missing: the index lists it only in
	// packs that were not stored when the index was loaded.
	errPackLost = errors.New("the index lists it only in packs that are not stored")
)

// objectCodec seals and opens data objects and key files.
// The zstd encoder and decoder are safe for concurrent use, so one codec
// serves every objectStore of a repository.
type objectCodec struct {
	enc *zstd.Encoder
	dec *zstd.Decoder
	// capped decodes the objects of objectMaxima, by their maximum: it stops
	// once a frame decodes to more. The library clamps a decoder's window to
	// its output limit, so a decoder takes at least maxZstdWindow of output
	// and openCapped holds the content to the maximum.
	capped map[int]*zstd.Decoder
}

// maxZstdWindow is the largest zstd window any reader takes, the one RFC 8878
// asks every decoder to support and the most a writer uses.
const maxZstdWindow = 8 << 20

func newObjectCodec() *objectCodec {
	// These allocations never fail with the default options and a maximum
	// above 0.
	enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	dec, _ := zstd.NewReader(nil, zstd.WithDecoderMaxWindow(maxZstdWindow))
	c := &objectCodec{enc: enc, dec: dec, capped: map[int]*zstd.Decoder{}}
	limits := []int{maxPlainObject, maxKeyContent}
	for _, limit := range objectMaxima {
		limits = append(limits, limit)
	}
	for _, limit := range limits {
		if c.capped[limit] == nil {
			c.capped[limit], _ = zstd.NewReader(nil,
				zstd.WithDecoderMaxWindow(maxZstdWindow),
				zstd.WithDecoderMaxMemory(uint64(max(limit, maxZstdWindow))))
		}
	}
	return c
}

// Close releases the pooled zstd encoder and decoders.
func (c *objectCodec) Close() {
	_ = c.enc.Close()
	c.dec.Close()
	for _, d := range c.capped {
		d.Close()
	}
}

// seal returns the sealed form of data: the format byte, a random nonce, then
// XChaCha20-Poly1305 over the payload with the format byte and aad bound to
// the tag. The payload is the zstd frame of data, or data itself when the
// frame is not smaller.
func (c *objectCodec) seal(key *[32]byte, aad string, data []byte) []byte {
	const hdr = 1 + chacha20poly1305.NonceSizeX
	out := make([]byte, hdr, sealOverhead+len(data)/2)
	out[0] = formatZstd
	rand.Read(out[1:hdr])
	// Compress behind the header and seal in place, one buffer for both.
	out = c.enc.EncodeAll(data, out)
	if len(out)-hdr >= len(data) {
		out[0] = formatRaw
		out = append(out[:hdr], data...)
	}
	return sealPayload(key, aad, out)
}

// sealPayload seals in place what seal prepared: out holds the format byte,
// the nonce and the payload, and comes back with the payload encrypted and the
// tag appended. The format test vectors call it with a fixed nonce.
func sealPayload(key *[32]byte, aad string, out []byte) []byte {
	const hdr = 1 + chacha20poly1305.NonceSizeX
	aead, _ := chacha20poly1305.NewX(key[:]) // fails only on a wrong key size
	out = slices.Grow(out, chacha20poly1305.Overhead)
	return aead.Seal(out[:hdr], out[1:hdr], out[hdr:], sealAAD(out[0], aad))
}

// open reverses seal. A changed byte, the format byte among them, a different
// key or a different aad return errSealBroken. An object that authenticates
// under a format byte this build does not know is ErrUnsupportedFormat, and
// so is a zstd frame that authenticates and does not decode: only a holder of
// the key wrote it, with a dictionary, a window or a frame this build lacks.
func (c *objectCodec) open(key *[32]byte, aad string, obj []byte) ([]byte, error) {
	return c.openWith(c.dec, key, aad, obj, 0)
}

// openCapped is open for an object whose content has the maximum limit: a
// zstd frame that decodes to more is ErrUnsupportedFormat, whatever its
// window up to maxZstdWindow. A first frame that declares a content size above
// limit is refused before any decoding. A limit below maxZstdWindow also stops
// the decoding at limit, so no frame makes a reader decode more than a block
// past it. A raw payload is shorter than obj, which the caller holds to limit.
func (c *objectCodec) openCapped(key *[32]byte, aad string, obj []byte, limit int) ([]byte, error) {
	return c.openWith(c.capped[limit], key, aad, obj, limit)
}

func (c *objectCodec) openWith(dec *zstd.Decoder, key *[32]byte, aad string, obj []byte, limit int) ([]byte, error) {
	payload, err := unseal(key, aad, obj)
	if err != nil {
		return nil, err
	}
	if obj[0] == formatRaw {
		return payload, nil
	}
	if limit > 0 {
		var h zstd.Header
		if h.Decode(payload) == nil && h.HasFCS && h.FrameContentSize > uint64(limit) {
			return nil, fmt.Errorf("%w: zstd frame declares %d bytes, %w of %d",
				ErrUnsupportedFormat, h.FrameContentSize, errTooLarge, limit)
		}
	}
	if limit > 0 && limit < maxZstdWindow {
		return decodeUpTo(payload, limit)
	}
	data, err := dec.DecodeAll(payload, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: zstd frame does not decode: %w", ErrUnsupportedFormat, err)
	}
	if limit > 0 && len(data) > limit {
		return nil, fmt.Errorf("%w: object decompresses to %d bytes, %w of %d",
			ErrUnsupportedFormat, len(data), errTooLarge, limit)
	}
	return data, nil
}

// decodeUpTo decodes payload as far as limit and one byte more, for an object
// whose maximum is below what DecodeAll takes of any frame. A frame that
// declares no size, or a second one that declares a larger, so costs a
// decoder at most a block past limit, not maxZstdWindow bytes.
func decodeUpTo(payload []byte, limit int) ([]byte, error) {
	d, err := zstd.NewReader(bytes.NewReader(payload),
		zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxZstdWindow))
	if err != nil {
		return nil, fmt.Errorf("ark: failed to start a zstd decoder: %w", err)
	}
	defer d.Close()
	data, err := io.ReadAll(io.LimitReader(d, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("%w: zstd frame does not decode: %w", ErrUnsupportedFormat, err)
	}
	if len(data) > limit {
		return nil, fmt.Errorf("%w: decompressed object is %w of %d bytes",
			ErrUnsupportedFormat, errTooLarge, limit)
	}
	return data, nil
}

// unseal authenticates obj and returns the payload it seals, a zstd frame or
// the content by the format byte: all of open but the decompression.
//
// The format byte is judged after the tag, which covers it. An unknown byte
// on an object that authenticates was put there by a holder of the key, a
// later build with another codec, and is ErrUnsupportedFormat. An unknown
// byte on anything else is damage like any other: were it judged first, a
// zeroed object would read as a format this build lacks, and nothing that
// skips, lists or repairs corruption would touch it.
func unseal(key *[32]byte, aad string, obj []byte) ([]byte, error) {
	if len(obj) == 0 {
		return nil, fmt.Errorf("%w: object is empty", errSealBroken)
	}
	if len(obj) < sealOverhead {
		return nil, errSealBroken
	}
	aead, _ := chacha20poly1305.NewX(key[:])
	nonce := obj[1 : 1+chacha20poly1305.NonceSizeX]
	payload, err := aead.Open(nil, nonce, obj[1+chacha20poly1305.NonceSizeX:], sealAAD(obj[0], aad))
	if err != nil {
		return nil, errSealBroken
	}
	if !knownFormat(obj[0]) {
		return nil, fmt.Errorf("%w: unknown object format byte 0x%02x", ErrUnsupportedFormat, obj[0])
	}
	return payload, nil
}

// sealAAD is what the tag of a sealed object covers besides the payload: the
// format byte, then aad.
func sealAAD(format byte, aad string) []byte {
	return append([]byte{format}, aad...)
}

// objectAAD is the associated data an object is sealed with, so an object
// moved to another name or namespace does not open. Under a pack namespace it
// is the AAD of every blob table (packTableName), so no other object is
// sealed there.
func objectAAD(h Handle) string { return h.Type.String() + "/" + h.Name }

// putSealed seals data with the data key and writes it under h, replacing
// what is there. Manifests and locks go through it: their names are chosen,
// not derived from content.
func (r *Repository) putSealed(ctx context.Context, h Handle, data []byte) error {
	if h.Type == DataPackFile || h.Type == TreePackFile {
		return fmt.Errorf("ark: refusing to seal a %s object: its associated data is that of the blob tables", h.Type)
	}
	if err := checkFits(h, len(data)); err != nil {
		return err
	}
	obj := r.codec.seal((*[32]byte)(&r.key.DataKey), objectAAD(h), data)
	if err := r.backend.Put(ctx, h, bytes.NewReader(obj)); err != nil {
		return fmt.Errorf("ark: failed to store %s object %s: %w", h.Type, h.Name, err)
	}
	return nil
}

// getSealed reads and opens the object under h with the data key.
func (r *Repository) getSealed(ctx context.Context, h Handle) ([]byte, error) {
	return readSealed(ctx, r.backend, r.codec, (*[32]byte)(&r.key.DataKey), h)
}

// readSealed reads and opens the object under h, a kind of objectMaxima.
// Errors wrap ErrNotFound from the backend, errSealBroken for an object that
// was changed or moved, and ErrUnsupportedFormat for one under a format byte
// this build does not know or above its maximum, stored or decompressed.
func readSealed(ctx context.Context, b Backend, c *objectCodec, key *[32]byte, h Handle) ([]byte, error) {
	limit, ok := objectMaxima[h.Type]
	if !ok {
		return nil, fmt.Errorf("ark: %s objects have no maximum to read them with", h.Type)
	}
	rc, err := b.Get(ctx, h)
	if err != nil {
		return nil, fmt.Errorf("ark: failed to read %s object %s: %w", h.Type, h.Name, err)
	}
	defer rc.Close()
	obj, err := readAtMost(rc, fmt.Sprintf("%s object %s", h.Type, h.Name), limit)
	if err != nil {
		return nil, err
	}
	data, err := c.openCapped(key, objectAAD(h), obj, limit)
	if err != nil {
		return nil, fmt.Errorf("ark: failed to open %s object %s: %w", h.Type, h.Name, err)
	}
	return data, nil
}

// readWhole returns the whole object stored under h, as stored.
func readWhole(ctx context.Context, b Backend, h Handle) ([]byte, error) {
	rc, err := b.Get(ctx, h)
	if err != nil {
		return nil, fmt.Errorf("ark: failed to read %s object %s: %w", h.Type, h.Name, err)
	}
	defer rc.Close()

	obj, err := io.ReadAll(rc)
	if err != nil {
		return nil, fmt.Errorf("ark: failed to read %s object %s: %w", h.Type, h.Name, err)
	}
	return obj, nil
}

// treePackCacheBytes bounds the whole tree packs an operation keeps in memory:
// a walk reads the nodes of one pack close together, so a pack is fetched
// once and its neighbours stay for the walks that follow.
const treePackCacheBytes = 64 << 20

// objectStore is a content-addressable store of the chunks or the tree nodes
// of a repository. An object is named by the HMAC-SHA256 of its raw content
// under the ID key and sealed with the data key, so its name reveals nothing
// without the keys and does not depend on how it is encoded. The sealed
// objects are stored in packs, and an object is present once an index object
// lists it.
//
// A store serves one operation: its index is loaded at the first lookup and
// never listed again, so it does not see what another writer stores later.
type objectStore struct {
	backend Backend
	space   *packSpace
	index   *packIndex
	// verify makes Get recompute the name of every object it reads.
	verify bool
	// packs holds whole packs, by name. With it Get fetches the pack of an
	// object whole and serves the objects beside it from memory; without it
	// every Get is one range read.
	packs *packCache
	// suspects, when set, collects the blobs Get could not open, by pack.
	// Check sets it: nothing that reads concurrently does.
	suspects map[string][]packEntry
	// misnamed collects the suspect packs checkSuspects reported as not
	// named by their hash, so that readPacks does not report them again.
	misnamed []string
	// held and writer take what putNamed stores. They are set on the stores
	// of a packSession; any other store only reads.
	held   *heldBlobs
	writer *packWriter
}

// stores returns the chunk and the tree store of one operation. They issue no
// request before their first use. A load of the chunk index that finds a lost
// data pack or an index object that does not open stores the lost-pack marker;
// a marker it fails to store is logged and the operation goes on, so a read,
// a check or a repair still runs on a repository that takes no write.
func (r *Repository) stores() (chunks, trees *objectStore) {
	open := func(blobs HandleType) *objectStore {
		space := newPackSpace(r.codec, r.key, blobs)
		return &objectStore{backend: r.backend, space: space, index: newPackIndex(r.backend, space, r.logger)}
	}
	chunks, trees = open(BlobFile), open(TreeFile)
	chunks.index.lost = func(ctx context.Context) error {
		err := r.markLostPacks(ctx)
		switch {
		case errors.Is(err, ErrUnsupportedFormat):
			r.logger.InfoContext(ctx, "the lost-pack marker stays unstored, this build may not write to "+
				"the repository", "reason", err)
		case err != nil:
			r.logger.WarnContext(ctx, "failed to store the lost-pack marker, a backup that takes files "+
				"unchanged from their parent does not see the loss until another index load stores it",
				"error", err)
		}
		return nil
	}
	trees.packs = newPackCache()
	return chunks, trees
}

// packCache is the LRU of whole tree packs of one operation. A pack pushed
// out is read by range for a while: fetching it whole for every blob would
// cost a pack per blob in a walk larger than the cache. Once those range reads
// have cost what the pack does, a request counted as packRangeGap bytes, it is
// fetched whole again, so the walks of many snapshots over the same trees do
// not end at one request per node either.
type packCache struct {
	*chunkCache
	mu sync.Mutex
	// credit is what the range reads of a pack may still cost, by pack. A
	// pack has none before it was fetched whole.
	credit map[string]int64
}

func newPackCache() *packCache {
	return &packCache{chunkCache: newChunkCache(treePackCacheBytes), credit: make(map[string]int64)}
}

// put holds whole, the pack named pack as it was just fetched.
func (c *packCache) put(pack string, whole []byte) {
	c.chunkCache.put(pack, whole)
	c.mu.Lock()
	c.credit[pack] = int64(len(whole))
	c.mu.Unlock()
}

// byRange reports whether a blob of length bytes in the pack named pack,
// which c does not hold, is read by range, and charges the pack for it.
func (c *packCache) byRange(pack string, length uint32) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.credit[pack] <= 0 {
		return false
	}
	c.credit[pack] -= int64(length) + packRangeGap
	return true
}

// verifying returns a copy of s whose Get fails with errNameMismatch when an
// object does not hash to its name.
func (s *objectStore) verifying() *objectStore {
	v := *s
	v.verify = true
	return &v
}

// name returns the object name of data: its HMAC-SHA256 under the ID key, hex.
func (s *objectStore) name(data []byte) string { return keyedName(s.space.idKey, data) }

// keyedName returns the name of an object that is named by its content: the
// HMAC-SHA256 of data under the ID key, hex.
func keyedName(idKey, data []byte) string {
	mac := hmac.New(sha256.New, idKey)
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

// putNamed stores data, whose name the caller holds, and returns the number
// of bytes it adds to a pack. A stored size of 0 means the object was already
// present, in the index or in a pack this run wrote, and nothing was written.
// The object is durable and present for others only once the session of s
// has listed its pack in an index object.
func (s *objectStore) putNamed(ctx context.Context, name string, data []byte) (int, error) {
	blob, present, err := s.present(ctx, name)
	if err != nil || present {
		return 0, err
	}
	if !s.held.claim(blob) {
		return 0, nil
	}
	obj := s.space.codec.seal(s.space.dataKey, objectAAD(Handle{Type: s.space.blobs, Name: name}), data)
	if err := s.writer.add(ctx, name, obj); err != nil {
		s.held.release(blob)
		return 0, err
	}
	return len(obj), nil
}

// present reports whether a stored pack holds the blob named name or this run
// stores it, and returns the blob's name as bytes. A name that is none is an
// error. Only a writing run, which holds its blobs, asks.
func (s *objectStore) present(ctx context.Context, name string) (blob [sha256.Size]byte, ok bool, err error) {
	blob, ok = parseName(name)
	if !ok {
		return blob, false, fmt.Errorf("ark: invalid %s name %q", s.space.blobs, name)
	}
	if _, _, ok, err = s.index.find(ctx, blob); err != nil || ok {
		return blob, ok, err
	}
	return blob, s.held.holds(blob), nil
}

// Get returns the raw content of the object stored under name. An object no
// index lists, or whose pack is gone, wraps ErrMissingChunk or ErrMissingTree. One that was changed
// or moved from another name fails to open, with ErrCorruptChunk or
// ErrCorruptTree by namespace.
func (s *objectStore) Get(ctx context.Context, name string) ([]byte, error) {
	pack, e, err := s.locate(ctx, name)
	if err != nil {
		return nil, err
	}
	var data []byte
	if s.packs == nil {
		data, err = s.space.readBlob(ctx, s.backend, pack, e)
	} else {
		data, err = s.fromWholePack(ctx, pack, e)
	}
	return s.checked(pack, e, data, err)
}

// locate returns the pack and the place in it of the object stored under name.
// An object no index lists in a stored pack wraps the missing error of the
// namespace and says whether a pack that is not stored lists it.
func (s *objectStore) locate(ctx context.Context, name string) (string, packEntry, error) {
	pack, e, ok, err := s.index.lookup(ctx, name)
	if err != nil || ok {
		return pack, e, err
	}
	listed, err := s.index.lists(ctx, name)
	if err != nil {
		return "", packEntry{}, err
	}
	why := errNotIndexed
	if listed {
		why = errPackLost
	}
	return "", packEntry{}, fmt.Errorf("ark: failed to read %s object %s: %w: %w",
		s.space.blobs, name, s.space.missingErr, why)
}

// checked is what every read does with data and err, the outcome of reading
// and opening the blob at e of the pack named pack. A blob that did not open
// is noted when s collects such blobs, and a verifying store fails one that
// does not hash to its name.
func (s *objectStore) checked(pack string, e packEntry, data []byte, err error) ([]byte, error) {
	if err != nil {
		if s.suspects != nil && errors.Is(err, s.space.corruptErr) {
			s.suspects[pack] = append(s.suspects[pack], e)
		}
		if errors.Is(err, ErrNotFound) {
			// The pack was stored when the index was loaded and is gone now.
			err = fmt.Errorf("ark: failed to read %s object %x: %w: %s object %s is not stored",
				s.space.blobs, e.name, s.space.missingErr, s.space.packs, pack)
		}
		return nil, err
	}
	if s.verify && s.name(data) != hex.EncodeToString(e.name[:]) {
		return nil, fmt.Errorf("%w: %s object %x: %w", s.space.corruptErr, s.space.blobs, e.name, errNameMismatch)
	}
	return data, nil
}

// getMany reads the blobs at entries, which are sorted by offset, from the
// pack named pack and calls fn for each with what a Get of it returns. Blobs
// at most packRangeGap apart share one range read, so every byte range is
// asked for once, and each blob is opened on its own: a changed byte fails
// the blob it lies in and no other. A pack that ends inside a range is asked
// for its size once, and the blobs behind its end fail without a request of
// their own. An error from fn ends the call and is returned.
//
// It reads by range whether or not s holds whole packs.
func (s *objectStore) getMany(
	ctx context.Context, pack string, entries []packEntry, fn func(e packEntry, data []byte, err error) error,
) error {
	return s.sealedMany(ctx, pack, entries, func(e packEntry, sealed []byte, err error) error {
		var data []byte
		if err == nil {
			data, err = s.space.openBlob(pack, e, sealed)
		}
		data, err = s.checked(pack, e, data, err)
		return fn(e, data, err)
	})
}

// sealedMany is getMany before a blob is opened: yield gets the sealed bytes of
// each blob as the pack holds them, which are only valid during the call, or
// the error of the read that should have returned them.
func (s *objectStore) sealedMany(
	ctx context.Context, pack string, entries []packEntry, yield func(e packEntry, sealed []byte, err error) error,
) error {
	h := Handle{Type: s.space.packs, Name: pack}
	// size is where the pack ends, once a read ran past it.
	size, sized := uint64(0), false
	for len(entries) > 0 {
		start := uint64(entries[0].offset)
		if sized && entries[0].end() > size {
			if err := yield(entries[0], nil, s.space.endsBefore(pack, entries[0], io.ErrUnexpectedEOF)); err != nil {
				return err
			}
			entries = entries[1:]
			continue
		}
		limit := uint64(math.MaxUint64)
		if sized {
			limit = size
		}
		n, stop := oneRange(entries, limit)
		whole, err := s.backend.GetRange(ctx, h, int64(start), int64(stop-start))
		if errors.Is(err, io.ErrUnexpectedEOF) && !sized {
			info, statErr := s.backend.Stat(ctx, h)
			if statErr == nil && uint64(info.Size) < stop {
				size, sized = uint64(info.Size), true
				continue
			}
			err = cmp.Or(statErr, err)
		}
		if err == nil && uint64(len(whole)) != stop-start {
			err = fmt.Errorf("backend returned %d bytes of the %d asked for: %w",
				len(whole), stop-start, io.ErrUnexpectedEOF)
		}
		if err != nil {
			// A pack that does not answer fails every blob still wanted from
			// it: one request says so, not one per range.
			err = fmt.Errorf("ark: failed to read %s object %s: %w", h.Type, pack, err)
			n = len(entries)
		}
		for _, e := range entries[:n] {
			var sealed []byte
			if err == nil {
				sealed = whole[uint64(e.offset)-start:][:e.length]
			}
			if err := yield(e, sealed, err); err != nil {
				return err
			}
		}
		entries = entries[n:]
	}
	return nil
}

// end is where the blob at e stops in its pack.
func (e packEntry) end() uint64 { return uint64(e.offset) + uint64(e.length) }

// oneRange returns how many of entries, which are sorted by offset, one range
// read takes and where it stops: the first, and those behind it that lie at
// most packRangeGap apart and end at limit or before.
func oneRange(entries []packEntry, limit uint64) (n int, stop uint64) {
	n, stop = 1, entries[0].end()
	for n < len(entries) && uint64(entries[n].offset) <= stop+packRangeGap && entries[n].end() <= limit {
		stop = max(stop, entries[n].end())
		n++
	}
	return n, stop
}

// fromWholePack returns the content of the blob at e in the pack named pack,
// fetching the pack whole unless s holds it or the walk pushed it out.
func (s *objectStore) fromWholePack(ctx context.Context, pack string, e packEntry) ([]byte, error) {
	whole, ok := s.packs.get(pack)
	if !ok && s.packs.byRange(pack, e.length) {
		data, err := s.space.readBlob(ctx, s.backend, pack, e)
		if errors.Is(err, s.space.corruptErr) {
			// As below: a garbled answer looks like damage, ask once more.
			data, err = s.space.readBlob(ctx, s.backend, pack, e)
		}
		return data, err
	}
	for retried := false; ; retried = true {
		if !ok {
			var err error
			if whole, err = readWhole(ctx, s.backend, Handle{Type: s.space.packs, Name: pack}); err != nil {
				return nil, err
			}
			s.packs.put(pack, whole)
		}
		data, err := s.blobIn(pack, e, whole)
		if retried || !errors.Is(err, s.space.corruptErr) {
			return data, err
		}
		// A read that came back short or garbled looks like a damaged pack,
		// and what s holds is served to every later read: ask once more.
		s.packs.drop(pack)
		ok = false
	}
}

// blobIn returns the content of the blob at e in whole, the pack named pack.
func (s *objectStore) blobIn(pack string, e packEntry, whole []byte) ([]byte, error) {
	end := uint64(e.offset) + uint64(e.length)
	if end > uint64(len(whole)) {
		return nil, s.space.endsBefore(pack, e, io.ErrUnexpectedEOF)
	}
	return s.space.openBlob(pack, e, whole[e.offset:end])
}
