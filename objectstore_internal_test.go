package ark

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/chacha20poly1305"
)

// testSession returns the write session of a repository on b that holds
// nothing but the key: enough for the stores, which tests of package ark
// cannot get from arkmem.
func testSession(b Backend, codec *objectCodec, key *masterKey) *packSession {
	return (&Repository{backend: b, codec: codec, key: key, logger: slog.Default()}).writeSession()
}

// TestVerifyingStoreRecomputesTheName covers what the tag cannot: an object
// sealed correctly under a name that is not the HMAC of its content, which
// only a writer bug produces. Plain reads trust the name, verifying reads
// recompute it.
func TestVerifyingStoreRecomputesTheName(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	key := newMasterKey("repo")

	session := testSession(newStubBackend(), codec, key)
	for _, s := range []*objectStore{session.chunks, session.trees} {
		typ := s.space.blobs
		data := []byte("content")
		wrong := s.name([]byte("other content"))
		name := s.name(data)
		for _, n := range []string{wrong, name} {
			if size, err := s.putNamed(ctx, n, data); err != nil || size == 0 {
				t.Fatalf("putNamed stored %d bytes: %v", size, err)
			}
			if size, err := s.putNamed(ctx, n, data); err != nil || size != 0 {
				t.Errorf("%s: second putNamed stored %d bytes, want 0: %v", typ, size, err)
			}
		}
		if _, err := s.Get(ctx, name); !errors.Is(err, s.space.missingErr) {
			t.Errorf("%s: Get before the index lists the object returned %v, want %v", typ, err, s.space.missingErr)
		}
		if err := session.finish(ctx); err != nil {
			t.Fatalf("finish: %v", err)
		}

		if _, err := s.Get(ctx, wrong); err != nil {
			t.Errorf("%s: plain Get: %v", typ, err)
		}
		if _, err := s.verifying().Get(ctx, wrong); !errors.Is(err, errNameMismatch) {
			t.Errorf("%s: verifying Get returned %v, want errNameMismatch", typ, err)
		}

		if _, err := s.verifying().Get(ctx, name); err != nil {
			t.Errorf("%s: verifying Get of a correct object: %v", typ, err)
		}

		// Verify reads chunks pack by pack, not through Get, and recomputes
		// the name as well.
		if typ != BlobFile {
			continue
		}
		refs := map[[sha256.Size]byte]int64{}
		for _, n := range []string{wrong, name} {
			blob, _ := parseName(n)
			refs[blob] = 1
		}
		res := &VerifyResult{OK: true}
		if err := verifyChunks(ctx, s, refs, nil, res, func(int64) {}); err != nil {
			t.Fatalf("verifyChunks: %v", err)
		}
		if res.OK || !slices.Equal(res.CorruptChunks, []string{wrong}) || res.ChunksChecked != 1 {
			t.Errorf("verifyChunks = %+v, want only %s corrupt and the other chunk checked", res, wrong)
		}
	}
}

// TestCodecOpensBothFormatBytes seals content that compresses, content that
// does not and none at all: seal picks the smaller payload, open returns the
// content under either byte, and an object relabelled with the other byte
// fails on its tag.
func TestCodecOpensBothFormatBytes(t *testing.T) {
	codec := newObjectCodec()
	defer codec.Close()
	key := (*[32]byte)(&newMasterKey("repo").DataKey)
	random := make([]byte, 4<<10)
	rand.Read(random)

	for name, tc := range map[string]struct {
		data   []byte
		format byte
	}{
		"text":   {bytes.Repeat([]byte("text "), 1<<10), formatZstd},
		"random": {random, formatRaw},
		"short":  {[]byte("x"), formatRaw},
		"empty":  {nil, formatRaw},
	} {
		obj := codec.seal(key, "data/x", tc.data)
		if obj[0] != tc.format {
			t.Errorf("%s: sealed under 0x%02x, want 0x%02x", name, obj[0], tc.format)
		}
		if raw := sealOverhead + len(tc.data); len(obj) > raw || (obj[0] == formatRaw) != (len(obj) == raw) {
			t.Errorf("%s: %d bytes sealed to %d under 0x%02x, raw is %d", name, len(tc.data), len(obj), obj[0], raw)
		}
		if got, err := codec.open(key, "data/x", obj); err != nil || !bytes.Equal(got, tc.data) {
			t.Errorf("%s: open returned %d bytes, want %d: %v", name, len(got), len(tc.data), err)
		}
		obj[0] ^= formatZstd ^ formatRaw
		if got, err := codec.open(key, "data/x", obj); !errors.Is(err, errSealBroken) {
			t.Errorf("%s: open under the other format byte returned %d bytes and %v, want errSealBroken",
				name, len(got), err)
		}
	}
}

