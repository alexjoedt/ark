package ark

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"math/rand/v2"
	"strings"
	"testing"
)

// A writer refuses content that would not fit the maximum stored raw, before
// it stores anything, and stores the largest it accepts within the maximum.
func TestWriterKeepsLocksAndManifestsUnderTheirMaximum(t *testing.T) {
	ctx := context.Background()
	for _, typ := range []HandleType{LockFile, SnapshotFile} {
		limit := objectMaxima[typ]
		t.Run(typ.String(), func(t *testing.T) {
			r, _, _ := numbersRepo(t)
			h := Handle{Type: typ, Name: string(newSnapshotID())}
			if typ == LockFile {
				h.Name = strings.Repeat("0", 26)
			}
			if err := r.putSealed(ctx, h, make([]byte, limit-sealOverhead+1)); err == nil {
				t.Fatalf("putSealed of %d bytes = nil, want a refusal", limit-sealOverhead+1)
			}
			if ok, err := r.backend.Exists(ctx, h); err != nil || ok {
				t.Fatalf("Exists after the refusal = %v, %v, want false", ok, err)
			}
			// Content that does not compress is stored raw, the largest case.
			content := make([]byte, limit-sealOverhead)
			_, _ = crand.Read(content)
			if err := r.putSealed(ctx, h, content); err != nil {
				t.Fatal(err)
			}
			if obj := getObject(t, r.backend, h); len(obj) > limit {
				t.Errorf("stored %d bytes, above the maximum %d", len(obj), limit)
			}
			if got, err := r.getSealed(ctx, h); err != nil || !bytes.Equal(got, content) {
				t.Errorf("getSealed = %d bytes, %v, want the content back", len(got), err)
			}
		})
	}
}

// The index writer closes an object only between packs, so the largest object
// a build writes lists 49 999 blobs of earlier packs, each in a pack of its
// own, and a full pack of the smallest sealed blobs. It stays far under the
// maximum; one pack that lists more than the maximum holds is refused.
func TestIndexWriterStaysUnderTheMaximum(t *testing.T) {
	ctx := context.Background()
	s := testPackSpaces(t)[0]
	b := newStubBackend()
	x := newPackIndex(b, s, quietLogger)
	rng := rand.NewChaCha8([32]byte{2})

	// A pack is uploaded once its blobs reach the target, so it holds at most
	// one blob past target-1 bytes.
	full := (packTargetSize-1)/sealOverhead + 1
	packs := make([]indexedPack, 0, recordCap)
	for range recordCap - 1 {
		packs = append(packs, syntheticPack(rng, 1))
	}
	packs = append(packs, syntheticPack(rng, full))
	names := writeTestIndex(t, x, packs)
	if len(names) != 1 {
		t.Fatalf("%d index objects, want 1", len(names))
	}
	obj := getObject(t, b, Handle{Type: s.index, Name: names[0]})
	if len(obj) > maxIndexObject/2 {
		t.Errorf("the largest index object a build writes is %d bytes, want at most half the maximum %d",
			len(obj), maxIndexObject)
	}

	// The cap is on the pack boundary: one pack more than 50 000 records
	// closes the object, 49 999 and a full pack do not.
	singles := make([]indexedPack, 0, recordCap+1)
	for range recordCap + 1 {
		singles = append(singles, syntheticPack(rng, 1))
	}
	if names := writeTestIndex(t, newPackIndex(newStubBackend(), s, quietLogger), singles); len(names) != 2 {
		t.Errorf("%d index objects for %d one-blob packs, want 2", len(names), len(singles))
	}

	over := syntheticPack(rng, (maxIndexObject-sealOverhead-indexHeaderSize-32)/indexRecordSize+1)
	if names, err := x.write(ctx, []indexedPack{over}); err == nil || len(names) != 0 {
		t.Fatalf("write of a pack above the maximum = %v, %v, want a refusal", names, err)
	}
	if n := countObjects(t, b, s.index); n != 1 {
		t.Errorf("%d index objects after the refusal, want 1", n)
	}
}

// The check a backup makes before it reads a file takes every field it does
// not know yet at its widest, so a manifest it lets through fits when stored.
func TestBackupManifestCheckIsAnUpperBound(t *testing.T) {
	ctx := context.Background()
	r, _, _ := numbersRepo(t)
	src := func() Source { return NewStreamSource("f", strings.NewReader("content")) }
	comment := func(n int) BackupOption { return WithComment(strings.Repeat("c", n)) }
	fits := func(n int) bool {
		o := &backupOptions{}
		comment(n)(o)
		return backupManifest(src().Meta(), *o).checkFits() == nil
	}
	n := 0
	for step := maxManifestObject; step > 0; step /= 2 {
		if fits(n + step) {
			n += step
		}
	}
	if fits(n+1) || !fits(n) {
		t.Fatalf("no largest comment found: fits(%d) = %v, fits(%d) = %v", n, fits(n), n+1, fits(n+1))
	}
	if _, err := r.Backup(ctx, src(), comment(n+1)); err == nil {
		t.Error("Backup with a comment one byte too long = nil, want a refusal")
	}
	snap, err := r.Backup(ctx, src(), comment(n))
	if err != nil {
		t.Fatalf("Backup with the largest comment: %v", err)
	}
	if obj := getObject(t, r.backend, Handle{Type: SnapshotFile, Name: string(snap.ID)}); len(obj) > maxManifestObject {
		t.Errorf("stored manifest is %d bytes, above the maximum", len(obj))
	}
}

func countObjects(t *testing.T, b Backend, typ HandleType) int {
	t.Helper()
	n := 0
	if err := b.List(context.Background(), typ, func(BlobInfo) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	return n
}