// TestCodecRefusesAFrameThatAuthenticatesAndDoesNotDecode: a zstd payload
// under a valid tag that this build cannot decode, a frame with a dictionary,
// one with a 1 GiB window or no frame at all, is ErrUnsupportedFormat, never
// damage that a reader would skip or repair.
func TestCodecRefusesAFrameThatAuthenticatesAndDoesNotDecode(t *testing.T) {
	codec := newObjectCodec()
	defer codec.Close()
	key := (*[32]byte)(&newMasterKey("repo").DataKey)
	magic := []byte{0x28, 0xb5, 0x2f, 0xfd}
	emptyBlock := []byte{0x01, 0x00, 0x00}

	for name, payload := range map[string][]byte{
		"dictionary":   slices.Concat(magic, []byte{0x21, 0x07, 0x00}, emptyBlock),
		"1 GiB window": slices.Concat(magic, []byte{0x00, 0xa0}, emptyBlock),
		"no frame":     []byte("not a zstd frame"),
	} {
		aead, _ := chacha20poly1305.NewX(key[:])
		obj := make([]byte, 1+chacha20poly1305.NonceSizeX)
		obj[0] = formatZstd
		rand.Read(obj[1:])
		obj = aead.Seal(obj, obj[1:], payload, sealAAD(formatZstd, "data/x"))
		if got, err := codec.open(key, "data/x", obj); !errors.Is(err, ErrUnsupportedFormat) {
			t.Errorf("%s: open returned %d bytes and %v, want ErrUnsupportedFormat", name, len(got), err)
		}
	}
}

// TestCodecTakesWhatAnotherZstdWriterMayStore: under 0x02 an empty payload or
// one skippable frame alone is empty content, several frames in a row are
// their contents in order, and a content checksum is verified when the frame
// carries one. Every reader path agrees: open, a cap below the window and one
// above. Every byte but 0x02 and 0x03, 0x00 and the retired 0x01 among them,
// is ErrUnsupportedFormat behind a tag that verifies, over a frame that
// decodes too.
func TestCodecTakesWhatAnotherZstdWriterMayStore(t *testing.T) {
	codec := newObjectCodec()
	defer codec.Close()
	key := (*[32]byte)(&newMasterKey("repo").DataKey)
	seal := func(format byte, payload []byte) []byte {
		out := make([]byte, 1+chacha20poly1305.NonceSizeX, sealOverhead+len(payload))
		out[0] = format
		rand.Read(out[1:])
		return sealPayload(key, "x/x", append(out, payload...))
	}
	opens := map[string]func([]byte) ([]byte, error){
		"open":                 func(obj []byte) ([]byte, error) { return codec.open(key, "x/x", obj) },
		"cap below the window": func(obj []byte) ([]byte, error) { return codec.openCapped(key, "x/x", obj, maxLockObject) },
		"cap above the window": func(obj []byte) ([]byte, error) { return codec.openCapped(key, "x/x", obj, maxIndexObject) },
	}
	skippable := []byte{0x50, 0x2a, 0x4d, 0x18, 3, 0, 0, 0, 'a', 'b', 'c'}
	frame := func(s string) []byte { return codec.enc.EncodeAll([]byte(s), nil) }
	badSum := frame("checked")
	badSum[len(badSum)-1] ^= 1

	for name, tc := range map[string]struct {
		payload []byte
		want    string
	}{
		"empty payload":           {nil, ""},
		"skippable frame only":    {skippable, ""},
		"several frames":          {slices.Concat(frame("one "), skippable, frame("two")), "one two"},
		"frame with its checksum": {frame("checked"), "checked"},
	} {
		for path, open := range opens {
			got, err := open(seal(formatZstd, tc.payload))
			if err != nil || string(got) != tc.want {
				t.Errorf("%s, %s: %q, %v, want %q", name, path, got, err, tc.want)
			}
		}
	}
	for path, open := range opens {
		if got, err := open(seal(formatZstd, badSum)); !errors.Is(err, ErrUnsupportedFormat) {
			t.Errorf("checksum that does not match, %s: %q, %v, want ErrUnsupportedFormat", path, got, err)
		}
	}
	for b := range 256 {
		if b == int(formatZstd) || b == int(formatRaw) {
			continue
		}
		if got, err := codec.open(key, "x/x", seal(byte(b), frame("content"))); !errors.Is(err, ErrUnsupportedFormat) {
			t.Errorf("format byte 0x%02x: %q, %v, want ErrUnsupportedFormat", b, got, err)
		}
	}
}

// zstdRawFrame is a zstd frame of one raw block with the window descriptor
// wd, as a streaming encoder without a pledged size writes it.
func zstdRawFrame(wd byte, content []byte) []byte {
	hdr := uint32(len(content))<<3 | 1
	return slices.Concat([]byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, wd},
		[]byte{byte(hdr), byte(hdr >> 8), byte(hdr >> 16)}, content)
}

// TestCappedObjectsTakeEveryWindowUpTo8MiB: a lock (and a config, which shares its
// limit), a manifest, an index object and a key whose frame declares a window of 128 KiB, 2 MiB
// or 8 MiB open, one with a 16 MiB window is ErrUnsupportedFormat, and so is a
// frame whose content passes the object's maximum, whatever its window.
func TestCappedObjectsTakeEveryWindowUpTo8MiB(t *testing.T) {
	codec := newObjectCodec()
	defer codec.Close()
	key := (*[32]byte)(&newMasterKey("repo").DataKey)
	seal := func(payload []byte) []byte { return sealZstd(t, key, payload) }
	const wd128K, wd2M, wd8M, wd16M = 0x38, 0x58, 0x68, 0x70
	for _, limit := range []int{maxLockObject, maxManifestObject, maxIndexObject, maxKeyContent} {
		for name, wd := range map[string]byte{"128 KiB": wd128K, "2 MiB": wd2M, "8 MiB": wd8M} {
			content := bytes.Repeat([]byte("x"), 100)
			got, err := codec.openCapped(key, "x/x", seal(zstdRawFrame(wd, content)), limit)
			if err != nil || !bytes.Equal(got, content) {
				t.Errorf(
					"limit %d, window %s: open returned %d bytes and %v, want the content",
					limit,
					name,
					len(got),
					err,
				)
			}
		}
		if _, err := codec.openCapped(
			key,
			"x/x",
			seal(zstdRawFrame(wd16M, []byte("x"))),
			limit,
		); !errors.Is(
			err,
			ErrUnsupportedFormat,
		) {
			t.Errorf("limit %d, window 16 MiB: open returned %v, want ErrUnsupportedFormat", limit, err)
		}
		over := bytes.Repeat([]byte("x"), limit+1)
		for name, wd := range map[string]byte{"128 KiB": wd128K, "8 MiB": wd8M} {
			if _, err := codec.openCapped(
				key,
				"x/x",
				seal(zstdRawFrame(wd, over)),
				limit,
			); !errors.Is(
				err,
				ErrUnsupportedFormat,
			) {
				t.Errorf(
					"limit %d, over its maximum, window %s: open returned %v, want ErrUnsupportedFormat",
					limit,
					name,
					err,
				)
			}
		}
	}
}

// sealZstd seals payload under key as a zstd object named "x/x".
func sealZstd(t *testing.T, key *[32]byte, payload []byte) []byte {
	t.Helper()
	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		t.Fatal(err)
	}
	obj := make([]byte, 1+chacha20poly1305.NonceSizeX)
	obj[0] = formatZstd
	if _, err := rand.Read(obj[1:]); err != nil {
		t.Fatal(err)
	}
	return aead.Seal(obj, obj[1:], payload, sealAAD(formatZstd, "x/x"))
}

// TestBlobsAndPackTablesTakeEveryWindowUpTo8MiB: open, the reader of a blob
// and of a pack table, takes a frame whose window is 128 KiB, 2 MiB or 8 MiB
// and refuses one of 16 MiB as ErrUnsupportedFormat.
func TestBlobsAndPackTablesTakeEveryWindowUpTo8MiB(t *testing.T) {
	codec := newObjectCodec()
	defer codec.Close()
	key := (*[32]byte)(&newMasterKey("repo").DataKey)
	seal := func(payload []byte) []byte { return sealZstd(t, key, payload) }
	content := bytes.Repeat([]byte("x"), 100)
	for name, wd := range map[string]byte{"128 KiB": 0x38, "2 MiB": 0x58, "8 MiB": 0x68} {
		got, err := codec.open(key, "x/x", seal(zstdRawFrame(wd, content)))
		if err != nil || !bytes.Equal(got, content) {
			t.Errorf("window %s: open returned %d bytes and %v, want the content", name, len(got), err)
		}
	}
	if _, err := codec.open(key, "x/x", seal(zstdRawFrame(0x70, content))); !errors.Is(err, ErrUnsupportedFormat) {
		t.Errorf("window 16 MiB: open returned %v, want ErrUnsupportedFormat", err)
	}
}

// TestCappedObjectsStopDecodingAtTheirMaximum: a frame that declares no size,
// or follows a small one, and expands to 8 MiB of RLE blocks is refused after
// a block or two, not decoded whole.
func TestCappedObjectsStopDecodingAtTheirMaximum(t *testing.T) {
	codec := newObjectCodec()
	defer codec.Close()
	key := (*[32]byte)(&newMasterKey("repo").DataKey)
	aead, _ := chacha20poly1305.NewX(key[:])
	seal := func(payload []byte) []byte {
		obj := make([]byte, 1+chacha20poly1305.NonceSizeX)
		obj[0] = formatZstd
		rand.Read(obj[1:])
		return aead.Seal(obj, obj[1:], payload, sealAAD(formatZstd, "x/x"))
	}
	const block = 128 << 10
	bomb := []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x38}
	for i := range 64 {
		hdr := uint32(block)<<3 | 1<<1
		if i == 63 {
			hdr |= 1
		}
		bomb = append(bomb, byte(hdr), byte(hdr>>8), byte(hdr>>16), 'x')
	}
	small := zstdRawFrame(0x38, []byte("x"))
	for name, frame := range map[string][]byte{"no size": bomb, "after a small frame": slices.Concat(small, bomb)} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := codec.openCapped(key, "x/x", seal(frame), maxKeyContent)
		runtime.ReadMemStats(&after)
		if !errors.Is(err, ErrUnsupportedFormat) {
			t.Errorf("%s: open returned %v, want ErrUnsupportedFormat", name, err)
		}
		if n := after.TotalAlloc - before.TotalAlloc; n > 4<<20 {
			t.Errorf("%s: open allocated %d bytes, want it stopped near the maximum", name, n)
		}
	}
	for _, payload := range [][]byte{nil, {0x50, 0x2a, 0x4d, 0x18, 0, 0, 0, 0}} {
		if got, err := codec.openCapped(key, "x/x", seal(payload), maxKeyContent); err != nil || len(got) != 0 {
			t.Errorf("payload %x: open returned %q and %v, want empty content", payload, got, err)
		}
	}
}

// BenchmarkObjectCodec measures seal and open of a 1 MiB chunk, zstd
// included, for random and for compressible content.
func BenchmarkObjectCodec(b *testing.B) {
	codec := newObjectCodec()
	defer codec.Close()
	key := newMasterKey("repo")
	dataKey := (*[32]byte)(&key.DataKey)

	random := make([]byte, 1<<20)
	rand.Read(random)
	text := bytes.Repeat([]byte("the quick brown fox jumps over the lazy dog "), (1<<20)/44+1)[:1<<20]

	for _, tc := range []struct {
		name string
		data []byte
	}{{"random", random}, {"text", text}} {
		obj := codec.seal(dataKey, "data/x", tc.data)
		b.Run("seal/"+tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(tc.data)))
			for b.Loop() {
				codec.seal(dataKey, "data/x", tc.data)
			}
		})
		b.Run("open/"+tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(tc.data)))
			for b.Loop() {
				if _, err := codec.open(dataKey, "data/x", obj); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestWholePackReadThatComesBackShortIsAskedAgain: a pack Get that returns
// half the pack without an error must not stay in the store, where every
// later read of the pack would see a damaged object that is stored intact.
func TestWholePackReadThatComesBackShortIsAskedAgain(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	key := newMasterKey("repo")
	b := newIndexBackend(newStubBackend())

	session := testSession(b, codec, key)
	var names []string
	for i := range 8 { // several of them lie past the cut
		data := fmt.Appendf(nil, "tree node %d", i)
		names = append(names, session.trees.name(data))
		if _, err := session.trees.putNamed(ctx, names[i], data); err != nil {
			t.Fatal(err)
		}
	}
	if err := session.finish(ctx); err != nil {
		t.Fatal(err)
	}

	_, trees := (&Repository{backend: b, codec: codec, key: key, logger: quietLogger}).stores()
	if _, err := trees.index.load(ctx); err != nil {
		t.Fatal(err)
	}
	b.reset()
	b.cutGets = 1
	for _, name := range slices.Backward(names) {
		if _, err := trees.Get(ctx, name); err != nil {
			t.Fatalf("Get after a short pack read: %v", err)
		}
	}
	if _, gets, _ := b.calls(TreePackFile); gets != 2 {
		t.Errorf("%d Gets of the tree pack, want 2: the short one and one more", gets)
	}

	// A pack that is damaged where it is stored is read twice and no more.
	_, trees = (&Repository{backend: b, codec: codec, key: key, logger: quietLogger}).stores()
	if _, err := trees.index.load(ctx); err != nil {
		t.Fatal(err)
	}
	b.reset()
	b.cutGets = 2
	last := names[len(names)-1]
	if _, err := trees.Get(ctx, last); !errors.Is(err, ErrCorruptTree) {
		t.Errorf("Get of a pack that is short twice returned %v, want ErrCorruptTree", err)
	}
	if _, gets, _ := b.calls(TreePackFile); gets != 2 {
		t.Errorf("%d Gets of the damaged tree pack, want 2", gets)
	}
}

// garbleBackend flips a byte in the answers of the next garble range reads.
type garbleBackend struct {
	*indexBackend
	garble int
}

func (b *garbleBackend) GetRange(ctx context.Context, h Handle, offset, length int64) ([]byte, error) {
	data, err := b.indexBackend.GetRange(ctx, h, offset, length)
	if err == nil && b.garble > 0 {
		b.garble--
		data[0] ^= 1
	}
	return data, err
}

// TestTreeRangeReadThatComesBackGarbledIsAskedAgain: a range read of a tree
// pack the walk pushed out is asked for once more, as a whole-pack read is,
// before the blob counts as damaged.
func TestTreeRangeReadThatComesBackGarbledIsAskedAgain(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	key := newMasterKey("repo")
	b := &garbleBackend{indexBackend: newIndexBackend(newStubBackend())}

	session := testSession(b, codec, key)
	data := []byte("tree node")
	name := session.trees.name(data)
	if _, err := session.trees.putNamed(ctx, name, data); err != nil {
		t.Fatal(err)
	}
	if err := session.finish(ctx); err != nil {
		t.Fatal(err)
	}

	for garble, want := range []error{nil, nil, ErrCorruptTree} {
		_, trees := (&Repository{backend: b, codec: codec, key: key, logger: quietLogger}).stores()
		pack, _, err := trees.locate(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		trees.packs.credit[pack] = 1 << 20 // pushed out: read by range
		b.reset()
		b.garble = garble
		if _, err := trees.Get(ctx, name); !errors.Is(err, want) || (want == nil && err != nil) {
			t.Errorf("Get with %d garbled range reads = %v, want %v", garble, err, want)
		}
		if _, gets, total := b.calls(TreePackFile); gets != 0 || total != min(garble+1, 2) {
			t.Errorf("%d garbled: %d Gets and %d range reads of the tree pack, want 0 and %d",
				garble, gets, total, min(garble+1, 2))
		}
	}
}

// TestTreePackPushedOutOfTheCacheIsReadByRangeForAWhile: walks whose tree
// packs do not fit the cache must neither fetch a pack whole for every node
// they read nor, once it was pushed out, ask for every node on its own for
// the rest of the operation, as the walks of many snapshots would.
func TestTreePackPushedOutOfTheCacheIsReadByRangeForAWhile(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	key := newMasterKey("repo")
	b := newIndexBackend(newStubBackend())

	session := testSession(b, codec, key)
	nodes := map[string][]byte{}
	for range 8 { // a pack of 8 MiB, worth a few requests
		data := make([]byte, 1<<20)
		rand.Read(data)
		nodes[session.trees.name(data)] = data
		if _, err := session.trees.putNamed(ctx, session.trees.name(data), data); err != nil {
			t.Fatal(err)
		}
	}
	if err := session.finish(ctx); err != nil {
		t.Fatal(err)
	}

	_, trees := (&Repository{backend: b, codec: codec, key: key, logger: quietLogger}).stores()
	trees.packs.chunkCache = newChunkCache(1) // holds no pack
	if _, err := trees.index.load(ctx); err != nil {
		t.Fatal(err)
	}
	b.reset()
	const walks = 4
	for range walks {
		for name, want := range nodes {
			got, err := trees.Get(ctx, name)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("Get %s returned %d bytes, %v, want the %d stored", name, len(got), err, len(want))
			}
		}
	}
	reads := walks * len(nodes)
	if _, gets, total := b.calls(TreePackFile); gets < 2 || gets > reads/4 || total != reads {
		t.Errorf("%d whole reads of the tree pack and %d requests for %d node reads, want 2 to %d and %d",
			gets, total, reads, reads/4, reads)
	}
}

// TestTreePackWhoseFetchFailedIsFetchedWholeAgain: a pack the store never got
// is not one the walk pushed out, so the next node asks for it whole.
func TestTreePackWhoseFetchFailedIsFetchedWholeAgain(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	key := newMasterKey("repo")
	b := newIndexBackend(newStubBackend())

	session := testSession(b, codec, key)
	var names []string
	for i := range 8 {
		data := fmt.Appendf(nil, "tree node %d", i)
		names = append(names, session.trees.name(data))
		if _, err := session.trees.putNamed(ctx, names[i], data); err != nil {
			t.Fatal(err)
		}
	}
	if err := session.finish(ctx); err != nil {
		t.Fatal(err)
	}

	_, trees := (&Repository{backend: b, codec: codec, key: key, logger: quietLogger}).stores()
	if _, err := trees.index.load(ctx); err != nil {
		t.Fatal(err)
	}
	b.getErr = errors.New("the backend is away")
	if _, err := trees.Get(ctx, names[0]); !errors.Is(err, b.getErr) {
		t.Fatalf("Get from a backend that is away returned %v", err)
	}
	b.getErr = nil
	b.reset()
	for _, name := range names {
		if _, err := trees.Get(ctx, name); err != nil {
			t.Fatalf("Get: %v", err)
		}
	}
	if _, gets, total := b.calls(TreePackFile); gets != 1 || total != 1 {
		t.Errorf("%d whole reads of the tree pack and %d requests for %d nodes, want 1 and 1", gets, total, len(names))
	}
}

// TestVerifyDoesNotBlameTheChunkForALostIndexObject: an index object
// that was listed and is gone fails the load with ErrObjectNotFound, which is no
// verdict on any chunk.
func TestVerifyDoesNotBlameTheChunkForALostIndexObject(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	key := newMasterKey("repo")
	b := newIndexBackend(newStubBackend())

	session := testSession(b, codec, key)
	data := []byte("content")
	name := session.chunks.name(data)
	if _, err := session.chunks.putNamed(ctx, name, data); err != nil {
		t.Fatal(err)
	}
	if err := session.finish(ctx); err != nil {
		t.Fatal(err)
	}

	chunks, _ := (&Repository{backend: b, codec: codec, key: key, logger: quietLogger}).stores()
	b.getErr = fmt.Errorf("%w: the index object", ErrObjectNotFound)
	result := &VerifyResult{OK: true}
	blob, _ := parseName(name)
	refs := map[[sha256.Size]byte]int64{blob: 1}
	if err := verifyChunks(ctx, chunks, refs, nil, result, func(int64) {}); !errors.Is(err, b.getErr) {
		t.Errorf("verifyChunks returned %v, want the load error", err)
	}
	if !result.OK || len(result.MissingChunks) != 0 {
		t.Errorf("a failed index load reported the chunk: %+v", result)
	}

	b.getErr = nil
	if err := verifyChunks(ctx, chunks, refs, nil, result, func(int64) {}); err != nil || result.ChunksChecked != 1 {
		t.Errorf("verifyChunks after the index is back: %v, %d checked", err, result.ChunksChecked)
	}
}

// TestCheckComparesASuspectPackWithTheIndex: an index that lists a chunk at
// the place of another makes the chunk fail to open in a pack that is whole.
// The pack's own table shows it, and since the pack is named by its hash a
// rebuild repairs the index. A pack that cannot be read for the comparison
// is a warning: the check goes on and keeps what it found.
func TestCheckComparesASuspectPackWithTheIndex(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	key := newMasterKey("repo")
	b := newIndexBackend(newStubBackend())
	repo := &Repository{backend: b, codec: codec, key: key, logger: quietLogger}

	session := repo.writeSession()
	var names []string
	for _, content := range []string{"one chunk", "another"} {
		names = append(names, session.chunks.name([]byte(content)))
		if _, err := session.chunks.putNamed(ctx, names[len(names)-1], []byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := session.finish(ctx); err != nil {
		t.Fatal(err)
	}

	chunks, _ := repo.stores()
	old, err := chunks.index.load(ctx)
	if err != nil || len(old.packs) != 1 {
		t.Fatalf("load: %v, %d packs, want one", err, len(old.packs))
	}
	packs := old.listed(slices.Repeat([]bool{true}, len(old.packs)))
	entries := packs[0].entries
	entries[0].name, entries[1].name = entries[1].name, entries[0].name
	for _, name := range old.objects {
		if err := b.Delete(ctx, Handle{Type: DataIndexFile, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	writeTestIndex(t, newPackIndex(b, chunks.space, quietLogger), packs)

	chunks, _ = repo.stores()
	chunks.suspects = make(map[string][]packEntry)
	if _, err := chunks.Get(ctx, names[0]); !errors.Is(err, ErrCorruptChunk) {
		t.Fatalf("Get under the wrong index = %v, want ErrCorruptChunk", err)
	}

	b.getErr = errors.New("the backend is away")
	result := &CheckResult{}
	if err := chunks.checkSuspects(ctx, result); err != nil {
		t.Errorf("checkSuspects with a pack that cannot be read = %v, want a finding and no error", err)
	}
	if len(result.Errors) != 0 || len(result.Warnings) != 1 ||
		!strings.Contains(result.Warnings[0], packs[0].name) || !strings.Contains(result.Warnings[0], "is away") {
		t.Errorf("findings %+v, want one warning naming pack %s and the read error", result, packs[0].name)
	}

	b.getErr = nil
	result = &CheckResult{}
	if err := chunks.checkSuspects(ctx, result); err != nil {
		t.Fatalf("checkSuspects: %v", err)
	}
	if len(result.Errors) != 1 || len(result.Warnings) != 0 ||
		!strings.Contains(result.Errors[0], packs[0].name+": its own table disagrees with the index") ||
		!strings.Contains(result.Errors[0], names[0]) ||
		!strings.Contains(result.Errors[0], "an index rebuild restores the index from the packs") {
		t.Errorf("findings %+v, want one error saying that pack %s disagrees with the index about %s "+
			"and that an index rebuild repairs it", result, packs[0].name, names[0])
	}
}

// Every blob table of a pack namespace is sealed under the one name
// packTableName, so an object sealed whole there would authenticate as one.
func TestPutSealedRefusesAPackNamespace(t *testing.T) {
	codec := newObjectCodec()
	defer codec.Close()
	b := newStubBackend()
	r := &Repository{backend: b, codec: codec, key: newMasterKey("repo"), logger: quietLogger}
	for _, typ := range []HandleType{DataPackFile, TreePackFile} {
		h := Handle{Type: typ, Name: packTableName}
		if err := r.putSealed(context.Background(), h, []byte("marker")); err == nil {
			t.Errorf("putSealed stored a sealed object under %s/%s", typ, packTableName)
		}
		if ok, _ := b.Exists(context.Background(), h); ok {
			t.Errorf("putSealed left an object under %s/%s", typ, packTableName)
		}
	}
}

type shortGets struct{ Backend }

func (b shortGets) GetRange(ctx context.Context, h Handle, offset, length int64) ([]byte, error) {
	got, err := b.Backend.GetRange(ctx, h, offset, length)
	if err == nil && len(got) > 0 {
		return got[:len(got)-1], nil
	}
	return got, err
}

// TestShortSingleBlobReadIsAReadErrorNotCorrupt: a backend that returns too
// few bytes without an error failed to read; the blob is not damaged.
func TestShortSingleBlobReadIsAReadErrorNotCorrupt(t *testing.T) {
	ctx := context.Background()
	codec := newObjectCodec()
	defer codec.Close()
	key := newMasterKey("repo")
	b := newStubBackend()

	session := testSession(b, codec, key)
	data := []byte("some chunk")
	name := session.chunks.name(data)
	if _, err := session.chunks.putNamed(ctx, name, data); err != nil {
		t.Fatal(err)
	}
	if err := session.finish(ctx); err != nil {
		t.Fatal(err)
	}

	chunks, _ := (&Repository{backend: shortGets{b}, codec: codec, key: key, logger: quietLogger}).stores()
	_, err := chunks.Get(ctx, name)
	if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, ErrCorruptChunk) {
		t.Errorf("Get = %v, want an error wrapping io.ErrUnexpectedEOF and not ErrCorruptChunk", err)
	}
}
